package factory

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

type AdoptInput struct {
	GitHubApp string `json:"githubApp,omitempty"`
	Sandbox   string `json:"sandbox,omitempty"`
	SandboxID string `json:"sandboxId,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Runtime   string `json:"runtime,omitempty"`
	Role      string `json:"role,omitempty"`
	Mapping   string `json:"mapping,omitempty"`
	Host      bool   `json:"host,omitempty"`
}
type AdoptionPlan struct {
	Root        string           `json:"root"`
	Name        string           `json:"name"`
	Record      EnrollmentRecord `json:"record"`
	Fingerprint string           `json:"fingerprint"`
	Input       AdoptInput       `json:"input"`
	original    Metadata
	settings    Metadata
	proposed    Metadata
	rootInfo    os.FileInfo
	hostInfo    os.FileInfo
	seal        string
}
type DiscoveryRow struct {
	Name       string   `json:"name"`
	Runtime    string   `json:"runtime,omitempty"`
	TargetKind string   `json:"targetKind,omitempty"`
	Sandbox    string   `json:"sandbox,omitempty"`
	SandboxID  string   `json:"sandboxId,omitempty"`
	Status     string   `json:"status"`
	Action     string   `json:"action"`
	Issues     []string `json:"issues,omitempty"`
}
type DiscoveryReport struct {
	Rows   []DiscoveryRow `json:"rows"`
	Issues []string       `json:"issues,omitempty"`
}
type AgentInspection struct {
	Capabilities *HostCapabilities `json:"capabilities,omitempty"`
	Name         string            `json:"name,omitempty"`
	Record       EnrollmentRecord  `json:"record"`
	Status       string            `json:"status"`
	Verified     bool              `json:"verified"`
	Diagnostics  []string          `json:"diagnostics,omitempty"`
	Agents       []AgentInspection `json:"agents,omitempty"`
}

func adoptionRecord(m Metadata) EnrollmentRecord {
	return EnrollmentRecord{Host: verifyString(m, "host"), Role: verifyString(m, "role"), Runtime: verifyString(m, "runtime"), Sandbox: verifyString(m, "sandbox"), SandboxID: verifyString(m, "sandboxId"), Repository: verifyString(m, "repository"), GitHubApp: verifyString(m, "githubApp"), SlackBotUser: verifyString(m, "slackBotUser")}
}
func adoptionDigest(v any) string {

	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
func (p AdoptionPlan) signature() string {
	return adoptionDigest([]any{p.Root, p.Name, p.Record, p.Fingerprint, p.Input, p.proposed})
}

// Host App slugs must also be usable in the team watcher.
var hostApp = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// Match sbx sandboxlib validation; engineer handles use their separate grammar.
var sandboxName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]+$`)

func validSandboxName(name string) bool { return name != "default" && sandboxName.MatchString(name) }

// sandboxInventory refuses duplicate identities, including duplicates unrelated
// to the selected target. A name is never a substitute for its immutable ID.
func (s Service) sandboxInventory(ctx context.Context, canonical bool) ([]Metadata, error) {
	args := []string{"ls", "--format", "json"}
	if canonical {
		args = []string{"ls", "--json"}
	}
	out, err := s.runSandbox(ctx, "sbx ls failed. Install or repair sbx, then retry discovery.", args...)
	if err != nil {
		return nil, err
	}
	if len(out) > maxMetadata {
		return nil, errors.New("Could not read the local sandbox inventory.")
	}
	var rows []Metadata
	if json.Unmarshal(out, &rows) != nil || rows == nil {
		return nil, errors.New("Could not read the local sandbox inventory.")
	}
	names, ids := map[string]bool{}, map[string]bool{}
	for _, row := range rows {
		name, id := verifyString(row, "name"), verifyString(row, "id")
		if !validSandboxName(name) || id == "" || strings.ContainsAny(id, "\r\n\x00\x1b") {
			return nil, errors.New("Could not identify the sandbox.")
		}
		if names[name] || ids[id] {
			return nil, errors.New("Ambiguous sandbox inventory: duplicate name or ID. Reconcile sbx inventory before retrying.")
		}
		names[name] = true
		ids[id] = true
	}
	return rows, nil
}
func sandboxStopped(row Metadata) bool {
	state := strings.ToLower(verifyString(row, "status"))
	if state == "" {
		state = strings.ToLower(verifyString(row, "state"))
	}
	return state != "" && state != "running" && state != "ready" && state != "active"
}
func (s Service) adoptionTarget(ctx context.Context, name, id string) (string, error) {
	rows, err := s.sandboxInventory(ctx, true)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		if verifyString(row, "name") != name {
			continue
		}
		current := verifyString(row, "id")
		if id != "" && id != current {
			return "", errors.New("Sandbox identity changed. Discover again and explicitly select its current ID.")
		}
		if sandboxStopped(row) {
			return "", errors.New("Sandbox is stopped or unavailable. Recover it separately before adoption.")
		}
		return current, nil
	}
	return "", errors.New("Selected sandbox is missing. Run agent discover and select an existing sandbox.")
}

