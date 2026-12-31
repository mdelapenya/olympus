package supervisor

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
	"golang.org/x/sys/unix"
)

const selectorFile = "reconciliation-selector.json"

var errSelected = errors.New("reconciliation store selected; use the root daemon or reconciliation status")
var errStore = errors.New("selected reconciliation store unavailable")

type runtimeSelector struct {
	Version       int
	Backend, Mode string
	Metadata      reconstore.Metadata
	Dirty         bool
}

type runtimeConfig struct {
	Shadow        bool
	Members       map[string]runtimeMemberPin
	Repositories  map[string]assignment.RepoKey
	ClockProfiles map[string]reconpolicy.ClockProfile
}

type runtimeMemberPin struct {
	Epoch                                                     uint64
	Workspace, Channel, Bot, Guest, Sandbox, Runtime, Primary string
	Readers                                                   map[string]reconpolicy.ForgePrincipal
}

func readRuntimeSelector(dir string) (runtimeSelector, bool, error) {
	var s runtimeSelector
	err := readPrivate(filepath.Join(dir, selectorFile), &s)
	if os.IsNotExist(err) {
		return s, false, nil
	}
	if err != nil || s.Version != 1 || s.Backend != "dolt" ||
		s.Metadata.Schema != reconstore.SchemaVersion || !name.MatchString(s.Metadata.Installation) ||
		s.Metadata.Epoch == 0 || s.Metadata.Manifest == (assignment.Digest{}) ||
		s.Mode != "active" && s.Mode != "delivery-only" && s.Mode != "shadow" ||
		s.Mode == "active" && !s.Dirty {
		return s, true, invalid
	}
	return s, true, nil
}

func selectedRoot(dir string) (string, bool, error) {
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false, invalid
	}
	for path := real; ; path = filepath.Dir(path) {
		_, found, err := readRuntimeSelector(path)
		if found || err != nil {
			return path, found, err
		}
		if filepath.Dir(path) == path {
			return "", false, nil
		}
	}
}

func lockRuntimeRoot(root string) (*os.File, error) {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, invalid
	}
	lock, err := os.Open(root)
	if err != nil {
		return nil, invalid
	}
	actual, err := lock.Stat()
	if err != nil || !os.SameFile(info, actual) || unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		lock.Close()
		return nil, errors.New("daemon already running or lock unavailable")
	}
	return lock, nil
}

func privateDSN(root, file string) (string, error) {
	var dsn string
	if readPrivate(filepath.Join(root, file), &dsn) != nil || dsn == "" {
		return "", errStore
	}
	return dsn, nil
}

func openRuntimeStore(ctx context.Context, root, file string, meta reconstore.Metadata) (*reconstore.Store, error) {
	dsn, err := privateDSN(root, file)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, launchWindow)
	defer cancel()
	store, err := reconstore.Open(ctx, dsn, meta)
	if err != nil {
		return nil, errStore
	}
	return store, nil
}

func runtimeSQLFile(s runtimeSelector) string {
	if s.Mode == "shadow" {
		return "reconciliation-shadow-sql.json"
	}
	return "reconciliation-sql.json"
}

type selectedRuntime struct {
	root     string
	selector runtimeSelector
	config   runtimeConfig
	owner    *reconciliationOwner
	members  map[string]*subscription
	// clients are built from the current host-owned bridge and private policy.
	client          func(string, Policy) service
	additionalRoles selectedAdditionalRoles
	slackOnly       selectedSlackOnlyExecutor
}

