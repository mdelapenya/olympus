package observation

import (
	"context"
	"fmt"
	"math"
	"slices"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
)

// PageRequest pins each page to its read allocation, exact query and stable
// range anchor. Number starts at one, even when restarting from overlap.
type PageRequest struct {
	Read   ReadToken
	Anchor string
	Token  string
	Number uint64
}

// Page is a validated adapter result. A boundary is the last safe coverage
// position in the adapter's query order. Adapters only set Coherent when
// the response belongs to a verified stable range anchored by the request.
// Retention gaps and incoherent pages can still contribute positive rows.
type Page[T any] struct {
	Request      PageRequest
	Status       Status
	Rows         []T
	Proof        assignment.Digest
	Reason       string
	Next         string
	Boundary     string
	Exhausted    bool
	Coherent     bool
	RetentionGap bool
}

// Cursor stores transport continuation separately from committed coverage.
// Keep independent values for newest-root, older-root and each reply stream.
// On identity, filter or anchor change, use NewCursor with a fresh read and a
// provider-specific overlapping anchor based on the last appropriate Through.
type Cursor struct {
	Read       ReadToken
	Anchor     string
	Next       string
	Number     uint64
	Through    string
	Exhausted  bool
	Coherent   bool
	SeenTokens []string
}

func NewCursor(read ReadToken, anchor, through string) Cursor {
	return Cursor{Read: read, Anchor: anchor, Number: 1, Through: through, Coherent: anchor != ""}
}

func (c Cursor) Request() PageRequest {
	return PageRequest{Read: c.Read, Anchor: c.Anchor, Token: c.Next, Number: c.Number}
}

// Complete permits absence checks only where this exact query is also
// exhaustive for the relevant set of objects. Open inventory never is.
func (c Cursor) Complete() bool {
	return c.Read.Valid() && c.Anchor != "" && c.Exhausted && c.Next == "" && c.Coherent && c.Number > 1
}

// PageReadError reports a provider status after its available evidence was
// committed. Its scope and reason are available on the committed Page.
type PageReadError struct{ Status Status }

func (e PageReadError) Error() string {
	switch e.Status {
	case Missing:
		return "provider page is missing"
	case Partial:
		return "provider page is partial"
	default:
		return "provider page read failed"
	}
}

// ScanPages performs up to limit reads. A commit must atomically save the page's
// observations, recipient dispositions and cursor with a CAS on the old state.
// A partial page can commit individually verified rows without moving the
// cursor. Store ambiguity must be resolved by the caller before resuming.
func ScanPages[T any](ctx context.Context, cursor Cursor, limit int,
	read func(context.Context, PageRequest) (Page[T], error), commit func(Cursor, Page[T], Cursor) error,
) (Cursor, error) {
	if !cursor.Read.Valid() || cursor.Number == 0 || limit < 1 || read == nil || commit == nil {
		return cursor, ErrCoverage
	}
	for i := 0; i < limit && !cursor.Exhausted; i++ {
		if err := ctx.Err(); err != nil {
			return cursor, err
		}
		page, err := read(ctx, cursor.Request())
		if err != nil {
			return cursor, err
		}
		next, err := advancePage(cursor, page)
		if err != nil {
			return cursor, err
		}
		if err := commit(cursor, page, next); err != nil {
			return cursor, err
		}
		cursor = next
		if page.Status != Known {
			return cursor, PageReadError{Status: page.Status}
		}
	}
	return cursor, nil
}

func advancePage[T any](cursor Cursor, page Page[T]) (Cursor, error) {
	if page.Request != cursor.Request() {
		return cursor, ErrScope
	}
	switch page.Status {
	case Missing, Failed:
		if len(page.Rows) != 0 {
			return cursor, ErrCoverage
		}
		return cursor, nil
	case Partial:
		if len(page.Rows) > 0 && page.Proof == (assignment.Digest{}) {
			return cursor, ErrCoverage
		}
		return cursor, nil
	case Known:
		if page.Proof == (assignment.Digest{}) {
			return cursor, ErrCoverage
		}
	default:
		return cursor, ErrCoverage
	}
	if page.Exhausted == (page.Next != "") || cursor.Number == math.MaxUint64 {
		return cursor, ErrCoverage
	}
	if page.Next != "" && (page.Next == cursor.Next || slices.Contains(cursor.SeenTokens, page.Next)) {
		return cursor, fmt.Errorf("%w: repeated continuation", ErrCoverage)
	}
	next := cursor
	next.Number++
	next.Exhausted = page.Exhausted
	next.Coherent = cursor.Coherent && page.Coherent && !page.RetentionGap
	next.Next = page.Next
	if page.Next != "" {
		next.SeenTokens = append(slices.Clone(cursor.SeenTokens), page.Next)
	}
	if next.Coherent && page.Boundary != "" {
		next.Through = page.Boundary
	}
	return next, nil
}