func (s Service) PlanAdoption(ctx context.Context, directory, name string, input AdoptInput) (AdoptionPlan, error) {
	var p AdoptionPlan
	if !handle.MatchString(name) || len(name) > 40 || input.Host == (input.Sandbox != "") || (!input.Host && input.Workspace != "") || (input.Host && input.SandboxID != "") {
		return p, errors.New("Choose --sandbox NAME or --host --workspace PATH for adoption.")
	}
	root, err := s.openTeamRoot(ctx, directory)
	if err != nil {
		return p, err
	}
	defer root.Close()
	settings, err := ReadSettings(root)
	if err != nil {
		return p, err
	}
	verification, err := parseVerifySettings(settings)
	if err != nil {
		return p, err
	}
	inventory, err := ReadAgents(root)
	if err != nil {
		return p, err
	}
	if raw, ok := inventory[name]; ok {
		var existing Metadata
		if json.Unmarshal(raw, &existing) != nil || existing == nil {
			return p, errors.New("Existing enrollment must be an object. Reconcile inventory before adoption.")
		}
	}
	proposed := metadataObject(inventory[name])
	if proposed == nil {
		proposed = Metadata{}
	}
	p = AdoptionPlan{Root: root.Name(), Name: name, Input: input, original: inventory, settings: settings, proposed: proposed}
	p.rootInfo, _ = root.Stat()
	if input.Runtime == "" {
		input.Runtime = verifyString(proposed, "runtime")
		if input.Runtime == "" {
			input.Runtime = "codex"
		}
	}
	if input.Role == "" {
		input.Role = verifyString(proposed, "role")
		if input.Role == "" {
			input.Role = "engineer"
		}
	}
	if (input.Runtime != "codex" && input.Runtime != "claude") || !enrollmentRole.MatchString(input.Role) {
		return AdoptionPlan{}, errors.New("Use runtime codex or claude and a valid role.")
	}
	if input.GitHubApp != "" && (!input.Host || !hostApp.MatchString(input.GitHubApp)) {
		return p, errors.New("Supply a lowercase GitHub App slug for a host.")
	}
	if input.Host {
		if raw, ok := proposed["githubApp"]; ok {
			var existing *string
			if json.Unmarshal(raw, &existing) != nil || existing == nil || *existing != "" && !githubName.MatchString(*existing) {
				return p, errors.New("Invalid GitHub App in host enrollment.")
			}
			if input.GitHubApp != "" && *existing != "" && *existing != input.GitHubApp {
				return p, errors.New("Reconcile the existing GitHub App before host enrollment.")
			}
		}
		if input.GitHubApp != "" {
			proposed["githubApp"] = jsonString(input.GitHubApp)
		}
		if input.Workspace == "" {
			return AdoptionPlan{}, errors.New("Host adoption requires --workspace PATH.")
		}
		absoluteWorkspace, absErr := filepath.Abs(input.Workspace)
		workspace, err := canonicalPath(input.Workspace)
		if absErr != nil || err != nil || workspace != absoluteWorkspace {
			return AdoptionPlan{}, errors.New("Use an absolute canonical host checkout without symbolic links.")
		}
		if !outsideMounts(workspace, []string{root.Name(), s.FactoryRoot}) || !outsideMounts(root.Name(), []string{workspace}) || !outsideMounts(s.FactoryRoot, []string{workspace}) {
			return AdoptionPlan{}, errors.New("Use a host checkout separate from factory and team metadata.")
		}
		top, err := s.setupGit(ctx, workspace, "rev-parse", "--show-toplevel")
		if err != nil || top != workspace {
			return AdoptionPlan{}, errors.New("Pass the root of the authorized host checkout.")
		}
		if verifyString(proposed, "sandbox") != "" || verifyString(proposed, "sandboxId") != "" || (verifyString(proposed, "host") != "" && verifyString(proposed, "host") != workspace) {
			return AdoptionPlan{}, errors.New("Existing enrollment targets a different location. Reconcile it explicitly before adoption.")
		}
		p.Input.Workspace = workspace
		p.hostInfo, err = os.Stat(workspace)
		if err != nil {
			return AdoptionPlan{}, errors.New("Could not identify the authorized host checkout.")
		}
		proposed["host"] = jsonString(workspace)
		delete(proposed, "sandbox")
		delete(proposed, "sandboxId")
	} else {
		if !validSandboxName(input.Sandbox) {
			return AdoptionPlan{}, errors.New("Use an exact sandbox name from agent discover.")
		}
		id, err := s.adoptionTarget(ctx, input.Sandbox, input.SandboxID)
		if err != nil {
			return AdoptionPlan{}, err
		}
		if verifyString(proposed, "host") != "" || (verifyString(proposed, "sandbox") != "" && verifyString(proposed, "sandbox") != input.Sandbox) || (verifyString(proposed, "sandboxId") != "" && verifyString(proposed, "sandboxId") != id) {
			return AdoptionPlan{}, errors.New("Existing enrollment targets a different sandbox or ID. Reconcile it explicitly before adoption.")
		}
		proposed["sandbox"], proposed["sandboxId"] = jsonString(input.Sandbox), jsonString(id)
		delete(proposed, "host")
	}
	if !input.Host {
		if err = s.installedAdoptionIdentity(ctx, input.Sandbox, proposed, verification); err != nil {
			return AdoptionPlan{}, err
		}
		if _, err = s.adoptionTarget(ctx, input.Sandbox, verifyString(proposed, "sandboxId")); err != nil {
			return AdoptionPlan{}, err
		}
	}
	proposed["runtime"], proposed["role"] = jsonString(input.Runtime), jsonString(input.Role)
	if input.Mapping != "" {
		if err := validateAdoptionMapping(input.Mapping, name, proposed); err != nil {
			return AdoptionPlan{}, err
		}
	}
	if err := (verificationSnapshot{inventory: inventory, settings: settings}).unchanged(root); err != nil {
		return AdoptionPlan{}, err
	}
	p.Record = adoptionRecord(proposed)
	p.Input.Runtime, p.Input.Role = input.Runtime, input.Role
	p.Fingerprint = adoptionDigest([]any{p.Root, p.settings, p.original})
	p.seal = p.signature()
	return p, nil
}