func newSelectedRuntime(root string, selector runtimeSelector, cfg runtimeConfig, groups map[string]*channelGroup, writer reconstore.Writer) (*selectedRuntime, error) {
	if writer == nil || len(cfg.Repositories) == 0 || len(cfg.Members) == 0 || cfg.Shadow != (selector.Mode == "shadow") {
		return nil, invalid
	}
	rt := &selectedRuntime{root: root, selector: selector, config: cfg, members: map[string]*subscription{}}
	rt.client = func(dir string, p Policy) service {
		repo := ""
		if p.secondary {
			repo = p.Repo
		}
		return service{p, "guest", "guest", "guest", repositoryClient(dir, p.Guest, repo)}
	}
	owner := &reconciliationOwner{writer: writer, installation: selector.Metadata.Installation, epoch: selector.Metadata.Epoch,
		clockProfiles: cfg.ClockProfiles, repositories: map[string]reconciliationRepo{},
		detailRecovery: &detailReadRecovery{scopes: map[reconstore.ScanScope]bool{}}}
	rt.owner = owner
	seen := map[assignment.RepoKey]bool{}
	for repo, id := range cfg.Repositories {
		a, b, _ := strings.Cut(repo, "/")
		if !name.MatchString(a) || !name.MatchString(b) || !id.Valid() || seen[id] {
			return nil, invalid
		}
		seen[id] = true
		owner.repositories[repo] = reconciliationRepo{key: id}
	}
	for _, group := range groups {
		for _, f := range group.members {
			pin, ok := cfg.Members[f.policy.Handle]
			if !ok || !pin.matches(f.policy) || !cfg.Repositories[pin.Primary].Valid() || len(pin.Readers) == 0 {
				return nil, invalid
			}
			for repo, reader := range pin.Readers {
				if !cfg.Repositories[repo].Valid() || reader.Actor.Login != f.policy.Reviewer || reader.App == 0 || reader.Installation == 0 {
					return nil, invalid
				}
			}
			if pin.Readers[pin.Primary].Installation == 0 {
				return nil, invalid
			}
			rt.members[f.policy.Handle] = f
		}
	}
	if len(rt.members) != len(cfg.Members) {
		return nil, invalid
	}
	owner.memberDirectory = func(k assignment.MemberKey) string {
		if f := rt.members[k.Member]; k.Installation == owner.installation && f != nil {
			return f.dir
		}
		return ""
	}
	owner.repositoryReader = func(s service) string {
		if reader := cfg.Members[s.Handle].Readers[s.Repo]; reader.Installation != 0 {
			return fmt.Sprintf("%s/%d/%d", reader.Actor.Login, reader.App, reader.Installation)
		}
		return ""
	}
	owner.reviewProof = rt.reviewProof
	rt.additionalRoles.readChild = rt.readNativeTeamChild
	owner.planProof = rt.readPlanApproval
	owner.verifyTurn = rt.verifyAdditionalRoleTurn
	return rt, nil
}

func (p runtimeMemberPin) matches(current Policy) bool {
	return p.Epoch != 0 && current.Workspace == p.Workspace && current.Channel == p.Channel && current.Bot == p.Bot &&
		current.Guest == p.Guest && current.SandboxID == p.Sandbox && current.Runtime == p.Runtime && current.Repo == p.Primary &&
		p.Readers[p.Primary].Actor.Login == current.Reviewer
}

func (rt *selectedRuntime) currentRepository(handle, repo string) (service, Policy, error) {
	var primary Policy
	f := rt.members[handle]
	if f == nil || readPrivate(filepath.Join(f.dir, "policy.json"), &primary) != nil || !primary.valid() ||
		!primary.GuestAPI || primary.Handle != handle || !rt.config.Members[handle].matches(primary) {
		return service{}, Policy{}, invalid
	}
	p := primary
	if repo != primary.Repo {
		routes, err := reviewPolicies(f.dir, primary)
		if err != nil {
			return service{}, primary, err
		}
		var ok bool
		if p, ok = routes[repo]; !ok {
			return service{}, primary, changed
		}
	}
	return rt.client(f.dir, p), primary, nil
}

