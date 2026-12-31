package observation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
)

type fixturePage[T any] struct {
	Rows         []T
	Next         string
	Boundary     string
	More         bool
	Incoherent   bool
	RetentionGap bool
}

func pageAdapter[T any](t *testing.T, respond func(*http.Request) (int, fixturePage[T])) func(context.Context, PageRequest) (Page[T], error) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, response := respond(r)
		w.WriteHeader(status)
		if status == http.StatusOK || status == http.StatusPartialContent {
			if err := json.NewEncoder(w).Encode(response); err != nil {
				t.Error(err)
			}
		}
	}))
	t.Cleanup(server.Close)
	return func(ctx context.Context, request PageRequest) (Page[T], error) {
		query := url.Values{
			"anchor": {request.Anchor},
			"cursor": {request.Token},
			"page":   {strconv.FormatUint(request.Number, 10)},
			"filter": {request.Read.Scope.Filters},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"?"+query.Encode(), nil)
		if err != nil {
			return Page[T]{}, err
		}
		response, err := server.Client().Do(req)
		if err != nil {
			return Page[T]{}, err
		}
		defer response.Body.Close()
		page := Page[T]{Request: request}
		switch response.StatusCode {
		case http.StatusNotFound:
			page.Status, page.Reason = Missing, "object unavailable"
		case http.StatusOK, http.StatusPartialContent:
			var body fixturePage[T]
			if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
				return page, err
			}
			page.Status = Known
			if response.StatusCode == http.StatusPartialContent {
				page.Status = Partial
			}
			page.Rows, page.Next, page.Boundary = body.Rows, body.Next, body.Boundary
			page.Exhausted, page.Coherent, page.RetentionGap = !body.More, !body.Incoherent, body.RetentionGap
			page.Proof = evidence(request.Anchor + "/" + strconv.FormatUint(request.Number, 10))
		default:
			page.Status, page.Reason = Failed, "page request failed"
		}
		return page, nil
	}
}

func TestLongPaginationResumesWithSeparateCoverage(t *testing.T) {
	const count = 132
	scope := ScanScope{Provider: GitHub, Member: member, Reader: "reader", Repo: repo, Endpoint: "open-pulls", Filters: "state=open"}
	cursor := NewCursor(ReadToken{Scope: scope, Epoch: 1, Seq: 9}, "pinned-inventory-range", "initial")
	fetch := pageAdapter(t, func(r *http.Request) (int, fixturePage[int]) {
		q := r.URL.Query()
		index, err := strconv.Atoi(q.Get("page"))
		if err != nil || q.Get("anchor") != "pinned-inventory-range" || q.Get("filter") != "state=open" {
			t.Errorf("unexpected query %s", r.URL.RawQuery)
		}
		if index > 1 && q.Get("cursor") != fmt.Sprintf("page-%d", index) {
			t.Errorf("incorrect continuation %q for page %d", q.Get("cursor"), index)
		}
		page := fixturePage[int]{Rows: []int{index}, Boundary: fmt.Sprintf("row-%d", index)}
		if index < count {
			page.Next, page.More = fmt.Sprintf("page-%d", index+1), true
		}
		return http.StatusOK, page
	})
	var rows []int
	for i := 0; i < 10 && !cursor.Exhausted; i++ {
		var err error
		cursor, err = paginate(t.Context(), cursor, 17, fetch, &rows)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 && (cursor.Next != "page-18" || cursor.Through != "row-17" || cursor.Complete()) {
			t.Fatalf("unexpected paused cursor: %+v", cursor)
		}
	}
	if !cursor.Complete() || cursor.Through != "row-132" || len(rows) != count {
		t.Fatalf("long scan did not finish: rows=%d through=%q", len(rows), cursor.Through)
	}
	for i, row := range rows {
		if row != i+1 {
			t.Fatalf("coverage skipped or duplicated index %d: %d", i, row)
		}
	}
}