// Mapping supplies corroborating target evidence, never authority to replace a
// pinned enrollment or execute a command obtained from tracked metadata.
func readPrivateMapping(path string) ([]byte, error) {
	absolute, absErr := filepath.Abs(path)
	canonical, canonicalErr := canonicalPath(path)
	if absErr != nil || canonicalErr != nil || absolute != canonical {
		return nil, errors.New("Use a regular owner-only private mapping file without symbolic links.")
	}
	data, err := readEnrollmentFile(canonical, true)
	if err != nil {
		return nil, errors.New("Use a regular owner-only private mapping file.")
	}
	return data, nil
}
func readAdoptionMapping(path string) (Metadata, error) {
	data, err := readPrivateMapping(path)
	if err != nil {
		return nil, err
	}
	var mapping Metadata
	if json.Unmarshal(data, &mapping) != nil || mapping == nil {
		return nil, errors.New("Invalid private mapping.")
	}
	for name, raw := range mapping {
		var row Metadata
		if !handle.MatchString(name) || json.Unmarshal(raw, &row) != nil || row == nil {
			return nil, errors.New("Invalid private mapping handle or row.")
		}
	}
	return mapping, nil
}
func validateAdoptionMapping(path, name string, record Metadata) error {
	mapping, err := readAdoptionMapping(path)
	if err != nil {
		return err
	}
	return validateCapturedMapping(mapping, name, record)
}

func validateCapturedMapping(mapping Metadata, name string, record Metadata) error {
	if raw, ok := mapping[name]; ok {
		m := metadataObject(raw)
		for _, key := range []string{"sandbox", "sandboxId", "host"} {
			if value := verifyString(m, key); value != "" && value != verifyString(record, key) {
				return errors.New("Private mapping conflicts with the selected target.")
			}
		}
	}
	return nil
}

