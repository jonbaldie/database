package mysql

import (
	"database/sql"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/jonbaldie/database/internal/catalog"
	"github.com/jonbaldie/database/internal/credential"
)

func openIssue648DB(t *testing.T) *sql.DB {
	t.Helper()
	store, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Rows().Close() })
	admin := catalog.InitialAdministrator("admin", credential.PasswordHash("issue648-secret"))
	if err := store.CreateAccount(admin); err != nil {
		t.Fatal(err)
	}
	server, err := NewWithConfig("127.0.0.1:0", Config{Catalog: store})
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve()
	t.Cleanup(func() { _ = server.CloseGracefully() })

	cfg := driver.NewConfig()
	cfg.User, cfg.Passwd = "admin", "issue648-secret"
	cfg.Net, cfg.Addr = "tcp", server.Listener.Addr().String()
	cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 30*time.Second, 30*time.Second, 30*time.Second
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestIssue648QuotedIdentifiersRejectControlPathAndDelimiterCharacters(t *testing.T) {
	db := openIssue648DB(t)
	for _, query := range []string{
		"CREATE DATABASE scratch",
		"USE scratch",
		"CREATE TABLE base (id INT PRIMARY KEY)",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}

	forbiddenNames := []struct {
		label string
		name  string
	}{
		{"tab", "a\tb"},
		{"newline", "a\nb"},
		{"carriage_return", "a\rb"},
		{"nul", "a\x00b"},
		{"del", "a\x7fb"},
		{"c1_control", "a\u0085b"},
		{"slash", "/../../canary"},
		{"backslash", `a\b`},
		{"comma", "a,b"},
		{"semicolon", "a;b"},
	}

	for _, tc := range forbiddenNames {
		quoted := "`" + tc.name + "`"
		queries := []string{
			"CREATE DATABASE " + quoted,
			"CREATE TABLE " + quoted + " (id INT PRIMARY KEY)",
			"CREATE TABLE ok_" + tc.label + " (" + quoted + " INT PRIMARY KEY)",
			"RENAME TABLE base TO " + quoted,
			"ALTER TABLE base RENAME TO " + quoted,
			"ALTER TABLE base ADD COLUMN " + quoted + " INT",
			"CREATE INDEX " + quoted + " ON base (id)",
			"SHOW CREATE TABLE " + quoted,
		}
		for _, query := range queries {
			if _, err := db.Exec(query); err == nil {
				t.Errorf("accepted forbidden %s identifier in %q", tc.label, query)
			}
		}
		err := validateIdentifierLength(tc.name)
		failure, isFailure := err.(sqlFailure)
		if !isFailure || failure.code != 1103 {
			t.Errorf("validateIdentifierLength(%q) = %v, want sqlFailure code 1103", tc.name, err)
		}
		if _, ok := singleIdentifier(tc.name); ok {
			t.Errorf("singleIdentifier accepted forbidden bare %s name %q", tc.label, tc.name)
		}
		if _, _, ok := consumeShowIdentifierPart(quoted); ok {
			t.Errorf("consumeShowIdentifierPart accepted forbidden quoted %s name %q", tc.label, quoted)
		}
	}
	for _, bare := range []string{"a/b", `a\b`, "a,b", "a;b", "a\x00b"} {
		if _, _, ok := consumeShowIdentifierPart(bare); ok {
			t.Errorf("consumeShowIdentifierPart accepted forbidden bare identifier %q", bare)
		}
	}
	if name, rest, ok := consumeShowIdentifierPart("`my.db` tail"); !ok || name != "my.db" || rest != " tail" {
		t.Fatalf("consumeShowIdentifierPart valid quoted = (%q, %q, %t), want (my.db, ' tail', true)", name, rest, ok)
	}
	if _, _, ok := consumeShowIdentifierPart("`unclosed"); ok {
		t.Fatal("consumeShowIdentifierPart accepted unclosed quoted identifier")
	}
	if _, _, ok := consumeShowIdentifierPart(".leadingdot"); ok {
		t.Fatal("consumeShowIdentifierPart accepted leading dot")
	}

	// Valid quoted identifiers with dots, spaces, escaped backticks, and Unicode stay accepted.
	for _, query := range []string{
		"CREATE DATABASE `my.db`",
		"USE `my.db`",
		"CREATE TABLE `my.db`.`row``name` (`first col` INT PRIMARY KEY, `café` VARCHAR(16))",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("valid quoted identifier rejected in %q: %v", query, err)
		}
	}
	if err := validateIdentifierLength("valid.name`1"); err != nil {
		t.Fatalf("validateIdentifierLength rejected valid name: %v", err)
	}
}
