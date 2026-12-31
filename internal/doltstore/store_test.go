package doltstore

import (
	"math"
	"strings"
	"testing"

	"github.com/mdelapenya/olympus/internal/wake"
)

func TestCursor(t *testing.T) {
	key := wake.Key{Observer: strings.Repeat("a", 48), InstallationID: math.MaxInt64, RepositoryID: math.MaxInt64 - 1, Kind: wake.Issue, Number: math.MaxInt}
	got, err := parseCursor(cursor(key))
	if err != nil || got != key {
		t.Fatalf("cursor round trip got %+v, %v", got, err)
	}
	invalid := key
	invalid.RepositoryID = -1
	for _, s := range []string{"", "!", "e30", cursor(invalid), cursor(key) + "\n"} {
		if _, err := parseCursor(s); err == nil {
			t.Errorf("accepted malformed cursor %q", s)
		}
	}
}

func TestRejectUnsafeDSN(t *testing.T) {
	for _, dsn := range []string{"", "user@tcp(localhost)/", "user@tcp(localhost)/relay?autocommit=0"} {
		if _, err := Open(t.Context(), dsn); err == nil {
			t.Error("accepted missing database or unsafe session setting")
		}
	}
}