func (s Service) ApplyAdoption(ctx context.Context, p AdoptionPlan) (EnrollmentRecord, error) {
	fail := func(message string) (EnrollmentRecord, error) { return EnrollmentRecord{}, errors.New(message) }
	if p.seal == "" || p.seal != p.signature() {
		return fail("Invalid adoption plan. Generate a fresh preview.")
	}
	if p.Record.Sandbox != "" && p.Input.SandboxID == "" {
		return fail("Apply requires --sandbox-id ID from the adoption preview.")
	}
	root, err := s.openTeamRoot(ctx, p.Root)
	if err != nil {
		return EnrollmentRecord{}, err
	}
	defer root.Close()
	info, err := root.Stat()
	if err != nil || !os.SameFile(info, p.rootInfo) {
		return fail("Team checkout changed. Generate a fresh preview.")
	}
	err = s.WithTeamLock(ctx, root, func() error {
		settings, err := ReadSettings(root)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(settings, p.settings) {
			return errors.New("Team settings changed. Generate a fresh preview.")
		}
		current, err := ReadAgents(root)
		if err != nil {
			return err
		}
		identical := adoptionDigest(metadataObject(current[p.Name])) == adoptionDigest(p.proposed)
		expected := make(Metadata, len(p.original))
		for k, v := range p.original {
			expected[k] = v
		}
		if identical {
			expected[p.Name] = current[p.Name]
		}
		if adoptionDigest(current) != adoptionDigest(expected) {
			return errors.New("Team inventory changed. Generate a fresh preview.")
		}
		// Check ownership under the same team lock as the inventory write.
		// A second handle must not claim an existing target or effective identity.
		for name, entry := range current {
			if name == p.Name {
				continue
			}
			other := metadataObject(entry)
			for _, key := range []string{"sandbox", "sandboxId", "host", "githubApp", "slackBotUser"} {
				value := verifyString(p.proposed, key)
				if value != "" && value == verifyString(other, key) {
					return fmt.Errorf("Adoption %s already belongs to another enrolled engineer.", key)
				}
			}
		}
		if p.Record.Host != "" {
			currentHost, hostErr := os.Stat(p.Record.Host)
			if hostErr != nil || p.hostInfo == nil || !os.SameFile(currentHost, p.hostInfo) {
				return errors.New("Host checkout identity changed. Generate a fresh preview.")
			}
			fresh, err := s.PlanAdoption(ctx, p.Root, p.Name, p.Input)
			if err != nil {
				return err
			}
			if fresh.Record != p.Record {
				return errors.New("Host checkout changed. Generate a fresh preview.")
			}
		} else {
			if _, err := s.adoptionTarget(ctx, p.Record.Sandbox, p.Record.SandboxID); err != nil {
				return err
			}
			verify, err := parseVerifySettings(settings)
			if err != nil {
				return err
			}
			if err = s.verifyRecord(ctx, p.Name, p.proposed, verify); err != nil {
				return fmt.Errorf("Adoption verification failed: %w Provision or recover bindings separately, then retry adoption.", err)
			}
			if _, err = s.adoptionTarget(ctx, p.Record.Sandbox, p.Record.SandboxID); err != nil {
				return err
			}
		}
		if p.Input.Mapping != "" {
			if err := validateAdoptionMapping(p.Input.Mapping, p.Name, p.proposed); err != nil {
				return err
			}
		}
		if err := (verificationSnapshot{inventory: current, settings: settings}).unchanged(root); err != nil {
			return err
		}
		if identical {
			return nil
		}
		current[p.Name], _ = json.Marshal(p.proposed)
		return writeAdoptedInventory(root, current)
	})
	if err != nil {
		return EnrollmentRecord{}, err
	}
	return p.Record, nil
}

