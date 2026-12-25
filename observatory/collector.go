package observatory

import (
	"context"
	"encoding/json"
	"regexp"
	"sort"
	"strconv"
	"time"
)

type View struct {
	Name     string `json:"name"`
	Art      int    `json:"art"`
	Source   string `json:"source"`
	Status   string `json:"status"`
	Runtime  string `json:"runtime,omitempty"`
	At       *int64 `json:"at,omitempty"`
	Duration *int64 `json:"duration,omitempty"`
	Checked  *int   `json:"checked,omitempty"`
	Total    *int   `json:"total,omitempty"`
	Files    *int   `json:"files,omitempty"`
}

type Event struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	At    int64  `json:"at"`
	ID    any    `json:"id"`
	Group string `json:"group,omitempty"`
	Ref   int64  `json:"ref,omitempty"`
}

type Snapshot struct {
	viewerEpoch uint64
	Agents      []View  `json:"agents"`
	Events      []Event `json:"events"`
	Problem     string  `json:"problem"`
	Period      int64   `json:"period"`
}

type Collection struct {
	cache                   *probeCache
	audience                *Server
	Root, Mapping, ProbeDir string
	Period                  time.Duration
	Run                     Command
	ListBoxes               func(context.Context) ([]Box, error)
	Probe                   Probe
	Now                     func() time.Time
	Sample                  func(context.Context, Agent, []Box) (string, ProbeResult, error)
}

var treeHash = regexp.MustCompile(`^[a-f0-9]{64}$`)
var runtimeChild = regexp.MustCompile(`^[a-f0-9]{6}$`)
var runtimeTool = regexp.MustCompile(`^[a-zA-Z0-9._:/-]{1,160}$`)
var runtimeKinds = map[string]string{
	"session": "Session", "turn": "Turn", "subagent": "Subagent", "command_execution": "Command",
	"dynamic_tool": "Tool call", "mcp_tool_call": "MCP call", "todo_list": "Plan", "web_search": "Search", "file_change": "File change",
}

const runtimeWindow = 24 * time.Hour

func decodeObservation(raw []byte, t3 bool) (string, ProbeResult, error) {
	var envelope struct {
		Status string
		Trees  []struct {
			ID, Head, Fingerprint string
			Files                 json.RawMessage
			Commit                *bool
		}
		Total    json.RawMessage
		Skipped  json.RawMessage
		Activity json.RawMessage
	}
	var result ProbeResult
	if json.Unmarshal(raw, &envelope) != nil {
		return "", result, observationError
	}
	if envelope.Status != "" && envelope.Trees == nil {
		switch envelope.Status {
		case "Stopped", "Identity changed":
			return envelope.Status, result, nil
		default:
			return "Unavailable", result, nil
		}
	}
	total, ok := safeNumber(envelope.Total)
	if envelope.Trees == nil || !ok || total < 0 || int64(int(total)) != total {
		return "", result, observationError
	}
	result.Total = int(total)
	if skipped, valid := safeNumber(envelope.Skipped); valid && skipped >= 0 && int64(int(skipped)) == skipped {
		result.Skipped = int(skipped)
	}
	result.Trees = make([]Tree, 0, len(envelope.Trees))
	for _, row := range envelope.Trees {
		files, ok := safeNumber(row.Files)
		if !ok || files < 0 || int64(int(files)) != files || row.Commit == nil {
			return "", result, observationError
		}
		result.Trees = append(result.Trees, Tree{ID: row.ID, Head: row.Head, Fingerprint: row.Fingerprint, Files: int(files), Commit: *row.Commit})
	}
	var rows []json.RawMessage
	if t3 && json.Unmarshal(envelope.Activity, &rows) == nil && rows != nil {
		rows = rows[:min(len(rows), 108)]
		activity := make([]Activity, 0, len(rows))
		for _, row := range rows {
			if string(row) == "null" {
				return "", ProbeResult{}, observationError
			}
			var fields struct {
				Type, Status         string
				At, Ref, Child, Tool json.RawMessage
			}
			if json.Unmarshal(row, &fields) != nil {
				continue
			}
			at, ok := safeNumber(fields.At)
			if !ok {
				continue
			}
			ref, _ := safeNumber(fields.Ref)
			item := Activity{Type: fields.Type, Status: fields.Status, At: at, Ref: ref}
			_ = json.Unmarshal(fields.Child, &item.Child)
			_ = json.Unmarshal(fields.Tool, &item.Tool)
			activity = append(activity, item)
		}
		result.Activity = &activity
	}
	return "", result, nil
}

