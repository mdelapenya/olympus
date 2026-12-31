package observation

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

var thread = ThreadScope{Member: member, Reader: "slack-bot", Workspace: "workspace", Channel: "channel", Root: "1.1"}

func rootSample(scope ThreadScope, seq uint64, count uint64, latest string) RootSample {
	return RootSample{Scope: scope, Epoch: 1, Seq: seq, Fresh: true, Metadata: verified(RootMetadata{Count: count, Latest: latest})}
}

func reply(ts, revision string) Reply {
	key := thread.rootKey()
	key.MessageTS = ts
	return Reply{Key: key, Revision: evidence(revision), Proof: evidence("reply-" + ts)}
}

func root(t *testing.T, state ThreadState, sample RootSample) (ThreadState, []ReplyChange) {
	t.Helper()
	next, changes, err := state.ObserveRoot(sample)
	if err != nil {
		t.Fatal(err)
	}
	return next, changes
}

func captureReplies(t *testing.T, scope ThreadScope, seq uint64, meta RootMetadata, exhaustive bool,
	respond func(*http.Request) (int, fixturePage[Reply]),
) (ReplyScan, error) {
	t.Helper()
	stream := ScanScope{Provider: Slack, Member: scope.Member, Reader: scope.Reader,
		Workspace: scope.Workspace, Channel: scope.Channel, Root: scope.Root, Endpoint: "replies"}
	if !exhaustive {
		stream.Filters = "oldest=overlap"
	}
	read := ReadToken{Scope: stream, Epoch: 1, Seq: seq}
	cursor := NewCursor(read, fmt.Sprintf("anchored-root-%d", seq), "")
	var rows []Reply
	cursor, err := paginate(t.Context(), cursor, 10, pageAdapter(t, respond), &rows)
	return ReplyScan{
		Cursor: cursor, Before: rootSample(scope, seq-1, meta.Count, meta.Latest),
		After: rootSample(scope, seq+1, meta.Count, meta.Latest), Replies: rows, Exhaustive: exhaustive,
		Checked: time.Unix(int64(seq*60), 0), Proof: evidence("verified-thread-coverage"),
	}, err
}

func onePage(rows ...Reply) func(*http.Request) (int, fixturePage[Reply]) {
	return func(*http.Request) (int, fixturePage[Reply]) {
		return http.StatusOK, fixturePage[Reply]{Rows: rows}
	}
}

func replyRead(t *testing.T, state ThreadState, scan ReplyScan) (ThreadState, []ReplyChange) {
	t.Helper()
	next, changes, err := state.ReconcileReplies(scan)
	if err != nil {
		t.Fatal(err)
	}
	return next, changes
}

func TestDeletedAdvertisedReplyStopsDiscovery(t *testing.T) {
	state, _ := root(t, NewThread(thread, 1), rootSample(thread, 1, 1, "2.1"))
	empty, err := captureReplies(t, thread, 2, RootMetadata{Count: 1, Latest: "2.1"}, false, onePage())
	if err != nil {
		t.Fatal(err)
	}
	state, changes := replyRead(t, state, empty)
	if state.Settled || state.Through != "" || state.Metadata.Metadata.Value.Latest != "2.1" || len(changes) != 0 {
		t.Fatal("empty filtered page erased unresolved advertised reply")
	}
	state, _ = root(t, state, rootSample(thread, 4, 0, ""))
	if state.Settled || state.Metadata.Metadata.Value.Latest != "" {
		t.Fatal("initial zero sample did not keep discovery pending with revised metadata")
	}
	state, _ = root(t, state, rootSample(thread, 4, 0, ""))
	if state.Settled {
		t.Fatal("replaying a zero sample passed the coherence check")
	}
	for seq := uint64(5); seq < 20; seq++ {
		state, _ = root(t, state, rootSample(thread, seq, 0, ""))
		if state.Due(time.Unix(int64(seq*60), 0), time.Second, time.Minute) {
			t.Fatalf("confirmed zero initiated another discovery read at sample %d", seq)
		}
	}
	state, _ = root(t, state, rootSample(thread, 20, 1, "3.100000001"))
	if !state.Due(time.Unix(1200, 0), time.Second, time.Minute) {
		t.Fatal("new reply did not make discovery due")
	}
	newReply := reply("3.100000001", "new")
	scan, err := captureReplies(t, thread, 21, RootMetadata{Count: 1, Latest: newReply.Key.MessageTS}, false, onePage(newReply))
	if err != nil {
		t.Fatal(err)
	}
	state, changes = replyRead(t, state, scan)
	if len(changes) != 1 || changes[0].Key != newReply.Key || !state.Settled || state.Through != newReply.Key.MessageTS {
		t.Fatalf("new reply was not captured exactly: %+v", changes)
	}
	state, changes = replyRead(t, state, scan)
	if len(changes) != 0 {
		t.Fatal("duplicate captured reply produced another change")
	}
}