func writeAdoptedInventory(root *os.File, inventory Metadata) error {
	failure := errors.New("Could not atomically update inventory. Check team metadata permissions and retry.")
	fd, err := unix.Openat(int(root.Fd()), "team", readFlags|unix.O_DIRECTORY, 0)
	if err != nil {
		return failure
	}
	defer unix.Close(fd)
	mode := uint32(0o600)
	existing, err := unix.Openat(fd, "agents.json", readFlags, 0)
	if err == nil {
		var existingStat unix.Stat_t
		if unix.Fstat(existing, &existingStat) != nil || existingStat.Uid != uint32(os.Getuid()) {
			unix.Close(existing)
			return failure
		}
		f := os.NewFile(uintptr(existing), "agents.json")
		info, e := f.Stat()
		f.Close()
		if e != nil || !info.Mode().IsRegular() {
			return failure
		}
		mode = uint32(info.Mode().Perm())
	} else if !errors.Is(err, os.ErrNotExist) {
		return failure
	}
	data, err := json.MarshalIndent(inventory, "", "  ")
	if err != nil || len(data)+1 > maxMetadata {
		return failure
	}
	stage := ".adoption-" + rand.Text()
	out, err := unix.Openat(fd, stage, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, mode)
	if err != nil {
		return failure
	}
	defer unix.Unlinkat(fd, stage, 0)
	if unix.Fchmod(out, mode) != nil {
		unix.Close(out)
		return failure
	}
	file := os.NewFile(uintptr(out), stage)
	n, e := file.Write(append(data, '\n'))
	syncErr := file.Sync()
	closeErr := file.Close()
	if e != nil || syncErr != nil || closeErr != nil || n != len(data)+1 {
		return failure
	}
	if unix.Renameat(fd, stage, fd, "agents.json") != nil {
		return failure
	}
	return nil
}

func (s Service) InspectAgent(ctx context.Context, directory, name string) (AgentInspection, error) {
	if name == "" {
		return AgentInspection{}, errors.New("Supply an agent name.")
	}
	return s.agentStatus(ctx, directory, name, "", false)
}

func (s Service) inspectCapturedAgent(ctx context.Context, root *os.File, name string, snapshot verificationSnapshot, hosts hostObservation) (AgentInspection, error) {
	result := AgentInspection{Name: name, Status: "unavailable"}
	raw, ok := snapshot.inventory[name]
	if !ok || !handle.MatchString(name) {
		return result, errors.New("Agent is not enrolled. Run agent discover, then agent enroll.")
	}
	result.Record = adoptionRecord(metadataObject(raw))
	if result.Record.Host != "" {
		hosts.inspect(ctx, &result)
		return result, nil
	}
	if err := s.verifyCapturedRecord(ctx, root, name, snapshot); err != nil {
		result.Diagnostics = []string{err.Error()}
		return result, nil
	}
	result.Status = "matched"
	result.Verified = true
	return result, nil
}

func (s Service) AgentStatus(ctx context.Context, directory, name string) (AgentInspection, error) {
	return s.agentStatus(ctx, directory, name, "", false)
}
func (s Service) agentStatus(ctx context.Context, directory, name, mapping string, sample bool) (AgentInspection, error) {
	result := AgentInspection{Status: "ok", Agents: []AgentInspection{}}
	root, err := s.openTeamRoot(ctx, directory)
	if err != nil {
		return result, err
	}
	defer root.Close()
	snapshot, err := captureVerification(root)
	if err != nil {
		return result, err
	}
	hosts, err := resolveHosts(snapshot.inventory, mapping, sample)
	if err != nil {
		return result, err
	}
	if name != "" {
		r, err := s.inspectCapturedAgent(ctx, root, name, snapshot, hosts)
		if err == nil && r.Capabilities != nil {
			if err := snapshot.unchanged(root); err != nil {
				r.invalidate(err)
			}
		}
		return r, err
	}
	names := []string{}
	for name := range snapshot.inventory {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		r, err := s.inspectCapturedAgent(ctx, root, name, snapshot, hosts)
		if err != nil {
			return result, err
		}
		result.Agents = append(result.Agents, r)
	}
	if err := snapshot.unchanged(root); err != nil {
		result.Status = "unavailable"
		for i := range result.Agents {
			result.Agents[i].invalidate(err)
		}
	}
	return result, nil
}