func TestPaginationProtectsGapsAndScope(t *testing.T) {
	scope := ScanScope{Provider: GitHub, Member: member, Reader: "reader", Repo: repo, Endpoint: "open-pulls"}
	initial := NewCursor(ReadToken{Scope: scope, Epoch: 1, Seq: 1}, "anchor", "saved")
	for _, tc := range []struct {
		name       string
		status     int
		partial    Status
		gap        bool
		incoherent bool
		nextRows   int
	}{
		{name: "failed page", status: http.StatusBadGateway, partial: Failed, nextRows: 1},
		{name: "partial page", status: http.StatusPartialContent, partial: Partial, nextRows: 2},
		{name: "missing page", status: http.StatusNotFound, partial: Missing, nextRows: 1},
		{name: "retention gap", status: http.StatusOK, gap: true, nextRows: 2},
		{name: "unstable anchor", status: http.StatusOK, incoherent: true, nextRows: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fetch := pageAdapter(t, func(r *http.Request) (int, fixturePage[int]) {
				if r.URL.Query().Get("cursor") == "" {
					return http.StatusOK, fixturePage[int]{Rows: []int{1}, Boundary: "one", Next: "next", More: true}
				}
				return tc.status, fixturePage[int]{Rows: []int{2}, Boundary: "two", RetentionGap: tc.gap, Incoherent: tc.incoherent}
			})
			var rows []int
			got, err := paginate(t.Context(), initial, 8, fetch, &rows)
			if tc.status == http.StatusOK {
				if err != nil || !got.Exhausted {
					t.Fatalf("expected exhausted but uncertified range: %+v, %v", got, err)
				}
			} else {
				var status PageReadError
				if !errors.As(err, &status) || status.Status != tc.partial || got.Next != "next" || got.Number != 2 {
					t.Fatalf("failed page changed its retry position: %+v, %v", got, err)
				}
			}
			if got.Through != "one" || got.Complete() || len(rows) != tc.nextRows {
				t.Fatalf("gap moved coverage or lost a positive row: %+v, %v", got, rows)
			}
		})
	}
	for _, tc := range []struct {
		name   string
		mutate func(*Page[int])
		want   error
	}{
		{"wrong reader", func(p *Page[int]) { p.Request.Read.Scope.Reader = "different" }, ErrScope},
		{"wrong anchor", func(p *Page[int]) { p.Request.Anchor = "different" }, ErrScope},
		{"missing exhaustion", func(p *Page[int]) { p.Exhausted = false }, ErrCoverage},
		{"repeated continuation", func(p *Page[int]) { p.Exhausted, p.Next = false, "used" }, ErrCoverage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cursor := initial
			cursor.SeenTokens = []string{"used"}
			var rows []int
			got, err := paginate(t.Context(), cursor, 5, func(_ context.Context, req PageRequest) (Page[int], error) {
				page := Page[int]{Request: req, Status: Known, Rows: []int{1}, Exhausted: true, Proof: evidence("page")}
				tc.mutate(&page)
				return page, nil
			}, &rows)
			if !errors.Is(err, tc.want) || got.Request() != cursor.Request() || len(rows) != 0 {
				t.Fatalf("invalid page was accepted: %+v, %v", got, err)
			}
		})
	}
}

func TestCommitFailureRetainsLastDurablePage(t *testing.T) {
	scope := ScanScope{Provider: GitHub, Member: member, Reader: "reader", Repo: repo, Endpoint: "open-pulls"}
	initial := NewCursor(ReadToken{Scope: scope, Epoch: 1, Seq: 9}, "anchor", "saved")
	fetch := pageAdapter(t, func(r *http.Request) (int, fixturePage[int]) {
		if r.URL.Query().Get("cursor") == "" {
			return http.StatusOK, fixturePage[int]{Rows: []int{1}, Boundary: "one", Next: "next", More: true}
		}
		return http.StatusOK, fixturePage[int]{Rows: []int{2}, Boundary: "two"}
	})
	conflict := errors.New("fixture commit conflict")
	failed, err := ScanPages(t.Context(), initial, 3, fetch, func(_ Cursor, page Page[int], _ Cursor) error {
		if page.Request.Number == 2 {
			return conflict
		}
		return nil
	})
	if !errors.Is(err, conflict) || failed.Next != "next" || failed.Through != "one" {
		t.Fatalf("commit failure advanced the cursor: %+v, %v", failed, err)
	}
	var rows []int
	finished, err := paginate(t.Context(), failed, 3, fetch, &rows)
	if err != nil || !finished.Complete() || finished.Through != "two" || len(rows) != 1 || rows[0] != 2 {
		t.Fatalf("retry failed to resume the missing page: %+v, %v, %v", finished, rows, err)
	}
}

func TestScanScopeSeparatesExactFiltersAndIdentity(t *testing.T) {
	original := ScanScope{Provider: Slack, Member: member, Reader: "bot-a", Workspace: "workspace",
		Channel: "channel", Root: "1.1", Endpoint: "replies", Filters: "oldest=0"}
	initial := NewCursor(ReadToken{Scope: original, Epoch: 1, Seq: 9}, "anchor", "saved")
	scopes := []ScanScope{original, original, original, original}
	scopes[0].Reader = "bot-b"
	scopes[1].Filters = "oldest=1"
	scopes[2].Root = "1.10"
	scopes[3].Member.Member = "alternate"
	for _, other := range scopes {
		if !other.Valid() || other.Stream() == original.Stream() {
			t.Fatalf("distinct scan scope shares a stream: %+v", other)
		}
		restarted := NewCursor(ReadToken{Scope: other, Epoch: 1, Seq: 10}, "safe-overlap", initial.Through)
		if restarted.Next != "" || restarted.Number != 1 || restarted.Through != initial.Through {
			t.Fatalf("reader change reused a continuation: %+v", restarted)
		}
	}
}