func validateObservation(result ProbeResult, t3 bool, now time.Time) (ProbeResult, []Event, error) {
	runtime := []Event(nil)
	if t3 && result.Activity != nil && *result.Activity != nil {
		runtime = []Event{}
		rows := (*result.Activity)[:min(108, len(*result.Activity))]
		activity := make([]Activity, 0, len(rows))
		for _, row := range rows {
			label := runtimeKinds[row.Type]
			if label == "" || row.At < now.Add(-runtimeWindow).UnixMilli() || row.At > now.Add(time.Minute).UnixMilli() ||
				row.At < -largestSafeInteger || row.At > largestSafeInteger {
				continue
			}
			status := row.Status
			switch status {
			case "running":
				status = "started"
			case "completed", "failed", "waiting", "cancelled", "started", "ready", "stopped", "interrupted", "queued", "starting":
			default:
				continue
			}
			group := row.Type
			switch group {
			case "session", "turn":
			case "subagent":
				if runtimeChild.MatchString(row.Child) {
					label += " " + row.Child
				}
			default:
				group = "tool"
				if runtimeTool.MatchString(row.Tool) {
					label = row.Tool
				}
			}
			if row.Ref < 0 || row.Ref > largestSafeInteger {
				row.Ref = 0
			}
			kind := label + " " + status
			runtime = append(runtime, Event{Kind: kind, At: row.At, ID: kind + "-" + strconv.FormatInt(row.At, 10), Group: group, Ref: row.Ref})
			activity = append(activity, row)
		}
		result.Activity = &activity
	} else if !t3 {
		result.Activity = nil
	}
	if result.Trees == nil || len(result.Trees) == 0 && len(runtime) == 0 ||
		result.Total < len(result.Trees) || int64(result.Total) > largestSafeInteger {
		return ProbeResult{}, nil, observationError
	}
	for _, tree := range result.Trees {
		if !treeHash.MatchString(tree.ID) || !treeHash.MatchString(tree.Head) || !treeHash.MatchString(tree.Fingerprint) ||
			tree.Files < 0 || int64(tree.Files) > largestSafeInteger {
			return ProbeResult{}, nil, observationError
		}
	}
	return result, runtime, nil
}

func (c Collection) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c Collection) roster() ([]Agent, error) {
	if c.Root != "" {
		return c.teamRoster()
	}
	raw, err := readRoster(c.Mapping)
	if err != nil {
		return nil, err
	}
	return Inventory(raw, true)
}

type collectionState struct {
	agent         Agent
	view          View
	trees         []Tree
	runtime       []Event
	started, next time.Time
	failures      int
	generation    uint64
}

type collectionCompletion struct {
	state      *collectionState
	started    time.Time
	status     string
	result     ProbeResult
	err        error
	generation uint64
}