func (s Service) Discover(ctx context.Context, directory, mapping string) (DiscoveryReport, error) {
	report := DiscoveryReport{Rows: []DiscoveryRow{}}
	root, err := s.openTeamRoot(ctx, directory)
	if err != nil {
		return report, err
	}
	defer root.Close()
	snapshot, err := captureVerification(root)
	if err != nil {
		return report, err
	}
	inventory := make(Metadata, len(snapshot.inventory))
	for name, raw := range snapshot.inventory {
		inventory[name] = raw
	}
	privateMapping := Metadata{}
	if mapping != "" {
		privateMapping, err = readAdoptionMapping(mapping)
		if err != nil {
			return report, err
		}
		for name := range privateMapping {
			if _, ok := inventory[name]; !ok {
				inventory[name] = json.RawMessage(`{}`)
			}
		}
	}
	profiles, err := os.ReadDir(filepath.Join(root.Name(), "team"))

	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return report, err
	}
	for _, entry := range profiles {
		if entry.IsDir() && handle.MatchString(entry.Name()) {
			if _, ok := inventory[entry.Name()]; !ok {
				inventory[entry.Name()] = json.RawMessage(`{}`)
			}
		}
	}
	rows, listErr := s.sandboxInventory(ctx, true)
	byName := map[string]Metadata{}
	if listErr != nil {
		report.Issues = append(report.Issues, listErr.Error())
	}
	for _, row := range rows {
		byName[verifyString(row, "name")] = row
	}
	names := []string{}
	for name := range inventory {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		record := metadataObject(inventory[name])
		row := DiscoveryRow{Name: name, Runtime: verifyString(record, "runtime"), Sandbox: verifyString(record, "sandbox"), SandboxID: verifyString(record, "sandboxId"), Status: "missing", Action: "Explicitly select a target with agent enroll."}
		if host := verifyString(record, "host"); host != "" {
			row.TargetKind = "host"
			row.Status = "unavailable"
			row.Action = "Authorize host observation with a private mapping."
		} else if row.Sandbox != "" {
			row.TargetKind = "sandbox"
			live, ok := byName[row.Sandbox]
			if ok && row.SandboxID != "" {
				if verifyString(live, "id") != row.SandboxID {
					row.Status = "changed-ID"
					row.Action = "Reconcile the pinned enrollment before using this target."
				} else if sandboxStopped(live) {
					row.Status = "unavailable"
					row.Action = "Recover the stopped sandbox separately."
				} else {
					row.Status = "matched"
					row.Action = "Run agent verify to check tools and bindings."
				}
			}
			delete(byName, row.Sandbox)
		}
		if mapping != "" {
			if row.TargetKind != "" {
				if err := validateCapturedMapping(privateMapping, name, record); err != nil {
					return report, err
				}
			} else if raw, ok := privateMapping[name]; ok {
				evidence := metadataObject(raw)
				row.Sandbox = verifyString(evidence, "sandbox")
				row.SandboxID = verifyString(evidence, "sandboxId")
				if row.Sandbox != "" {
					row.TargetKind = "sandbox"
				} else if verifyString(evidence, "host") != "" {
					row.TargetKind = "host"
				}
				row.Issues = append(row.Issues, "Private mapping has target evidence but no pinned enrollment; explicitly select a target before use.")
			}
		}

		if listErr != nil {
			row.Issues = append(row.Issues, listErr.Error())
			if strings.Contains(listErr.Error(), "Ambiguous") {
				row.Status = "ambiguous"
			}
		}
		if row.Status == "matched" {
			if e := s.verifyCapturedRecord(ctx, root, name, snapshot); e != nil {
				row.Issues = append(row.Issues, e.Error())
			}
		}

		report.Rows = append(report.Rows, row)

	}
	targets := []string{}
	for name := range byName {
		targets = append(targets, name)
	}
	sort.Strings(targets)
	for _, name := range targets {
		status := "unmatched"
		if sandboxStopped(byName[name]) {
			status = "unavailable"
		}
		report.Rows = append(report.Rows, DiscoveryRow{Sandbox: name, SandboxID: verifyString(byName[name], "id"), TargetKind: "sandbox", Status: status, Action: "Select explicitly with --sandbox and --sandbox-id; no handle is inferred."})
	}
	if e := snapshot.unchanged(root); e != nil {
		report.Issues = append(report.Issues, e.Error())
		for i := range report.Rows {
			if report.Rows[i].Status == "matched" {
				report.Rows[i].Status = "unavailable"
				report.Rows[i].Issues = append(report.Rows[i].Issues, e.Error())
			}
		}
	}
	if mapping != "" {
		current, e := readAdoptionMapping(mapping)
		if e != nil {
			return report, e
		}
		if !reflect.DeepEqual(current, privateMapping) {
			return report, errors.New("Private mapping changed during discovery. Retry the operation.")
		}
	}
	return report, nil
}
