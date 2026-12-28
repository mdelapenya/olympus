package observatory

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const teamFixture = `{"alpha":{"sandbox":"alpha","sandboxId":"id-a","runtime":"codex"},"beta":{"sandbox":"beta","sandboxId":"id-b","runtime":"claude"},"gamma":{"sandbox":"worker-c","sandboxId":"id-c","runtime":"codex","island":5},"delta":{"sandbox":"worker-d","sandboxId":"id-d","runtime":"claude"},"selene":{"host":"/private/checkout","runtime":"codex"}}`

func joinedFixture(t *testing.T) (Collection, string) {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "team"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "team", "agents.json"), []byte(teamFixture), 0600); err != nil {
		t.Fatal(err)
	}
	mapping := filepath.Join(t.TempDir(), "private.json")
	return Collection{Root: root, Mapping: mapping}, mapping
}

func putMapping(t *testing.T, path, raw string) {
	t.Helper()
	if err := os.WriteFile(path+".next", []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".next", path); err != nil {
		t.Fatal(err)
	}
}

func TestTeamMappingJoinAndHostAuthorization(t *testing.T) {
	for _, runtime := range []string{"codex", "claude"} {
		t.Run(runtime, func(t *testing.T) {
			c, mapping := joinedFixture(t)
			inventory := filepath.Join(c.Root, "team", "agents.json")
			putMapping(t, inventory, strings.ReplaceAll(teamFixture, `"runtime":"codex"`, `"runtime":"`+runtime+`"`))
			putMapping(t, mapping, `{"gamma":{"limit":3,"t3":true},"selene":{"t3":true}}`)
			roster, err := c.roster()
			if err != nil || len(roster) != 5 {
				t.Fatalf("roster %v: %v", roster, err)
			}
			if roster[2].Sandbox != "worker-c" || roster[2].SandboxID != "id-c" || roster[2].Art != 5 || roster[2].Limit != 3 || !roster[2].T3 {
				t.Fatalf("joined target: %+v", roster[2])
			}
			if !roster[4].Unavailable {
				t.Fatal("tracked host or t3 enabled local access")
			}
			if _, err := c.readerAgent("selene"); err == nil {
				t.Fatal("unauthorized private reader")
			}
			putMapping(t, mapping, `{"selene":{"host":"/private/checkout","t3":true}}`)
			roster, err = c.roster()
			if err != nil || roster[4].Unavailable || !roster[4].T3 || roster[2].T3 || roster[2].Limit != 0 {
				t.Fatalf("next read did not refresh preferences: %v %v", roster, err)
			}
			c.Mapping = ""
			roster, err = c.roster()
			if err != nil || !roster[4].Unavailable {
				t.Fatal("missing mapping granted host execution")
			}
		})
	}
}

func TestTeamMappingConflictsAndUnknownHandles(t *testing.T) {
	for _, raw := range []string{
		`{"gamma":{"sandbox":"gamma"}}`, `{"gamma":{"sandboxId":"replacement"}}`,
		`{"gamma":{"host":"/private/checkout"}}`, `{"selene":{"host":"/other"}}`,
		`{"selene":{"sandbox":"box","sandboxId":"id"}}`, `{"unknown":{"limit":1}}`,
		`{"gamma":{"limit":-1}}`, `{"gamma":{"limit":1.5}}`,
		`{"gamma":{"island":-1}}`, `{"gamma":{"island":6}}`,
		`{"gamma":{"island":1.5}}`, `{"gamma":{"island":"2"}}`,
		`{"gamma":{"island":true}}`, `{"gamma":{"island":{}}}`,
		`{"gamma":{},"gamma":{}}`,
	} {
		t.Run(raw, func(t *testing.T) {
			c, path := joinedFixture(t)
			putMapping(t, path, raw)
			if _, err := c.roster(); err == nil {
				t.Fatal("accepted conflicting mapping")
			}
		})
	}
}

func TestTeamMappingIslandOverrideAndRefresh(t *testing.T) {
	c, path := joinedFixture(t)
	for _, tc := range []struct {
		mapping string
		art     int
	}{
		{`{"gamma":{"island":2}}`, 2},
		{`{"gamma":{"island":0}}`, 0},
		{`{"gamma":{"island":5}}`, 5},
		{`{}`, 5},
	} {
		putMapping(t, path, tc.mapping)
		roster, err := c.roster()
		if err != nil {
			t.Fatal(err)
		}
		if roster[2].Art != tc.art {
			t.Fatalf("mapping %s: got island %d, want %d", tc.mapping, roster[2].Art, tc.art)
		}
	}
}

