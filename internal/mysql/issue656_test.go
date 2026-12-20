package mysql

import (
	"runtime"
	"strings"
	"testing"
)

// Folded literal cells must not allocate per DP cell. The shape below
// allocated 131589 times before the fix; keys are now built once.
func TestIssue656FoldedLiteralCellsDoNotAllocatePerCell(t *testing.T) {
	value := strings.Repeat("ab", 256)
	pattern := strings.Repeat("%b", 256) + "%"
	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	if !likeMatch(value, pattern, '\\', true) {
		t.Fatalf("likeMatch(%q, %q) unexpectedly did not match", value, pattern)
	}
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if allocs := after.Mallocs - before.Mallocs; allocs > 10000 {
		t.Fatalf("likeMatch allocated %d objects; want at most 10000", allocs)
	}
}

// Folded literal cells must still match by comparison key, not by byte
// equality, after keys are cached per value rune.
func TestIssue656FoldedLiteralCellsMatchByKey(t *testing.T) {
	tests := []struct {
		value, pattern string
		fold           bool
		want           bool
	}{
		{value: "Élan", pattern: "e%", fold: true, want: true},
		{value: "Élan", pattern: "e%", fold: false, want: false},
		{value: "cafe", pattern: "cafÉ", fold: true, want: true},
		{value: "CAFÉ", pattern: "%caf%", fold: true, want: true},
		{value: "abc", pattern: "abd", fold: true, want: false},
		{value: "aBc", pattern: "AbC", fold: true, want: true},
		{value: "aBc", pattern: "AbC", fold: false, want: false},
		{value: "É", pattern: "%e%", fold: true, want: true},
		{value: "x", pattern: "%y%", fold: true, want: false},
	}

	for _, test := range tests {
		if got := likeMatch(test.value, test.pattern, '\\', test.fold); got != test.want {
			t.Errorf("likeMatch(%q, %q, fold=%v) = %v, want %v", test.value, test.pattern, test.fold, got, test.want)
		}
	}
}
