package observatory

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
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
	c := Collection{ProbeDir: dir, Now: func() time.Time { return now }, Run: func(_ context.Context, _, _ string, args []string, _ io.Reader, _ int64) ([]byte, error) {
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
	for _, transition := range []struct{ name, inventory, status string }{
		{"stopped", `[{"name":"box","id":"one","status":"stopped"}]`, "Stopped"},
		{"replaced", `[{"name":"box","id":"two","status":"running"}]`, "Identity changed"},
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
			c := Collection{Mapping: mapping, ProbeDir: dir, Period: 10 * time.Millisecond, Run: func(ctx context.Context, _, bin string, args []string, _ io.Reader, _ int64) ([]byte, error) {
				if bin == "sbx" {
					if changed.Load() {
						return []byte(transition.inventory), nil
					}
					return []byte(`[{"name":"box","id":"one","status":"running"}]`), nil
				}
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
