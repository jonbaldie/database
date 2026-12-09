package mysql

import (
	"testing"

	"github.com/jonbaldie/database/internal/catalog"
)

func TestDropDatabaseRemovesNamespaceGrantsAcrossCaseDifference(t *testing.T) {
	executor := ddlExecutorForTest(t)
	for _, account := range []catalog.Account{
		{Name: "admin", PasswordHash: "hash", Grants: []catalog.Grant{{Privilege: accountManagerPrivilege}}},
		{Name: "reader", PasswordHash: "hash", Grants: []catalog.Grant{{Privilege: "DATA_READ", Namespace: "appstore"}}},
	} {
		if err := executor.server.config.Catalog.CreateAccount(account); err != nil {
			t.Fatalf("create %s: %v", account.Name, err)
		}
	}
	for _, query := range []string{"CREATE DATABASE AppStore", "DROP DATABASE APPSTORE"} {
		if _, err := executeStatement(executor, query); err != nil {
			t.Fatalf("statement %q: %v", query, err)
		}
	}
	executor.session.username = "admin"
	result, err := executeStatement(executor, "SHOW GRANTS FOR 'reader'")
	if err != nil {
		t.Fatalf("SHOW GRANTS FOR reader: %v", err)
	}
	for _, row := range result.rows {
		for _, value := range row {
			if value == "GRANT DATA_READ ON appstore.* TO 'reader'" {
				t.Fatalf("grant survived DROP DATABASE across case difference: %#v", result.rows)
			}
		}
	}
}