func (c Collection) Collect(ctx context.Context, publish func(Snapshot)) {
	period := c.Period
	if period <= 0 {
		period = 5 * time.Second
	}
	activePeriod := period
	var changes <-chan struct{}
	var viewerEpoch uint64
	if c.audience != nil {
		changes = c.audience.viewerChange
		var watching bool
		watching, viewerEpoch = c.audience.audienceState()
		if !watching {
			period = max(activePeriod, time.Minute)
		}
	}
	sample := c.Sample
	if sample == nil {
		sample = c.Inspect
	}
	states := map[string]*collectionState{}
	busy := map[string]bool{}
	ordered := []*collectionState{}
	var queue []*collectionState
	var boxes []Box
	var gitEvents []Event
	var sequence int
	problem := ""
	done := make(chan collectionCompletion, 6)
	send := func() {
		snapshot := Snapshot{viewerEpoch: viewerEpoch, Agents: make([]View, 0, len(ordered)), Events: append([]Event{}, gitEvents...), Problem: problem, Period: period.Milliseconds()}
		cutoff := c.now().Add(-runtimeWindow).UnixMilli()
		for _, state := range ordered {
			view := state.view
			view.At = copyMeasurement(view.At)
			view.Duration = copyMeasurement(view.Duration)
			view.Checked = copyMeasurement(view.Checked)
			view.Total = copyMeasurement(view.Total)
			view.Files = copyMeasurement(view.Files)
			snapshot.Agents = append(snapshot.Agents, view)
			for _, event := range state.runtime {
				if event.At >= cutoff {
					snapshot.Events = append(snapshot.Events, event)
				}
			}
		}
		sort.SliceStable(snapshot.Events, func(i, j int) bool { return snapshot.Events[i].At > snapshot.Events[j].At })
		if ctx.Err() == nil {
			publish(snapshot)
		}
	}
	drain := func() {
		for i := 0; ctx.Err() == nil && len(busy) < 6 && i < len(queue); {
			state := queue[i]
			if busy[state.agent.Name] {
				i++
				continue
			}
			queue = append(queue[:i], queue[i+1:]...)
			busy[state.agent.Name] = true
			state.started = c.now()
			go func(state *collectionState, started time.Time, boxes []Box, epoch uint64) {
				status, result, err := sample(ctx, state.agent, boxes)
				done <- collectionCompletion{state: state, started: started, status: status, result: result, err: err, generation: epoch}
			}(state, state.started, append([]Box(nil), boxes...), state.generation)
		}
	}
	tick := func() {
		queue = nil
		roster, err := c.roster()
		if err != nil {
			// Do not replay an old roster or its events when refresh fails.
			gitEvents = nil
			ordered = nil
			problem = "Cannot read team inventory"
			if diagnostic, ok := err.(joinError); ok {
				problem = diagnostic.Error()
			}
			for _, state := range states {
				state.generation++
				state.trees = nil
				state.runtime = nil
				state.view = View{Name: state.agent.Name, Art: state.agent.Art, Source: state.view.Source, Status: "Unavailable"}
			}
			return
		}
		problem = ""
		updated := make(map[string]*collectionState, len(roster))
		ordered = ordered[:0]
		needsBoxes := false
		for _, agent := range roster {
			state := states[agent.Name]
			if state == nil || state.agent != agent {
				source := "Host"
				if agent.Host == "" {
					source = "Sandbox"
				}
				state = &collectionState{agent: agent, view: View{Name: agent.Name, Art: agent.Art, Source: source, Status: "Connecting"}}
			}
			updated[agent.Name] = state
			ordered = append(ordered, state)
			needsBoxes = needsBoxes || agent.Host == ""
		}
		kept := gitEvents[:0]
		for _, event := range gitEvents {
			if updated[event.Name] != nil && updated[event.Name] == states[event.Name] {
				kept = append(kept, event)
			}
		}
		gitEvents = kept
		states = updated
		boxes = nil
		if needsBoxes {
			boxes, err = c.boxes(ctx)
			if err != nil {
				problem = "Sandbox inventory unavailable"
			}
		}
		now := c.now()
		for _, state := range ordered {
			if state.agent.Unavailable {
				state.generation++
				state.complete(collectionCompletion{status: "Unavailable"}, now, period)
				continue
			}
			if state.agent.Host == "" {
				status := boundStatus(state.agent, boxes)
				if status != "Connected" {
					state.generation++
					state.complete(collectionCompletion{status: status}, now, period)
					continue
				}
			}
			if !state.next.After(now) {
				queue = append(queue, state)
			}
		}
		sort.SliceStable(queue, func(i, j int) bool { return queue[i].started.Before(queue[j].started) })
	}
	tick()
	drain()
	send()
	timer := time.NewTimer(period)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-changes:
			watching, epoch := c.audience.audienceState()
			// Disconnect and reconnect notifications may coalesce. Each new
			// audience needs a roster read even if the polling interval is unchanged.
			if watching && epoch != viewerEpoch {
				viewerEpoch = epoch
				period = activePeriod
				tick()
				drain()
			} else if !watching {
				viewerEpoch = epoch
				period = max(activePeriod, time.Minute)
			} else {
				continue
			}
			send()
			timer.Reset(period)
		case <-timer.C:
			tick()
			drain()
			send()
			timer.Reset(period)
		case finished := <-done:
			state := finished.state
			delete(busy, state.agent.Name)
			if states[state.agent.Name] == state && state.generation == finished.generation {
				now := c.now()
				events := state.complete(finished, now, activePeriod)
				for _, kind := range events {
					sequence++
					gitEvents = append([]Event{{Name: state.agent.Name, Kind: kind, At: now.UnixMilli(), ID: sequence}}, gitEvents...)
					gitEvents = gitEvents[:min(60, len(gitEvents))]
				}
				// A tick can rebuild the queue while this sample is in flight.
				for i, queued := range queue {
					if queued == state {
						queue = append(queue[:i], queue[i+1:]...)
						break
					}
				}
			}
			drain()
			send()
		}
	}
}

