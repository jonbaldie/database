package mysql

import "testing"

func TestUnknownWindowUsesWindowErrorNumber(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	_, err := executeStatement(executor, "SELECT ROW_NUMBER() OVER w FROM items")
	if !isFailureCode(err, 3579) {
		t.Fatalf("unknown window err = %v, want 3579", err)
	}
}
