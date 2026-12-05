package mysql

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jonbaldie/database/internal/catalog"
	"github.com/jonbaldie/database/internal/instance"
)

func backupExecutor(t *testing.T, username string, grants []catalog.Grant) *textStatementExecutor {
	t.Helper()
	store, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	metadata := instance.Metadata{
		Schema: "database.instance/v1", InstanceID: "source-live", State: "stopped",
		AdminAccount: "admin", DataVersion: instance.CurrentDataVersion,
	}
	admin := catalog.InitialAdministrator("admin", "hash")
	admin.Grants = append(admin.Grants, catalog.Grant{Privilege: "DATA_READ", Namespace: "app"}, catalog.Grant{Privilege: "DATA_WRITE", Namespace: "app"}, catalog.Grant{Privilege: "SCHEMA_MANAGEMENT", Namespace: "app"})
	if err := store.CreateAccount(admin); err != nil {
		t.Fatalf("create account admin: %v", err)
	}
	server, err := NewWithConfig("127.0.0.1:0", Config{
		Catalog: store, Instance: metadata, Version: "0.1.0",
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { _ = server.Listener.Close() })
	seedSQL(t, &textStatementExecutor{session: newTestSession(server, testSessionOptions{account: "admin"})}, "CREATE DATABASE app")
	if username != "admin" {
		if err := store.CreateAccount(catalog.Account{Name: username, PasswordHash: "hash", Grants: grants}); err != nil {
			t.Fatalf("create account: %v", err)
		}
	}
	return &textStatementExecutor{session: newTestSession(server, testSessionOptions{account: username, database: "app"})}
}

func TestBackupInstanceCapturesCommittedCatalogSnapshot(t *testing.T) {
	executor := backupExecutor(t, "admin", nil)
	seedSQL(t, executor, "CREATE TABLE items (id INT)", "INSERT INTO items VALUES (7)")
	result, err := executeStatement(executor, "BACKUP INSTANCE")
	if err != nil {
		t.Fatalf("backup instance: %v", err)
	}
	if len(result.columns) != 2 || result.columns[0] != "path" || result.columns[1] != "content" {
		t.Fatalf("columns = %#v", result.columns)
	}
	files := map[string]string{}
	for _, row := range result.rows {
		files[row[0]] = row[1]
	}
	var metadata instance.Metadata
	if err := json.Unmarshal([]byte(files["instance.json"]), &metadata); err != nil {
		t.Fatalf("decode instance: %v", err)
	}
	if metadata.InstanceID != "source-live" || metadata.State != "stopped" {
		t.Fatalf("instance metadata = %#v", metadata)
	}
	var definition catalog.Definition
	if err := json.Unmarshal([]byte(files["catalog.json"]), &definition); err != nil {
		t.Fatalf("decode catalog: %v", err)
	}
	table := definition.Namespaces["app"].Tables["items"]
	if !equalRows(table.Rows, [][]string{{"7"}}) {
		t.Fatalf("catalog rows = %#v", table.Rows)
	}
}

func TestBackupInstanceRejectsInvalidInstanceMetadata(t *testing.T) {
	valid := instance.Metadata{
		Schema: "database.instance/v1", InstanceID: "source-live", State: "stopped",
		AdminAccount: "admin", DataVersion: instance.CurrentDataVersion,
	}
	for _, test := range []struct {
		name     string
		mutate   func(*instance.Metadata)
		wantCode uint16
	}{
		{"schema", func(metadata *instance.Metadata) { metadata.Schema = "other" }, 1684},
		{"identity", func(metadata *instance.Metadata) { metadata.InstanceID = "" }, 1684},
		{"account", func(metadata *instance.Metadata) { metadata.AdminAccount = "" }, 1684},
	} {
		t.Run(test.name, func(t *testing.T) {
			executor := backupExecutor(t, "admin", nil)
			metadata := valid
			test.mutate(&metadata)
			executor.session.server.config.Instance = metadata
			_, err := executeStatement(executor, "BACKUP INSTANCE")
			failure, ok := err.(sqlFailure)
			if !ok || failure.code != test.wantCode {
				t.Fatalf("backup error = %#v, want sqlFailure code %d", err, test.wantCode)
			}
		})
	}
}

func TestBackupInstanceRequiresOperationalControl(t *testing.T) {
	executor := backupExecutor(t, "reader", []catalog.Grant{{Privilege: "OPERATIONAL_OBSERVATION"}})
	_, err := executeStatement(executor, "BACKUP INSTANCE")
	failure, ok := err.(sqlFailure)
	if !ok || failure.code != 1227 {
		t.Fatalf("expected access denied, got %#v", err)
	}
}

func TestBackupInstanceStreamsCatalogInBoundedChunks(t *testing.T) {
	executor := backupExecutor(t, "admin", nil)
	executor.streamRows = true
	payload := strings.Repeat("x", instanceBackupChunkSize*2)
	seedSQL(t, executor, "CREATE TABLE items (value TEXT)", "INSERT INTO items VALUES ('"+payload+"')")
	result, err := executeStatement(executor, "BACKUP INSTANCE")
	if err != nil {
		t.Fatalf("backup instance: %v", err)
	}
	if result.stream == nil || len(result.rows) != 0 {
		t.Fatalf("stream result = %#v", result)
	}
	files := map[string]string{}
	chunks := map[string]int{}
	if err := result.stream(func(row []string, _ []bool) error {
		files[row[0]] += row[1]
		chunks[row[0]]++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if chunks["catalog.json"] < 2 {
		t.Fatalf("catalog chunks = %d, want at least 2", chunks["catalog.json"])
	}
	var definition catalog.Definition
	if err := json.Unmarshal([]byte(files["catalog.json"]), &definition); err != nil {
		t.Fatalf("decode streamed catalog: %v", err)
	}
	if got := definition.Namespaces["app"].Tables["items"].Rows[0][0]; got != payload {
		t.Fatalf("streamed payload length = %d, want %d", len(got), len(payload))
	}
}
