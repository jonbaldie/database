package mysql

import (
	"testing"

	"github.com/jonbaldie/database/internal/catalog"
)

func TestForeignKeyReferenceRequiresGrantOnReferencedNamespace(t *testing.T) {
	executor := ddlExecutorForTest(t)
	seedSQL(t, executor,
		"CREATE DATABASE pub",
		"CREATE DATABASE secret",
		"CREATE DATABASE shared",
		"CREATE TABLE secret.creds (id BIGINT PRIMARY KEY, token VARCHAR(40))",
		"INSERT INTO secret.creds VALUES (1, 'x')",
		"CREATE TABLE shared.parent (id BIGINT PRIMARY KEY)",
		"CREATE TABLE pub.child (id BIGINT PRIMARY KEY, cid BIGINT)",
	)
	if err := executor.server.config.Catalog.CreateAccount(catalog.Account{
		Name:         "low",
		PasswordHash: "secret",
		Grants: []catalog.Grant{
			{Privilege: "DATA_READ", Namespace: "pub"},
			{Privilege: "DATA_WRITE", Namespace: "pub"},
			{Privilege: "SCHEMA_MANAGEMENT", Namespace: "pub"},
			{Privilege: "SCHEMA_MANAGEMENT", Namespace: "shared"},
		},
	}); err != nil {
		t.Fatalf("create account: %v", err)
	}
	low := &textStatementExecutor{session: newTestSession(executor.server, testSessionOptions{account: "low", database: "pub"})}

	for _, statement := range []string{
		"CREATE TABLE fk (id BIGINT PRIMARY KEY, cid BIGINT, FOREIGN KEY (cid) REFERENCES secret.creds(id))",
		"CREATE TABLE fk (id BIGINT PRIMARY KEY, cid BIGINT, FOREIGN KEY (cid) REFERENCES secret.nope(id))",
		"CREATE TABLE fk (id BIGINT PRIMARY KEY, cid BIGINT, FOREIGN KEY (cid) REFERENCES nosuchdb.t(id))",
		"CREATE TABLE fk (id BIGINT PRIMARY KEY, cid BIGINT, FOREIGN KEY (cid) REFERENCES SECRET.creds(id))",
		"ALTER TABLE child ADD COLUMN extra BIGINT, ADD FOREIGN KEY (cid) REFERENCES secret.creds(id)",
		"ALTER TABLE child ADD CONSTRAINT c FOREIGN KEY (cid) REFERENCES secret.creds(id)",
		"ALTER TABLE child ADD FOREIGN KEY (cid) REFERENCES secret.creds(nocol)",
	} {
		if _, err := executeStatement(low, statement); !isFailureCode(err, 1044) {
			t.Errorf("%s: want 1044 access denied, got %v", statement, err)
		}
	}

	for _, statement := range []string{
		"CREATE TABLE ok_local (id BIGINT PRIMARY KEY, cid BIGINT, FOREIGN KEY (cid) REFERENCES child(id))",
		"CREATE TABLE ok_qualified (id BIGINT PRIMARY KEY, cid BIGINT, FOREIGN KEY (cid) REFERENCES PUB.child(id))",
		"CREATE TABLE ok_shared (id BIGINT PRIMARY KEY, cid BIGINT, FOREIGN KEY (cid) REFERENCES shared.parent(id))",
		"ALTER TABLE child ADD FOREIGN KEY (cid) REFERENCES shared.parent(id)",
	} {
		if _, err := executeStatement(low, statement); err != nil {
			t.Errorf("%s: want success with grants on both namespaces, got %v", statement, err)
		}
	}

	owner := &textStatementExecutor{session: newTestSession(executor.server, testSessionOptions{database: "secret"})}
	if _, err := executeStatement(owner, "DROP TABLE creds"); err != nil {
		t.Fatalf("owner drop blocked by a foreign key from an ungranted account: %v", err)
	}
}