func TestUnmappedHostUnavailableOtherIslandsLive(t *testing.T) {
	c, path := joinedFixture(t)
	putMapping(t, path, `{}`)
	c.Period = time.Hour
	c.Run = func(_ context.Context, _, bin string, _ []string, _ io.Reader, _ int64) ([]byte, error) {
		if bin != "sbx" {
			t.Errorf("unexpected command %s", bin)
		}
		return []byte(`[{"name":"alpha","id":"id-a","status":"running"},{"name":"beta","id":"id-b","status":"stopped"},{"name":"worker-c","id":"replacement","status":"running"},{"name":"worker-d","id":"id-d","status":"running"}]`), nil
	}
	calls := make(chan string, 5)
	c.Sample = func(_ context.Context, a Agent, _ []Box) (string, ProbeResult, error) {
		calls <- a.Name
		return "Stopped", ProbeResult{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	c.Collect(ctx, func(s Snapshot) {
		if len(s.Agents) != 5 {
			t.Fatalf("missing island: %+v", s)
		}
		if s.Agents[1].Status != "Stopped" || s.Agents[2].Status != "Identity changed" || s.Agents[4].Status != "Unavailable" || s.Agents[4].Source != "Host" {
			t.Errorf("snapshot: %+v", s)
		}
		raw, _ := json.Marshal(s)
		if strings.Contains(string(raw), "/private/") || strings.Contains(string(raw), "worker-c") {
			t.Errorf("snapshot leaked target: %s", raw)
		}
		if s.Agents[0].Status == "Stopped" && s.Agents[3].Status == "Stopped" {
			cancel()
		}
	})
	close(calls)
	seen := map[string]bool{}
	for name := range calls {
		seen[name] = true
	}
	if len(seen) != 2 || !seen["alpha"] || !seen["delta"] {
		t.Fatalf("probed wrong targets: %v", seen)
	}
}

func TestTeamRosterRejectsRedirectedAndSpecialFiles(t *testing.T) {
	for _, kind := range []string{"team-symlink", "inventory-symlink", "fifo"} {
		t.Run(kind, func(t *testing.T) {
			c, _ := joinedFixture(t)
			c.Mapping = ""
			path := filepath.Join(c.Root, "team", "agents.json")
			switch kind {
			case "team-symlink":
				if err := os.Rename(filepath.Join(c.Root, "team"), filepath.Join(c.Root, "other")); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(filepath.Join(c.Root, "other"), filepath.Join(c.Root, "team")); err != nil {
					t.Fatal(err)
				}
			case "inventory-symlink":
				if err := os.Rename(path, path+".other"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".other", path); err != nil {
					t.Fatal(err)
				}
			case "fifo":
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := unix.Mkfifo(path, 0600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := c.roster(); err == nil {
				t.Fatal("accepted redirected or special inventory")
			}
		})
	}
}

func TestTeamCollectorRefreshRejectsOldCompletion(t *testing.T) {
	for _, change := range []string{"inventory", "mapping"} {
		t.Run(change, func(t *testing.T) {
			c, path := joinedFixture(t)
			inventory := filepath.Join(c.Root, "team", "agents.json")
			putMapping(t, inventory, `{"gamma":{"sandbox":"worker-c","sandboxId":"id-c","island":4}}`)
			putMapping(t, path, `{"gamma":{"limit":1}}`)
			c.Period = 5 * time.Millisecond
			c.Run = func(_ context.Context, _, _ string, _ []string, _ io.Reader, _ int64) ([]byte, error) {
				return []byte(`[{"name":"worker-c","id":"id-c","status":"running"},{"name":"worker-new","id":"new-id","status":"running"}]`), nil
			}
			started := make(chan Agent, 10)
			release := make(chan struct{})
			hash := strings.Repeat("a", 64)
			c.Sample = func(ctx context.Context, a Agent, _ []Box) (string, ProbeResult, error) {
				started <- a
				old := a.Limit == 1 && a.Sandbox == "worker-c"
				if old {
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				files := 22
				if old {
					files = 11
				}
				return "Connected", ProbeResult{Trees: []Tree{{ID: hash, Head: hash, Fingerprint: hash, Files: files}}, Total: 1}, nil
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			snapshots := make(chan Snapshot)
			done := make(chan struct{})
			go func() {
				defer close(done)
				c.Collect(ctx, func(s Snapshot) {
					select {
					case snapshots <- s:
					case <-ctx.Done():
					}
				})
			}()
			defer func() { cancel(); <-done }()
			select {
			case <-snapshots:
			case <-ctx.Done():
				t.Fatal("initial snapshot")
			}
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("initial sample")
			}
			if change == "inventory" {
				putMapping(t, inventory, `{"gamma":{"sandbox":"worker-new","sandboxId":"new-id","island":5}}`)
			} else {
				putMapping(t, path, `{"gamma":{"limit":2,"t3":true,"island":2}}`)
			}
			// An old Connecting snapshot can already be waiting on the channel.
			// Observe the changed roster before releasing the old sample.
			wantArt := 5
			if change == "mapping" {
				wantArt = 2
			}
		refresh:
			for {
				select {
				case s := <-snapshots:
					if len(s.Agents) != 1 || s.Agents[0].Status != "Connecting" {
						t.Fatalf("new generation: %+v", s)
					}
					if s.Agents[0].Art == wantArt {
						break refresh
					}
				case <-ctx.Done():
					t.Fatal("refresh")
				}
			}
			close(release)
			for {
				select {
				case s := <-snapshots:
					v := s.Agents[0]
					if v.Files != nil && *v.Files == 11 {
						t.Fatal("old completion published")
					}
					if v.Status == "Connected" {

						if v.Art != wantArt || v.Files == nil || *v.Files != 22 || len(s.Events) != 0 {
							t.Fatalf("new completion: %+v", s)
						}
						if change == "mapping" && v.Runtime != "T3 unavailable" {
							t.Fatalf("opt in lost: %+v", v)
						}
						return
					}
				case <-ctx.Done():
					t.Fatal("new sample missing")
				}
			}
		})
	}
}

func TestTeamT3RequiresPrivateOptInAndRefreshes(t *testing.T) {
	c, path := joinedFixture(t)
	inventory := filepath.Join(c.Root, "team", "agents.json")
	putMapping(t, inventory, `{"gamma":{"sandbox":"worker-c","sandboxId":"id-c","t3":true}}`)
	for _, tc := range []struct {
		name, mapping string
		wantT3        bool
	}{
		{"absent", `{"gamma":{"limit":3}}`, false},
		{"false", `{"gamma":{"t3":false}}`, false},
		{"true", `{"gamma":{"t3":true}}`, true},
		{"opt-in removed", `{"gamma":{"limit":3}}`, false},
		{"reenabled", `{"gamma":{"t3":true}}`, true},
		{"entry removed", `{}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			putMapping(t, path, tc.mapping)
			roster, err := c.roster()
			if err != nil || len(roster) != 1 {
				t.Fatalf("roster: %v, %v", roster, err)
			}
			if roster[0].T3 != tc.wantT3 {
				t.Errorf("T3 = %v, want %v", roster[0].T3, tc.wantT3)
			}
			_, err = c.readerAgent("gamma")
			if (err == nil) != tc.wantT3 {
				t.Errorf("reader eligibility: %v, want authorized=%v", err, tc.wantT3)
			}
		})
	}
	putMapping(t, path, `{"gamma":{"t3":true}}`)
	c.Mapping = ""
	roster, err := c.roster()
	if err != nil || len(roster) != 1 || roster[0].T3 {
		t.Fatalf("mapping removed: %v, %v", roster, err)
	}
	if _, err := c.readerAgent("gamma"); err == nil {
		t.Fatal("mapping removed but reader still authorized")
	}
}

func TestStandaloneT3PrivateOptInPreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private.json")
	c := Collection{Mapping: path}
	for _, tc := range []struct {
		preference string
		wantT3     bool
	}{
		{"", false},
		{`,"t3":false`, false},
		{`,"t3":true`, true},
	} {
		putMapping(t, path, `{"gamma":{"sandbox":"worker-c","sandboxId":"id-c"`+tc.preference+`}}`)
		roster, err := c.roster()
		if err != nil || len(roster) != 1 || roster[0].T3 != tc.wantT3 {
			t.Fatalf("standalone %q: %v, %v", tc.preference, roster, err)
		}
		if _, err := c.readerAgent("gamma"); (err == nil) != tc.wantT3 {
			t.Fatalf("standalone reader %q: %v", tc.preference, err)
		}
	}
}
