package mysql

import (
	"strings"
	"testing"
)

func TestWireMultiFrameMessageRoundTrip(t *testing.T) {
	db := openIssue448TestDB(t)
	literal := strings.Repeat("a", maximumPacketFrame)
	var got string
	if err := db.QueryRow("SELECT LENGTH('" + literal + "')").Scan(&got); err != nil {
		t.Fatalf("multi-frame query: %v", err)
	}
	if got != "16777215" {
		t.Fatalf("multi-frame result = %q, want 16777215", got)
	}
}