func TestReplyEditAndDeletionConverge(t *testing.T) {
	old, newest := reply("2.09", "old"), reply("2.1", "last")
	meta := RootMetadata{Count: 2, Latest: newest.Key.MessageTS}
	scan, err := captureReplies(t, thread, 2, meta, true, onePage(old, newest))
	if err != nil {
		t.Fatal(err)
	}
	state, changes := replyRead(t, NewThread(thread, 1), scan)
	if len(changes) != 2 || state.Through != newest.Key.MessageTS || !state.Settled {
		t.Fatalf("initial exhaustive response did not settle: %+v", changes)
	}
	now := time.Unix(4*60, 0)
	if !state.Due(now, time.Second, time.Minute) {
		t.Fatal("unchanged root count prevented rotating validation")
	}

	edited := reply(old.Key.MessageTS, "edited")
	scan, err = captureReplies(t, thread, 5, meta, true, func(r *http.Request) (int, fixturePage[Reply]) {
		if r.URL.Query().Get("cursor") == "" {
			return http.StatusOK, fixturePage[Reply]{Rows: []Reply{edited}, Next: "next", More: true}
		}
		return http.StatusBadGateway, fixturePage[Reply]{}
	})
	if err == nil || scan.Cursor.Complete() || scan.Cursor.Next != "next" {
		t.Fatalf("failed second page did not preserve the gap: %+v, %v", scan.Cursor, err)
	}
	state, changes = replyRead(t, state, scan)
	if len(changes) != 1 || changes[0].Version.Revision != edited.Revision ||
		state.Through != newest.Key.MessageTS || state.Replies[newest.Key.MessageTS].Deleted {
		t.Fatalf("partial scan lost a verified edit or retracted an unseen reply: %+v", changes)
	}
	scan, err = captureReplies(t, thread, 8, meta, true, onePage(edited, newest))
	if err != nil {
		t.Fatal(err)
	}
	state, changes = replyRead(t, state, scan)
	if len(changes) != 0 || state.Due(scan.Checked.Add(time.Second), time.Second, time.Minute) {
		t.Fatal("successful convergence immediately reread or redelivered an edit")
	}

	deletedMeta := RootMetadata{Count: 1, Latest: edited.Key.MessageTS}
	scan, err = captureReplies(t, thread, 11, deletedMeta, true, onePage(edited))
	if err != nil {
		t.Fatal(err)
	}
	scan.After.Metadata = verified(meta)
	unchanged, changes := replyRead(t, state, scan)
	if len(changes) != 0 || unchanged.Replies[newest.Key.MessageTS].Deleted {
		t.Fatal("incoherent root samples certified deletion")
	}
	scan.After.Metadata = verified(deletedMeta)
	state, changes = replyRead(t, unchanged, scan)
	if len(changes) != 1 || changes[0].Key != newest.Key || !changes[0].Version.Deleted ||
		state.Through != newest.Key.MessageTS || state.Metadata.Metadata.Value.Latest != edited.Key.MessageTS {
		t.Fatalf("deletion did not converge while preserving high-water: %+v", changes)
	}
	stale, err := captureReplies(t, thread, 8, meta, true, onePage(edited, newest))
	if err != nil {
		t.Fatal(err)
	}
	state, changes = replyRead(t, state, stale)
	if len(changes) != 0 || !state.Replies[newest.Key.MessageTS].Deleted {
		t.Fatal("delayed buffered response resurrected a deleted reply")
	}

	zero, err := captureReplies(t, thread, 14, RootMetadata{}, true, onePage())
	if err != nil {
		t.Fatal(err)
	}
	state, changes = replyRead(t, state, zero)
	if len(changes) != 1 || changes[0].Key != edited.Key || !changes[0].Version.Deleted ||
		state.Through != newest.Key.MessageTS || state.Due(zero.Checked.Add(time.Hour), time.Second, time.Minute) {
		t.Fatal("verified root-only scan did not settle the thread and preserve coverage")
	}
}

func TestReplyCoverageIsolatedAcrossThreads(t *testing.T) {
	first := NewThread(thread, 1)
	first, _ = root(t, first, rootSample(thread, 1, 1, "2.1"))
	other := thread
	other.Root = "1.2"
	second := NewThread(other, 1)
	firstScan, err := captureReplies(t, thread, 2, RootMetadata{Count: 1, Latest: "2.1"}, true,
		func(*http.Request) (int, fixturePage[Reply]) { return http.StatusNotFound, fixturePage[Reply]{} })
	if err == nil {
		t.Fatal("missing thread succeeded")
	}
	first, _ = replyRead(t, first, firstScan)
	otherScan, err := captureReplies(t, other, 2, RootMetadata{}, true, onePage())
	if err != nil {
		t.Fatal(err)
	}
	second, _ = replyRead(t, second, otherScan)
	if first.Settled || !second.Settled || first.Through != "" {
		t.Fatal("missing thread blocked sibling progress or gained coverage")
	}
	if _, _, err := first.ReconcileReplies(otherScan); err != ErrScope {
		t.Fatalf("foreign thread response was accepted: %v", err)
	}
}

func TestInterveningRootChangePreventsCoverage(t *testing.T) {
	state, _ := root(t, NewThread(thread, 1), rootSample(thread, 2, 1, "2.1"))
	zero, err := captureReplies(t, thread, 3, RootMetadata{}, true, onePage())
	if err != nil {
		t.Fatal(err)
	}
	zero.Before.Seq = 1
	updated, changes := replyRead(t, state, zero)
	if updated.Settled || len(changes) != 0 || updated.Metadata != state.Metadata {
		t.Fatal("an intervening contradictory root sample certified coverage")
	}
	zero.Cursor.Read.Epoch++
	if _, _, err := state.ReconcileReplies(zero); err != ErrScope {
		t.Fatalf("read from another epoch was accepted: %v", err)
	}
}
