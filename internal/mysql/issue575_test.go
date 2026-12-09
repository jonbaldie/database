package mysql

import "testing"

func TestUnknownWindowUsesWindowErrorNumber(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	_, err := executeStatement(executor, "SELECT ROW_NUMBER() OVER w FROM items")
	if !isFailureCode(err, 3579) {
		t.Fatalf("unknown window err = %v, want 3579", err)
	}
}

func TestUnknownColumnCarriesClauseText(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	_, err := executeStatement(executor, "SELECT id FROM items WHERE nosuch = 1")
	if !isFailureCode(err, 1054) {
		t.Fatalf("where err = %v, want 1054", err)
	}
	if got, want := err.Error(), "Unknown column 'nosuch' in 'where clause'"; got != want {
		t.Fatalf("where err = %q, want %q", got, want)
	}
	_, err = executeStatement(executor, "SELECT nosuch FROM items")
	if got, want := errString(err), "Unknown column 'nosuch' in 'field list'"; got != want {
		t.Fatalf("field list err = %q, want %q", got, want)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

