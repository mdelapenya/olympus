package supervisor

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/slackwire"
	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
	"github.com/mdelapenya/olympus/internal/wake"
)

type githubRoute struct {
	Observer       string
	InstallationID int64 `json:"installation_id"`
	RepositoryID   int64 `json:"repository_id"`
	Repository     string
	Members        []string
	Readers        map[string]int64 `json:"reading_installations"`
}
type githubConfig struct {
	Enabled bool
	URL     string
	CA      string `json:"ca_file"`
	Cert    string `json:"cert_file"`
	Key     string `json:"key_file"`
	Routes  []githubRoute
	Budgets []struct {
		Installation int64 `json:"installation_id"`
		Limit        int   `json:"requests_per_hour"`
	}
}
type githubWork struct {
	Epoch              string
	Item               wake.Item
	Member, Repository string
	Deferred           time.Time
	Scheduled          bool
}
type githubState struct {
	Version int
	Epoch   string
	High    map[string]int64
	Pending map[string]githubWork
	Usage   map[int64]githubUsage
}

// Only the daemon holding the root lock opens this file. The mutex also
// serializes member completions and quota reservations with relay commits.
type githubInbox struct {
	reconciliation *reconciliationOwner
	mu             sync.Mutex
	config         githubConfig
	path           string
	client         *http.Client
	members        map[string]*subscription
	limits         map[int64]int
	state          githubState
	stopped        bool
}

var epochPattern = regexp.MustCompile("^[0-9a-f]{64}$")
var observerPattern = regexp.MustCompile("^[a-z0-9_-]{1,48}$")
var inboxUnavailable = errors.New("GitHub wake unavailable, check private configuration, relay and inbox")

func openGithubInbox(root string, groups map[string]*channelGroup) (*githubInbox, error) {
	h, err := loadGithubInbox(root, groups)
	if err != nil || h == nil {
		return h, err
	}
	// Rebuild the legacy fan-out for newly enrolled members while an
	// object still has pending subscribers.
	for _, w := range h.state.Pending {
		if r, ok := h.route(w.Item.Key); ok && r.Repository == w.Repository {
			for _, m := range r.Members {
				next := key(m, w.Item.Key)
				if _, present := h.state.Pending[next]; !present && h.state.High[next] == 0 {
					copy := w
					copy.Member, copy.Scheduled = m, false
					h.state.Pending[next] = copy
					if w.Epoch == h.state.Epoch {
						h.state.High[next] = w.Item.Generation
					}
				}
			}
		}
	}
	if h.state.Epoch != "" && h.save() != nil {
		return nil, inboxUnavailable
	}
	h.attach()
	return h, nil
}

// Load and validate the checkpoint without rewriting it or attaching a
// consumer. Selected recovery keeps the exact historical recipients.
func loadGithubInbox(root string, groups map[string]*channelGroup) (*githubInbox, error) {
	var c githubConfig
	err := readPrivate(filepath.Join(root, "github-wake.json"), &c)
	if os.IsNotExist(err) || err == nil && !c.Enabled {
		return nil, nil
	}
	u, parseErr := url.Parse(c.URL)
	if err != nil || parseErr != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || c.URL != "https://"+u.Host || len(c.Routes) == 0 {
		return nil, inboxUnavailable
	}
	h := &githubInbox{config: c, path: filepath.Join(root, "github-inbox.json"), members: map[string]*subscription{}, limits: map[int64]int{}}
	for _, g := range groups {
		for _, f := range g.members {
			h.members[f.policy.Handle] = f
		}
	}
	for _, b := range c.Budgets {
		if _, ok := h.limits[b.Installation]; ok || b.Installation <= 0 || b.Limit < 0 {
			return nil, inboxUnavailable
		}
		h.limits[b.Installation] = b.Limit
	}
	names := map[int64]string{}
	ids := map[string]int64{}
	bindings := map[wake.Key]bool{}
	for _, r := range c.Routes {
		k := wake.Key{Observer: r.Observer, InstallationID: r.InstallationID, RepositoryID: r.RepositoryID}
		folded := strings.ToLower(r.Repository)
		if !observerPattern.MatchString(r.Observer) || r.InstallationID <= 0 || r.RepositoryID <= 0 || len(r.Members) == 0 || bindings[k] || names[r.RepositoryID] != "" && names[r.RepositoryID] != r.Repository || ids[folded] != 0 && ids[folded] != r.RepositoryID {
			return nil, inboxUnavailable
		}
		bindings[k], names[r.RepositoryID], ids[folded] = true, r.Repository, r.RepositoryID
		seen := map[string]bool{}
		for _, m := range r.Members {
			f := h.members[m]
			if f == nil || seen[m] || f.policy.Lifecycle.Enabled {
				return nil, inboxUnavailable
			}
			seen[m] = true
			if _, err := f.repositoryPolicy(r.Repository); err != nil {
				return nil, inboxUnavailable
			}
		}
		for m, id := range r.Readers {
			if !seen[m] || id <= 0 {
				return nil, inboxUnavailable
			}
		}
	}
	info, err := os.Lstat(c.Key)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, inboxUnavailable
	}
	cert, err := tls.LoadX509KeyPair(c.Cert, c.Key)
	if err != nil {
		return nil, inboxUnavailable
	}
	roots := x509.NewCertPool()
	pem, err := os.ReadFile(c.CA)
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		return nil, inboxUnavailable
	}
	h.client = slackwire.Client(&http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: roots, Certificates: []tls.Certificate{cert}}}})
	if err = readPrivate(h.path, &h.state); os.IsNotExist(err) {
		h.state = githubState{Version: 1, High: map[string]int64{}, Pending: map[string]githubWork{}, Usage: map[int64]githubUsage{}}
	} else if err != nil || h.state.Version != 1 || h.state.Pending == nil || h.state.High == nil || h.state.Usage == nil || !epochPattern.MatchString(h.state.Epoch) {
		return nil, inboxUnavailable
	}
	for id, w := range h.state.Pending {
		if id != key(w.Member, w.Item.Key) || !validItem(w.Item) || w.Deferred.IsZero() || !epochPattern.MatchString(w.Epoch) || (w.Epoch == h.state.Epoch && h.state.High[id] != w.Item.Generation) {
			return nil, inboxUnavailable
		}
	}
	return h, nil
}

