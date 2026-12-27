package teamwatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

const interval = 5 * time.Minute

var (
	memberPattern  = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	appPattern     = regexp.MustCompile(`^[a-z0-9-]+$`)
	repoPattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/[a-z0-9][a-z0-9._-]*$`)
	secondsPattern = regexp.MustCompile(`^[0-9]{1,5}$`)
	numberPattern  = regexp.MustCompile(`^[1-9][0-9]*$`)
	reviewerHeader = regexp.MustCompile(`(?i)^(Reviewers|Revisoras):`)
	mentionPattern = regexp.MustCompile(`(?i)@[a-z0-9-]+`)
	tokenPattern   = regexp.MustCompile(`(?im)^delivery (prw\.[a-z0-9]+)$`)
	headPattern    = regexp.MustCompile(`(?im)^head ([a-f0-9]{40})$`)
	statePattern   = regexp.MustCompile(`(?m)^state (OPEN|CLOSED|MERGED)$`)
)

type Dependencies struct {
	Env        func(string) string
	Now        func() time.Time
	RunProcess func(context.Context, string, []string, string, []string) (string, int)
}

type watcher struct {
	Dependencies
	members               []string
	byLogin               map[string]string
	repos                 []string
	local, shared, helper string
	sharedMode            os.FileMode
}

type entry struct {
	CheckedAt    *int64 `json:"checkedAt,omitempty"`
	Status       string `json:"status"`
	Token        string `json:"token,omitempty"`
	Head         string `json:"head,omitempty"`
	State        string `json:"state,omitempty"`
	PendingSince *int64 `json:"pendingSince,omitempty"`
}

type receipt struct {
	UpdatedAt   *int64           `json:"updatedAt"`
	Entries     map[string]entry `json:"entries"`
	FailedRepos []string         `json:"failedRepos"`
}

func Run(ctx context.Context, args []string, stdout, stderr io.Writer, deps Dependencies) int {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGHUP)
	defer stop()
	if deps.Env == nil {
		deps.Env = os.Getenv
	}
	if deps.Now == nil {
		deps.Now = time.Now
	}
	if deps.RunProcess == nil {
		deps.RunProcess = runProcess
	}
	w := watcher{Dependencies: deps}
	if !w.readRoster() {
		fmt.Fprintln(stderr, "team watch: set PR_WATCH_ROSTER to a TSV with member and app columns")
		return 2
	}
	mode, member, seconds, valid := w.validate(args)
	if !valid {
		fmt.Fprintln(stderr, "usage: team watch audit | scan MEMBER | watch MEMBER [SECONDS]")
		return 2
	}
	if err := w.configure(); err != nil {
		fmt.Fprintln(stderr, "team watch:", err)
		return 1
	}
	if mode == "audit" {
		writeLines(stdout, w.audit(ctx))
		if ctx.Err() != nil {
			return 1
		}
		return 0
	}
	deadline := w.Now().Add(time.Duration(seconds) * time.Second)
	for ctx.Err() == nil {
		notices, err := w.scan(ctx, member)
		if err != nil {
			fmt.Fprintln(stderr, "team watch:", err)
			return 1
		}
		writeLines(stdout, notices)
		if len(notices) > 0 || mode == "scan" {
			return 0
		}
		remaining := deadline.Sub(w.Now())
		if remaining <= 0 {
			return 3
		}
		timer := time.NewTimer(min(interval, remaining))
		select {
		case <-ctx.Done():
			timer.Stop()
		case <-timer.C:
		}
	}
	fmt.Fprintln(stderr, "team watch: interrupted")
	return 1
}

func writeLines(dst io.Writer, lines []string) {
	for _, line := range lines {
		fmt.Fprintln(dst, line)
	}
}

func (w *watcher) readRoster() bool {
	data, err := os.ReadFile(w.Env("PR_WATCH_ROSTER"))
	if err != nil {
		return false
	}
	rows := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(rows) < 2 || rows[0] != "member\tapp" {
		return false
	}
	w.byLogin = make(map[string]string)
	for _, row := range rows[1:] {
		member, app, ok := strings.Cut(strings.TrimSpace(row), "\t")
		if !ok || !memberPattern.MatchString(member) || !appPattern.MatchString(app) ||
			w.byLogin[app] != "" || slices.Contains(w.members, member) {
			return false
		}
		w.members = append(w.members, member)
		w.byLogin[app] = member
	}
	return true
}

func (w *watcher) validate(args []string) (mode, member string, seconds int, valid bool) {
	for _, repo := range strings.Fields(strings.ToLower(w.Env("PR_WATCH_REPOS"))) {
		if !repoPattern.MatchString(repo) {
			return "", "", 0, false
		}
		if !slices.Contains(w.repos, repo) {
			w.repos = append(w.repos, repo)
		}
	}
	if len(w.repos) == 0 || len(args) == 0 || len(args) > 3 {
		return "", "", 0, false
	}
	mode = args[0]
	if mode == "audit" {
		return mode, "", 0, len(args) == 1
	}
	if (mode != "scan" && mode != "watch") || len(args) < 2 || !slices.Contains(w.members, args[1]) {
		return "", "", 0, false
	}
	seconds = 7000
	if len(args) == 3 {
		if !secondsPattern.MatchString(args[2]) {
			return "", "", 0, false
		}
		seconds, _ = strconv.Atoi(args[2])
	}
	return mode, args[1], seconds, true
}

func (w *watcher) configure() error {
	state := w.Env("XDG_STATE_HOME")
	if state == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return errors.New("cannot locate home directory")
		}
		state = filepath.Join(home, ".local", "state")
	}
	root := filepath.Join(state, "software-factory", "pr-watch")
	w.local = filepath.Join(root, "team")
	w.shared = w.Env("PR_WATCH_STATUS_DIR")
	w.sharedMode = 0640
	if w.shared == "" {
		w.shared = filepath.Join(root, "status")
		w.sharedMode = 0600
	}
	w.helper = w.Env("PR_WATCH_HELPER")
	if w.helper != "" {
		if !filepath.IsAbs(w.helper) {
			return errors.New("PR_WATCH_HELPER must be an absolute path")
		}
		return nil
	}
	executable, err := os.Executable()
	if err != nil {
		return errors.New("cannot locate executable for pr-watch.sh")
	}
	dir := filepath.Dir(executable)
	w.helper = filepath.Join(dir, "pr-watch.sh")
	if _, err := os.Stat(w.helper); errors.Is(err, os.ErrNotExist) {
		w.helper = filepath.Join(dir, "scripts", "pr-watch.sh")
	}
	return nil
}

type discovery struct {
	owners map[string]map[string]bool
	failed []string
}

func (w *watcher) discover(ctx context.Context) discovery {
	d := discovery{owners: make(map[string]map[string]bool), failed: []string{}}
	for _, repo := range w.repos {
		output, code := w.RunProcess(ctx, "gh", []string{"api", "--paginate", "repos/" + repo + "/pulls?state=open&per_page=100",
			"--jq", ".[] | [.number, .user.login, .body] | @json"}, "", os.Environ())
		if code != 0 || !w.parsePulls(d.owners, repo, output) {
			d.failed = append(d.failed, repo)
		}
	}
	return d
}

// Reviewers returns normalized App slugs from the first reviewer header.
// Keep discovery and supervised routing on the same three-line contract.
func Reviewers(body string) []string {
	lines := strings.SplitN(body, "\n", 4)
	for _, line := range lines[:min(3, len(lines))] {
		if reviewerHeader.MatchString(line) {
			var names []string
			for _, mention := range mentionPattern.FindAllString(line, -1) {
				names = append(names, strings.ToLower(mention[1:]))
			}
			return names
		}
	}
	return nil
}

func (w *watcher) parsePulls(pulls map[string]map[string]bool, repo, output string) bool {
	found := make(map[string]map[string]bool)
	for _, line := range strings.Split(output, "\n") {
		if line == "" {
			continue
		}
		var row []json.RawMessage
		if json.Unmarshal([]byte(line), &row) != nil || len(row) < 2 {
			return false
		}
		var number float64
		var login *string
		var body string
		if json.Unmarshal(row[0], &number) != nil || number < 1 || number > 9007199254740991 || float64(int64(number)) != number ||
			json.Unmarshal(row[1], &login) != nil || login == nil ||
			(len(row) > 2 && json.Unmarshal(row[2], &body) != nil) {
			return false
		}
		owners := make(map[string]bool)
		owners[w.byLogin[strings.TrimSuffix(strings.ToLower(*login), "[bot]")]] = true
		for _, reviewer := range Reviewers(body) {
			owners[w.byLogin[reviewer]] = true
		}
		found[repo+"#"+strconv.FormatInt(int64(number), 10)] = owners
	}
	for key, owners := range found {
		pulls[key] = owners
	}
	return true
}

func (w *watcher) validKey(key string) bool {
	repo, number, found := strings.Cut(key, "#")
	return found && slices.Contains(w.repos, repo) && numberPattern.MatchString(number)
}

func readReceipt(dir, member string) (receipt, error) {
	var record receipt
	data, err := os.ReadFile(filepath.Join(dir, member+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return receipt{Entries: make(map[string]entry)}, nil
	}
	if err != nil || json.Unmarshal(data, &record) != nil || record.Entries == nil || record.UpdatedAt == nil {
		return receipt{}, errors.New("watch receipt unreadable")
	}
	return record, nil
}

func (w *watcher) observe(ctx context.Context, member, key string, previous entry) entry {
	repo, number, _ := strings.Cut(key, "#")
	env := slices.DeleteFunc(os.Environ(), func(variable string) bool {
		return strings.HasPrefix(variable, "PR_WATCH_OWNER=")
	})
	output, code := w.RunProcess(ctx, "sh", []string{w.helper, "watch", repo, number, "1", "0"}, "", append(env, "PR_WATCH_OWNER="+member))
	now := w.Now().UnixMilli()
	if code == 3 {
		return entry{CheckedAt: &now, Status: "current"}
	}
	token := tokenPattern.FindStringSubmatch(output)
	head := headPattern.FindStringSubmatch(output)
	state := statePattern.FindStringSubmatch(output)
	if code == 0 && token != nil && head != nil && state != nil {
		result := entry{CheckedAt: &now, Status: "pending", Token: token[1], Head: head[1], State: state[1], PendingSince: &now}
		if result.Token == previous.Token {
			result.CheckedAt = previous.CheckedAt
			result.PendingSince = previous.PendingSince
		}
		return result
	}
	previous.Status = "failed"
	return previous
}

func (w *watcher) scan(ctx context.Context, member string) ([]string, error) {
	previous, err := readReceipt(w.local, member)
	if err != nil {
		return nil, err
	}
	d := w.discover(ctx)
	var keys []string
	for key, owners := range d.owners {
		if owners[member] {
			keys = append(keys, key)
		}
	}
	for key := range previous.Entries {
		if w.validKey(key) && d.owners[key] == nil {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	entries := make(map[string]entry)
	var notices []string
	for _, key := range keys {
		result := w.observe(ctx, member, key, previous.Entries[key])
		repo, _, _ := strings.Cut(key, "#")
		if d.owners[key] == nil && !slices.Contains(d.failed, repo) && result.Status == "current" {
			continue
		}
		entries[key] = result
		switch result.Status {
		case "pending":
			notices = append(notices, fmt.Sprintf("%s %s head %s delivery %s", key, result.State, result.Head, result.Token))
		case "failed":
			notices = append(notices, key+" watch check failed")
		}
	}
	if ctx.Err() != nil {
		return nil, errors.New("interrupted")
	}
	now := w.Now().UnixMilli()
	record := receipt{UpdatedAt: &now, Entries: entries, FailedRepos: d.failed}
	if err := privatejson.Write(filepath.Join(w.local, member+".json"), record, 0600); err != nil {
		return nil, errors.New("cannot save local watch receipt")
	}
	if err := privatejson.Write(filepath.Join(w.shared, member+".json"), record, w.sharedMode); err != nil {
		return nil, errors.New("cannot save status watch receipt")
	}
	return append(notices, discoveryNotices(d.failed)...), nil
}

func discoveryNotices(repos []string) []string {
	var notices []string
	for _, repo := range repos {
		notices = append(notices, repo+" open PR discovery failed")
	}
	return notices
}

func (w *watcher) audit(ctx context.Context) []string {
	d := w.discover(ctx)
	now := w.Now().UnixMilli()
	issues := discoveryNotices(d.failed)
	for _, member := range w.members {
		record, err := readReceipt(w.shared, member)
		if err != nil {
			issues = append(issues, member+" watch receipt unreadable")
			continue
		}
		reported := make(map[string]bool)
		for key, owners := range d.owners {
			if !owners[member] {
				continue
			}
			repo, _, _ := strings.Cut(key, "#")
			if slices.Contains(record.FailedRepos, repo) && !reported[repo] {
				issues = append(issues, repo+" "+member+" open PR discovery failed")
				reported[repo] = true
			}
			item, found := record.Entries[key]
			switch {
			case !found:
				issues = append(issues, key+" "+member+" missing watch receipt")
			case item.Status == "failed":
				issues = append(issues, key+" "+member+" watch check failed")
			case now-*record.UpdatedAt > (4 * interval).Milliseconds():
				issues = append(issues, key+" "+member+" watch receipt stale")
			}
		}
		for key, item := range record.Entries {
			owners := d.owners[key]
			if w.validKey(key) && (owners == nil || owners[member]) && item.Token != "" &&
				item.PendingSince != nil && now-*item.PendingSince >= (2*time.Hour).Milliseconds() {
				issues = append(issues, key+" "+member+" overdue delivery "+item.Token)
			}
		}
	}
	sort.Strings(issues)
	return issues
}
