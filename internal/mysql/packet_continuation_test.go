package mysql

import (
	"strings"
	"testing"
)

func TestWireMultiFrameMessageRoundTrip(t *testing.T) {
	db := openIssue448TestDB(t)
	literal := strings.Repeat("a", maximumPacketFrame)
	var got string
	if err := db.QueryRow("SELECT '" + literal + "'").Scan(&got); err != nil {
		t.Fatalf("multi-frame query: %v", err)
	}
	if got != literal {
		t.Fatalf("multi-frame result length = %d, want %d", len(got), len(literal))
	}
}