func (h *githubInbox) attach() {
	for _, f := range h.members {
		f.github = h
		f.githubWake = make(chan struct{}, 1)
	}
	h.signal()
}
func (f *subscription) repositoryPolicy(repo string) (Policy, error) {
	var p Policy
	if readPrivate(filepath.Join(f.dir, "policy.json"), &p) != nil || p != f.policy {
		return Policy{}, changed
	}
	if p.Repo == repo {
		return p, nil
	}
	routes, err := reviewPolicies(f.dir, p)
	if err != nil || routes[repo].Repo != repo || repo == "" {
		return Policy{}, changed
	}
	return routes[repo], nil
}
func (h *githubInbox) route(k wake.Key) (githubRoute, bool) {
	for _, r := range h.config.Routes {
		if r.Observer == k.Observer && r.InstallationID == k.InstallationID && r.RepositoryID == k.RepositoryID {
			return r, true
		}
	}
	return githubRoute{}, false
}
func validItem(i wake.Item) bool {
	return i.Number > 0 && i.Generation > 0 && !i.FirstPending.IsZero() && (i.Kind == wake.Issue || i.Kind == wake.PR)
}
func (h *githubInbox) save() error {
	if h.stopped || privatejson.WriteDurable(h.path, h.state, 0600) != nil {
		h.stopped = true
		return inboxUnavailable
	}
	return nil
}
func signalMember(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}
func (h *githubInbox) signal() {
	for _, w := range h.state.Pending {
		if f := h.members[w.Member]; f != nil && !w.Scheduled {
			signalMember(f.githubWake)
		}
	}
}
func (h *githubInbox) accept(b wake.Batch) error {
	return h.acceptContext(context.Background(), b)
}
func (h *githubInbox) acceptContext(ctx context.Context, b wake.Batch) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped || b.Version != wake.Version || !epochPattern.MatchString(b.Epoch) || len(b.Items) > wake.PageSize || b.Items == nil {
		return inboxUnavailable
	}
	for _, i := range b.Items {
		if _, ok := h.route(i.Key); !ok || !validItem(i) {
			return inboxUnavailable
		}
	}
	var addressed map[wake.Item][]string
	if h.reconciliation != nil {
		var err error
		addressed, err = h.reconciliation.relayFanout(ctx, b, h.route)
		if err != nil {
			return err
		}
	}
	reset := h.state.Epoch != b.Epoch
	if reset {
		h.state.Epoch = b.Epoch
		h.state.High = map[string]int64{}
	}
	if !reset && len(b.Items) == 0 {
		return nil
	}
	for _, i := range b.Items {
		r, _ := h.route(i.Key)
		members := r.Members
		if addressed != nil {
			members = addressed[i]
		}
		for _, m := range members {
			id := key(m, i.Key)
			if h.state.High[id] >= i.Generation {
				continue
			}
			h.state.High[id] = i.Generation
			h.state.Pending[id] = githubWork{Epoch: b.Epoch, Item: i, Member: m, Repository: r.Repository, Deferred: time.Now().UTC()}
		}
	}
	if err := h.save(); err != nil {
		return err
	}
	if reset {
		h.reconcile()
	}
	h.signal()
	return nil
}
func (h *githubInbox) reconcile() {
	for _, f := range h.members {
		signalMember(f.wake)
	}
}
func (h *githubInbox) poll(ctx context.Context, after string) (string, error) {
	path := h.config.URL + "/v1/dirty"
	if after != "" {
		path += "?after=" + url.QueryEscape(after)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, path, nil)
	if err != nil {
		return "", inboxUnavailable
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return "", inboxUnavailable
	}
	defer resp.Body.Close()
	var b wake.Batch
	body, err := slackwire.ReadResponse(resp.Body, 1<<20)
	if err != nil {
		return "", inboxUnavailable
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if resp.StatusCode != http.StatusOK || dec.Decode(&b) != nil || dec.Decode(new(any)) != io.EOF || h.acceptContext(ctx, b) != nil {
		return "", inboxUnavailable
	}
	if len(b.Items) == 0 {
		return "", nil
	}
	var data bytes.Buffer
	if json.NewEncoder(&data).Encode(b) != nil {
		return "", inboxUnavailable
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodPost, h.config.URL+"/v1/ack", &data)
	if err != nil {
		return "", inboxUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err = h.client.Do(req)
	if err != nil {
		return "", inboxUnavailable
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return "", inboxUnavailable
	}
	return b.Next, nil
}

func (h *githubInbox) run(ctx context.Context, report func(error)) {
	defer h.client.CloseIdleConnections()
	var after string
	var retry retrySchedule
	var lastLagReport time.Time
	for ctx.Err() == nil {
		next, err := h.poll(ctx, after)
		after = next
		h.mu.Lock()
		stopped := h.stopped
		lagged := 0
		for _, w := range h.state.Pending {
			if time.Since(w.Item.FirstPending) > 5*time.Minute {
				lagged++
			}
		}
		h.signal()
		h.mu.Unlock()
		if lagged > 0 && time.Since(lastLagReport) > time.Minute {
			lastLagReport = time.Now()
			report(fmt.Errorf("GitHub wake lag over five minutes for %d subscriptions, check provider quota, grants and scanner", lagged))
		}
		if stopped {
			report(fmt.Errorf("%w: checkpoint failed", inboxUnavailable))
			return
		}
		if err == nil {
			if retry.failures > 0 {
				h.reconcile()
			}
			retry.failures = 0
			continue
		}
		report(inboxUnavailable)
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(time.Minute, retry.next(5*time.Second, err))):
		}
	}
}
func (h *githubInbox) authorized(w githubWork) bool {
	r, ok := h.route(w.Item.Key)
	return ok && r.Repository == w.Repository && slices.Contains(r.Members, w.Member)
}

