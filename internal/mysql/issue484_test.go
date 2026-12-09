package mysql

import (
	"database/sql"
	"strings"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/jonbaldie/database/internal/catalog"
	"github.com/jonbaldie/database/internal/credential"
)

func openIssue484Server(t *testing.T) string {
	t.Helper()
	store, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Rows().Close() })
	admin := catalog.InitialAdministrator("admin", credential.PasswordHash("issue484-secret"))
	admin.Grants = append(admin.Grants, catalog.Grant{Privilege: "DATA_READ", Namespace: "trial"}, catalog.Grant{Privilege: "DATA_WRITE", Namespace: "trial"}, catalog.Grant{Privilege: "SCHEMA_MANAGEMENT", Namespace: "trial"}, catalog.Grant{Privilege: "DATA_READ", Namespace: "testdb"}, catalog.Grant{Privilege: "DATA_WRITE", Namespace: "testdb"}, catalog.Grant{Privilege: "SCHEMA_MANAGEMENT", Namespace: "testdb"})
	if err := store.CreateAccount(admin); err != nil {
		t.Fatal(err)
	}
	server, err := NewWithConfig("127.0.0.1:0", Config{Catalog: store})
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve()
	t.Cleanup(func() { _ = server.CloseGracefully() })
	return server.Listener.Addr().String()
}

func openIssue484DB(t *testing.T, addr, schema string) *sql.DB {
	t.Helper()
	cfg := driver.NewConfig()
	cfg.User, cfg.Passwd = "admin", "issue484-secret"
	cfg.Net, cfg.Addr = "tcp", addr
	cfg.DBName = schema
	cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 30*time.Second, 30*time.Second, 30*time.Second
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	return db
}

func TestIssue484UnknownHandshakeDatabaseIsLeftUnset(t *testing.T) {
	db := openIssue484DB(t, openIssue484Server(t), "testdb")
	if err := db.Ping(); err != nil {
		t.Fatalf("ping with an unknown handshake database: %v", err)
	}
	var current sql.NullString
	if err := db.QueryRow("SELECT DATABASE()").Scan(&current); err != nil {
		t.Fatal(err)
	}
	if current.Valid {
		t.Fatalf("SELECT DATABASE() = %q, want no database selected", current.String)
	}
	if _, err := db.Exec("CREATE TABLE t (id INT)"); err == nil || !strings.Contains(err.Error(), "1046") || !strings.Contains(err.Error(), "no database selected") {
		t.Fatalf("unqualified CREATE TABLE: error = %v, want error 1046", err)
	}
	if _, err := db.Exec("USE testdb"); err == nil || !strings.Contains(err.Error(), "1049") {
		t.Fatalf("USE testdb: error = %v, want error 1049", err)
	}
	for _, query := range []string{"CREATE DATABASE testdb", "USE testdb", "CREATE TABLE t (id INT)"} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("%q after creating the database: %v", query, err)
		}
	}
}

func TestIssue484ValidHandshakeDatabaseStillWorks(t *testing.T) {
	addr := openIssue484Server(t)
	db := openIssue484DB(t, addr, "")
	if _, err := db.Exec("CREATE DATABASE trial"); err != nil {
		t.Fatal(err)
	}
	valid := openIssue484DB(t, addr, "trial")
	var current sql.NullString
	if err := valid.QueryRow("SELECT DATABASE()").Scan(&current); err != nil {
		t.Fatal(err)
	}
	if !current.Valid || current.String != "trial" {
		t.Fatalf("SELECT DATABASE() with a valid handshake database = %v, want trial", current)
	}
	if _, err := valid.Exec("CREATE TABLE t (id INT)"); err != nil {
		t.Fatalf("unqualified CREATE TABLE with a valid handshake database: %v", err)
	}
}