func copyMeasurement[T int | int64](original *T) *T {
	if original == nil {
		return nil
	}
	value := *original
	return &value
}

func (s *collectionState) complete(finished collectionCompletion, now time.Time, period time.Duration) []string {
	result := finished.result
	status, err := finished.status, finished.err
	var runtime []Event
	if err == nil && status == "Connected" {
		result, runtime, err = validateObservation(result, s.agent.T3, now)
	}
	if err != nil || status == "Probe failed" {
		s.view.Status = "Probe failed"
		s.failures = min(3, s.failures+1)
		s.next = finished.started.Add(period * time.Duration(1<<s.failures))
		s.trees = nil
		return nil
	}
	s.next = time.Time{}
	s.failures = 0
	switch status {
	case "Connected", "Stopped", "Identity changed":
	default:
		status = "Unavailable"
	}
	s.view.Status = status
	if status != "Connected" {
		s.trees = nil
		return nil
	}
	if s.agent.T3 {
		s.view.Runtime = "T3 unavailable"
		if runtime != nil {
			s.view.Runtime = "T3"
			for i := range runtime {
				runtime[i].Name = s.agent.Name
			}
			s.runtime = runtime
		}
	}
	previous := map[string]Tree{}
	for _, tree := range s.trees {
		if _, ok := previous[tree.ID]; !ok {
			previous[tree.ID] = tree
		}
	}
	var changes []string
	emitted := map[string]bool{}
	files := 0
	for _, tree := range result.Trees {
		files += tree.Files
		before, ok := previous[tree.ID]
		if !ok {
			continue
		}
		kind := ""
		if before.Head != tree.Head {
			if tree.Commit {
				kind = "Local commit"
			}
		} else if before.Fingerprint != tree.Fingerprint {
			kind = "Workspace cleared"
			if tree.Files != 0 {
				kind = "Workspace edited"
			}
		}
		if kind != "" && !emitted[kind] {
			changes = append(changes, kind)
			emitted[kind] = true
		}
	}
	s.trees = append([]Tree(nil), result.Trees...)
	at, duration, checked, total := now.UnixMilli(), now.UnixMilli()-finished.started.UnixMilli(), len(result.Trees), result.Total
	s.view.At, s.view.Duration, s.view.Checked, s.view.Total, s.view.Files = &at, &duration, &checked, &total, &files
	return changes
}