// A scheduled selected pass can finish a wake even when its optional
// targeted budget is exhausted. Prune only the compatibility entry whose
// exact typed recipient reached a terminal disposition.
func (h *githubInbox) completeSelected(ctx context.Context, member, repo string) error {
	if h.reconciliation == nil {
		return invalid
	}
	h.mu.Lock()
	pending := map[string]githubWork{}
	for id, work := range h.state.Pending {
		if work.Member == member && work.Repository == repo && h.authorized(work) {
			pending[id] = work
		}
	}
	h.mu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	owner := h.reconciliation
	state, _, err := owner.writer.Snapshot(ctx, reconstore.Scope{Members: []assignment.MemberKey{owner.member(member)}})
	if err != nil {
		return err
	}
	complete := make([]string, 0, len(pending))
	for id, work := range pending {
		recipient := owner.relayRecipient(work)
		if row, ok := state.Records[recipient.Key()].Value.(reconstore.Recipient); ok && terminalRelayRecipient(row) {
			complete = append(complete, id)
		}
	}
	if len(complete) == 0 {
		return nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped {
		return inboxUnavailable
	}
	changed := false
	for _, id := range complete {
		if h.state.Pending[id] == pending[id] {
			delete(h.state.Pending, id)
			changed = true
		}
	}
	if changed {
		return h.save()
	}
	return nil
}

func terminalRelayRecipient(row reconstore.Recipient) bool {
	return row.State == assignment.EventDelivered || row.State == assignment.EventRejected
}

func (h *githubInbox) checkpointSelected(id string, work githubWork, row reconstore.Recipient) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopped || h.state.Pending[id] != work {
		return nil
	}
	if terminalRelayRecipient(row) {
		delete(h.state.Pending, id)
	} else {
		// The typed recipient remains pending. Scheduled reconciliation owns
		// subsequent reads even if the relay does not send another hint.
		work.Scheduled = true
		h.state.Pending[id] = work
	}
	return h.save()
}