func (rt *selectedRuntime) current(handle, repo string) (service, Policy, *reviewEnrollment, mentionConfig, error) {
	s, primary, err := rt.currentRepository(handle, repo)
	if err != nil {
		return service{}, primary, nil, mentionConfig{}, err
	}
	dir := rt.members[handle].dir
	cfg, err := readMentionConfig(dir, primary)
	if err != nil {
		return service{}, primary, nil, cfg, err
	}
	native, err := reviewConfig(dir, primary)
	if err != nil {
		return service{}, primary, nil, cfg, err
	}
	if s.secondary {
		native = native.secondary(s.Policy)
	}
	return s, primary, native, cfg, nil
}

func (rt *selectedRuntime) run(ctx context.Context, diag io.Writer) error {
	// All goroutines share this root-owned writer. An independent process
	// cannot reach the SQL mutation path or inherit authority to run sbx.
	var hub *githubInbox
	if rt.selector.Mode != "shadow" {
		for _, f := range rt.members {
			owner, err := publisherLock(f.policy.Workspace, f.policy.Bot)
			if err != nil {
				return err
			}
			defer owner.Close()
		}
		var err error
		hub, err = rt.loadRelayInbox()
		if err != nil {
			fmt.Fprintln(diag, err)
		}
		if hub != nil {
			defer hub.client.CloseIdleConnections()
			var retry retrySchedule
			for ctx.Err() == nil {
				err := rt.owner.restoreRelayRecipients(ctx, hub)
				if err == nil {
					hub.reconciliation = rt.owner
					hub.attach()
					break
				}
				fmt.Fprintln(diag, "GitHub relay checkpoint recovery pending")
				timer := time.NewTimer(min(75*time.Second, retry.next(time.Second, err)))
				select {
				case <-ctx.Done():
				case <-timer.C:
				}
				timer.Stop()
			}
			if ctx.Err() != nil {
				return nil
			}
		}
	}
	return rt.runLoops(ctx, hub, diag)
}

func serveSelectedDaemon(ctx context.Context, root string, selector runtimeSelector, diag io.Writer) error {
	if !selector.Dirty {
		fmt.Fprintln(diag, "selected reconciliation store staged")
		return nil
	}
	groups, err := loadGroups(root)
	if err != nil {
		return err
	}
	var cfg runtimeConfig
	if readPrivate(filepath.Join(root, "reconciliation-config.json"), &cfg) != nil {
		return invalid
	}
	var schedule retrySchedule
	for ctx.Err() == nil {
		store, err := openRuntimeStore(ctx, root, runtimeSQLFile(selector), selector.Metadata)
		if err == nil {
			defer store.Close()
			rt, err := newSelectedRuntime(root, selector, cfg, groups, store)
			if err != nil {
				return err
			}
			return rt.run(ctx, diag)
		}
		fmt.Fprintln(diag, errStore)
		timer := time.NewTimer(min(75*time.Second, schedule.next(time.Second, err)))
		select {
		case <-ctx.Done():
		case <-timer.C:
		}
		timer.Stop()
	}
	return nil
}

func (rt *selectedRuntime) loadRelayInbox() (*githubInbox, error) {
	group := &channelGroup{}
	for _, f := range rt.members {
		group.members = append(group.members, f)
	}
	hub, err := loadGithubInbox(rt.root, map[string]*channelGroup{"selected": group})
	if err != nil || hub == nil {
		return hub, err
	}
	if !rt.relayPinsMatch(hub) {
		hub.client.CloseIdleConnections()
		return nil, errors.New("GitHub relay reader pins disagree with selected enrollment")
	}
	return hub, nil
}

func (rt *selectedRuntime) relayPinsMatch(h *githubInbox) bool {
	for _, route := range h.config.Routes {
		pinned, ok := rt.config.Repositories[route.Repository]
		if !ok || pinned != (assignment.RepoKey{Host: "github.com", ID: uint64(route.RepositoryID)}) {
			return false
		}
		for _, member := range route.Members {
			reader := rt.config.Members[member].Readers[route.Repository]
			if reader.Installation != uint64(route.Readers[member]) {
				return false
			}
		}
	}
	return true
}
