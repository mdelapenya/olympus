package observatory

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestObservationValidationAndFreshness(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for _, tree := range []string{
		fmt.Sprintf(`{"id":"%s","head":"%s","fingerprint":"%s","files":0}`, hash, hash, hash),
		fmt.Sprintf(`{"id":"%s","head":"%s","fingerprint":"%s","files":0.5,"commit":false}`, hash, hash, hash),
	} {
		if _, _, err := decodeObservation([]byte(`{"trees":[`+tree+`],"total":1}`), false); err == nil {
			t.Fatalf("accepted %s", tree)
		}
	}
	now := time.Now()
	activity := []Activity{
		{Type: "turn", Status: "running", At: now.UnixMilli()},
		{Type: "turn", Status: "running", At: now.Add(-25 * time.Hour).UnixMilli()},
		{Type: "turn", Status: "running", At: now.Add(2 * time.Minute).UnixMilli()},
	}
	_, events, err := validateObservation(ProbeResult{Trees: []Tree{}, Activity: &activity}, true, now)
	if err != nil || len(events) != 1 || events[0].Kind != "Turn started" {
		t.Fatalf("%+v %v", events, err)
	}
}

func TestCollectorConcurrencyAndReplacement(t *testing.T) {
	mapping := filepath.Join(t.TempDir(), "agents.json")
	write := func(raw string) {
		t.Helper()
		if err := os.WriteFile(mapping+".next", []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(mapping+".next", mapping); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"a":{"host":"/a"},"b":{"host":"/b"},"c":{"host":"/c"},"d":{"host":"/d"},"e":{"host":"/e"},"f":{"host":"/f"},"g":{"host":"/g"}}`)
	started := make(chan Agent, 20)
	release := make(chan struct{})
	published := make(chan Snapshot, 20)
	var concurrently atomic.Int32
	var oldActive atomic.Bool
	hash := strings.Repeat("a", 64)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c := Collection{Mapping: mapping, Period: 10 * time.Millisecond, Sample: func(ctx context.Context, a Agent, _ []Box) (string, ProbeResult, error) {
		if concurrently.Add(1) > 6 {
			t.Error("exceeded six active probes")
		}
		defer concurrently.Add(-1)
		if a.Host == "/a" {
			oldActive.Store(true)
			defer oldActive.Store(false)
		}
		if a.Host == "/replacement" && oldActive.Load() {
			t.Error("overlapping alias generations")
		}
		select {
		case started <- a:
		case <-ctx.Done():
		}
		if a.Host != "/replacement" {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		return "Connected", ProbeResult{Trees: []Tree{{ID: hash, Head: hash, Fingerprint: hash}}, Total: 1}, nil
	}}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		c.Collect(ctx, func(s Snapshot) {
			select {
			case published <- s:
			case <-ctx.Done():
			}
		})
	}()
	for range 6 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("missing initial samples")
		}
	}
	write(`{"a":{"host":"/replacement"}}`)
	for {
		select {
		case s := <-published:
			if len(s.Agents) == 1 {
				if s.Agents[0].Status != "Connecting" {
					t.Fatalf("stale observation: %+v", s)
				}
				close(release)
				goto replaced
			}
		case <-ctx.Done():
			t.Fatal("replacement not published")
		}
	}
replaced:
	for {
		select {
		case s := <-published:
			if len(s.Agents) == 1 && s.Agents[0].Status == "Connected" {
				if len(s.Events) != 0 || s.Agents[0].Total == nil {
					t.Fatalf("unexpected replacement snapshot: %+v", s)
				}
				cancel()
				<-stopped
				return
			}
		case <-ctx.Done():
			t.Fatal("replacement never connected")
		}
	}
}

func TestTimelineNullRejectsRemoteObservation(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "olympus-linux-amd64"), []byte("probe"), 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	c := Collection{ProbeDir: dir, Now: func() time.Time { return now }, ListBoxes: func(context.Context) ([]Box, error) {
		return []Box{{Name: "box", ID: "one", Status: "running"}}, nil
	}, Run: func(_ context.Context, _, bin string, args []string, _ io.Reader, _ int64) ([]byte, error) {
		if args[len(args)-1] == "-sm" {
			return []byte("Linux x86_64"), nil
		}
		return []byte(fmt.Sprintf(`{"trees":[],"total":0,"activity":[{"type":"turn","status":"started","at":%d},null]}`, now.UnixMilli())), nil
	}}
	status, _, err := c.Inspect(context.Background(), Agent{Sandbox: "box", SandboxID: "one", T3: true}, []Box{{Name: "box", ID: "one", Status: "running"}})
	if status != "Probe failed" || err == nil {
		t.Fatalf("got %q, %v", status, err)
	}
}

func TestCollectorDiscardsLateSandboxSuccess(t *testing.T) {
	for _, transition := range []struct {
		name      string
		inventory Box
		status    string
	}{
		{"stopped", Box{Name: "box", ID: "one", Status: "stopped"}, "Stopped"},
		{"replaced", Box{Name: "box", ID: "two", Status: "running"}, "Identity changed"},
	} {
		t.Run(transition.name, func(t *testing.T) {
			dir := t.TempDir()
			mapping := filepath.Join(dir, "mapping.json")
			if err := os.WriteFile(mapping, []byte(`{"a":{"sandbox":"box","sandboxId":"one"}}`), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "olympus-linux-amd64"), []byte("probe"), 0700); err != nil {
				t.Fatal(err)
			}
			var changed atomic.Bool
			started := make(chan struct{}, 1)
			released := make(chan struct{})
			hash := strings.Repeat("a", 64)
			result := []byte(fmt.Sprintf(`{"trees":[{"id":"%s","head":"%s","fingerprint":"%s","files":0,"commit":false}],"total":1}`, hash, hash, hash))
			c := Collection{Mapping: mapping, ProbeDir: dir, Period: 10 * time.Millisecond, ListBoxes: func(context.Context) ([]Box, error) {
				if changed.Load() {
					return []Box{transition.inventory}, nil
				}
				return []Box{{Name: "box", ID: "one", Status: "running"}}, nil
			}, Run: func(ctx context.Context, _, bin string, args []string, _ io.Reader, _ int64) ([]byte, error) {
				if args[len(args)-1] == "-sm" {
					return []byte("Linux x86_64"), nil
				}
				select {
				case started <- struct{}{}:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				select {
				case <-released:
					return result, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}}
			snapshots := make(chan Snapshot)
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				c.Collect(ctx, func(snapshot Snapshot) {
					select {
					case snapshots <- snapshot:
					case <-ctx.Done():
					}
				})
			}()
			defer func() { cancel(); <-stopped }()
			// The unbuffered publication also lets the initial tick finish.
			select {
			case <-snapshots:
			case <-ctx.Done():
				t.Fatal("no initial snapshot")
			}
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("no probe started")
			}
			changed.Store(true)
			for {
				select {
				case snapshot := <-snapshots:
					if snapshot.Agents[0].Status == transition.status {
						goto invalidated
					}
				case <-ctx.Done():
					t.Fatal("sandbox transition not observed")
				}
			}
		invalidated:
			close(released)
			for range 4 {
				select {
				case snapshot := <-snapshots:
					view := snapshot.Agents[0]
					if view.Status != transition.status || view.At != nil || len(snapshot.Events) != 0 {
						t.Fatalf("stale success was published: %+v", snapshot)
					}
				case <-ctx.Done():
					t.Fatal("missing snapshots after invalidation")
				}
			}
		})
	}
}

func TestCollectorSeventhProbeInSameCycle(t *testing.T) {
	mapping := filepath.Join(t.TempDir(), "mapping.json")
	if err := os.WriteFile(mapping, []byte(`{"a":{"host":"/a"},"b":{"host":"/b"},"c":{"host":"/c"},"d":{"host":"/d"},"e":{"host":"/e"},"f":{"host":"/f"},"g":{"host":"/g"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	started := make(chan string, 7)
	release := make(chan struct{})
	var active atomic.Int32
	c := Collection{Mapping: mapping, Period: time.Hour, Sample: func(ctx context.Context, a Agent, _ []Box) (string, ProbeResult, error) {
		if active.Add(1) > 6 {
			t.Error("exceeded six active probes")
		}
		defer active.Add(-1)
		started <- a.Name
		select {
		case <-ctx.Done():
		case <-release:
		}
		return "Unavailable", ProbeResult{}, nil
	}}
	done := make(chan struct{})
	go func() { defer close(done); c.Collect(ctx, func(Snapshot) {}) }()
	defer func() { cancel(); <-done }()
	seen := map[string]bool{}
	for i := range 7 {
		select {
		case name := <-started:
			if seen[name] {
				t.Fatalf("repeated probe for %s", name)
			}
			seen[name] = true
		case <-ctx.Done():
			t.Fatalf("only started %d probes in the first cycle", i)
		}
		if i == 5 {
			release <- struct{}{}
		}
	}
}

func TestCollectorProbeRecoveryDoesNotReplayCommits(t *testing.T) {
	mapping := filepath.Join(t.TempDir(), "mapping.json")
	if err := os.WriteFile(mapping, []byte(`{"Alpha":{"host":"/alpha"},"Beta":{"host":"/beta"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var alpha, beta atomic.Int32
	first := strings.Repeat("a", 64)
	second := strings.Repeat("b", 64)
	c := Collection{Mapping: mapping, Period: 15 * time.Millisecond, Sample: func(_ context.Context, a Agent, _ []Box) (string, ProbeResult, error) {
		count := &beta
		if a.Name == "Alpha" {
			count = &alpha
		}
		n := count.Add(1)
		if a.Name == "Alpha" && n == 2 {
			return "", ProbeResult{}, errors.New("private failure")
		}
		head := first
		if n > 1 {
			head = second
		}
		return "Connected", ProbeResult{Trees: []Tree{{ID: first, Head: head, Fingerprint: head, Commit: true}}, Total: 1}, nil
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	failed, recovered := false, false
	c.Collect(ctx, func(s Snapshot) {
		if s.Agents[0].Status == "Probe failed" && s.Agents[1].Status == "Connected" {
			failed = true
		}
		if !failed || s.Agents[0].Status != "Connected" || len(s.Events) == 0 {
			return
		}
		recovered = true
		if len(s.Events) != 1 || s.Events[0].Name != "Beta" || s.Events[0].Kind != "Local commit" {
			t.Errorf("unexpected events after recovery: %+v", s.Events)
		}
		cancel()
	})
	if !recovered {
		t.Fatal("collector did not publish failure and recovery")
	}
}

func TestRuntimeActivityOptInAndFiltering(t *testing.T) {
	now := time.Now()
	at := now.Add(-time.Second).UnixMilli()
	activity := []Activity{
		{Type: "session", Status: "ready", At: at},
		{Type: "subagent", Status: "started", Child: "abc123", At: at},
		{Type: "subagent", Status: "completed", Child: "private identifier", At: at},
		{Type: "command_execution", Status: "completed", At: at},
		{Type: "dynamic_tool", Status: "failed", At: at},
		{Type: "turn", Status: "running", At: at},
		{Type: "turn", Status: "unknown", At: at},
		{Type: "private", Status: "completed", At: at},
		{Type: "session", Status: "ready", At: at - runtimeWindow.Milliseconds()},
	}
	probe := ProbeResult{Trees: []Tree{}, Activity: &activity}
	_, events, err := validateObservation(probe, true, now)
	var kinds []string
	for _, event := range events {
		kinds = append(kinds, event.Kind)
	}
	want := []string{"Session ready", "Subagent abc123 started", "Subagent completed", "Command completed", "Tool call failed", "Turn started"}
	if err != nil || !slices.Equal(kinds, want) {
		t.Fatalf("unexpected runtime events %v, %v", kinds, err)
	}
	if _, _, err := validateObservation(probe, false, now); err == nil {
		t.Fatal("accepted runtime-only observation without opt-in")
	}
}

func TestCheckoutAndReconnectEstablishBaselines(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	state := collectionState{}
	now := time.Now()
	for _, tree := range []Tree{
		{ID: a, Head: a, Fingerprint: a, Commit: true},
		{ID: a, Head: b, Fingerprint: b},
		{ID: a, Head: b, Fingerprint: b},
	} {
		result := ProbeResult{Trees: []Tree{tree}, Total: 1}
		if changes := state.complete(collectionCompletion{status: "Connected", result: result, started: now}, now, time.Second); len(changes) != 0 {
			t.Fatalf("unexpected changes %v", changes)
		}
	}
}
