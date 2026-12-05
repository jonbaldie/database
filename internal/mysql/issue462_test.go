package mysql

import (
	"testing"

	"github.com/jonbaldie/database/internal/catalog"
)

func TestIssue462UnknownAccountSeesUnrestrictedColumnPrivileges(t *testing.T) {
	executor := ddlExecutorForTest(t)
	definition := catalog.Definition{Namespaces: map[string]catalog.Namespace{"app": {Name: "app"}}}
	ghost := newTestSession(executor.server, testSessionOptions{account: "ghost"})
	if got := informationSchemaColumnPrivileges(ghost, definition, "app"); got != "select,insert,update,references" {
		t.Fatalf("unknown-account privileges = %q, want unrestricted", got)
	}
	locked := newTestSession(executor.server, testSessionOptions{account: "locked"})
	definition.Accounts = map[string]catalog.Account{
		"locked": {Name: "locked", Locked: true, Grants: []catalog.Grant{{Privilege: "DATA_READ", Namespace: "app"}}},
	}
	if got := informationSchemaColumnPrivileges(locked, definition, "app"); got != "" {
		t.Fatalf("locked-account privileges = %q, want none", got)
	}
}
