package mysql

import (
	"database/sql"
	"encoding/binary"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/jonbaldie/database/internal/catalog"
	"github.com/jonbaldie/database/internal/credential"
)

func openIssue448TestDB(t *testing.T) *sql.DB {
	t.Helper()
	store, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Rows().Close() })
	admin := catalog.InitialAdministrator("admin", credential.PasswordHash("issue448-secret"))
	admin.Grants = append(admin.Grants, catalog.Grant{Privilege: "DATA_READ", Namespace: "trial"}, catalog.Grant{Privilege: "DATA_WRITE", Namespace: "trial"}, catalog.Grant{Privilege: "SCHEMA_MANAGEMENT", Namespace: "trial"})
	if err := store.CreateAccount(admin); err != nil {
		t.Fatal(err)
	}
	server, err := NewWithConfig("127.0.0.1:0", Config{
		Catalog: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve()
	t.Cleanup(func() { _ = server.CloseGracefully() })
	cfg := driver.NewConfig()
	cfg.User, cfg.Passwd = "admin", "issue448-secret"
	cfg.Net, cfg.Addr = "tcp", server.Listener.Addr().String()
	cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 30*time.Second, 30*time.Second, 30*time.Second
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	return db
}

func assertLastInsertIDAndAffected(t *testing.T, res sql.Result, wantID, wantAffected int64, label string) {
	t.Helper()
	gotID, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("%s LastInsertId: %v", label, err)
	}
	if gotID != wantID {
		t.Fatalf("%s LastInsertId = %d, want %d", label, gotID, wantID)
	}
	gotAffected, err := res.RowsAffected()
	if err != nil {
		t.Fatalf("%s RowsAffected: %v", label, err)
	}
	if gotAffected != wantAffected {
		t.Fatalf("%s RowsAffected = %d, want %d", label, gotAffected, wantAffected)
	}
}

func TestIssue448AutoIncrementLastInsertID(t *testing.T) {
	db := openIssue448TestDB(t)
	for _, query := range []string{
		"CREATE DATABASE trial",
		"USE trial",
		"CREATE TABLE ids (id BIGINT PRIMARY KEY AUTO_INCREMENT, label VARCHAR(20) NOT NULL)",
	} {
		res, err := db.Exec(query)
		if err != nil {
			t.Fatalf("setup %q: %v", query, err)
		}
		assertLastInsertIDAndAffected(t, res, 0, 0, "setup "+query)
	}
	res, err := db.Exec("INSERT INTO ids (label) VALUES ('one')")
	if err != nil {
		t.Fatalf("single insert: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 1, 1, "single text insert")
	res, err = db.Exec("INSERT INTO ids (label) VALUES ('two'), ('three')")
	if err != nil {
		t.Fatalf("multi insert: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 2, 2, "multi text insert")
	res, err = db.Exec("INSERT INTO ids (id, label) VALUES (10, 'explicit')")
	if err != nil {
		t.Fatalf("explicit insert: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 0, 1, "explicit id insert")
	res, err = db.Exec("UPDATE ids SET label = 'updated' WHERE id = 10")
	if err != nil {
		t.Fatalf("update: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 0, 1, "update")
	res, err = db.Exec("DELETE FROM ids WHERE id = 10")
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 0, 1, "delete")
	res, err = db.Exec("INSERT INTO ids (label) VALUES ('after-explicit')")
	if err != nil {
		t.Fatalf("after explicit insert: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 11, 1, "after explicit")
	rows, err := db.Query("SELECT id, label FROM ids ORDER BY id")
	if err != nil {
		t.Fatalf("select stored rows: %v", err)
	}
	defer rows.Close()
	stored := [][2]string{{"1", "one"}, {"2", "two"}, {"3", "three"}, {"11", "after-explicit"}}
	for wantIndex, want := range stored {
		if !rows.Next() {
			t.Fatalf("missing stored row %d with label %q", wantIndex+1, want[1])
		}
		var id int
		var label string
		if err := rows.Scan(&id, &label); err != nil {
			t.Fatalf("scan stored row: %v", err)
		}
		wantID, err := strconv.Atoi(want[0])
		if err != nil {
			t.Fatal(err)
		}
		if label != want[1] || id != wantID {
			t.Fatalf("stored row = (%d, %q), want (%d, %q)", id, label, wantID, want[1])
		}
	}
	if rows.Next() {
		t.Fatal("unexpected extra stored row")
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("stored rows err: %v", err)
	}
}

func TestIssue448PreparedStatementLastInsertID(t *testing.T) {
	db := openIssue448TestDB(t)
	for _, query := range []string{
		"CREATE DATABASE trial",
		"USE trial",
		"CREATE TABLE ids (id BIGINT PRIMARY KEY AUTO_INCREMENT, label VARCHAR(20) NOT NULL)",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("setup %q: %v", query, err)
		}
	}
	stmtOmit, err := db.Prepare("INSERT INTO ids (label) VALUES (?)")
	if err != nil {
		t.Fatalf("prepare omit: %v", err)
	}
	defer stmtOmit.Close()
	res, err := stmtOmit.Exec("prep-one")
	if err != nil {
		t.Fatalf("exec prep-one: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 1, 1, "prepared omit 1")
	res, err = stmtOmit.Exec("prep-two")
	if err != nil {
		t.Fatalf("exec prep-two: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 2, 1, "prepared omit 2")
	stmtNull, err := db.Prepare("INSERT INTO ids (id, label) VALUES (?, ?)")
	if err != nil {
		t.Fatalf("prepare null: %v", err)
	}
	defer stmtNull.Close()
	res, err = stmtNull.Exec(nil, "prep-null")
	if err != nil {
		t.Fatalf("exec prep-null: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 3, 1, "prepared explicit NULL")
	res, err = stmtNull.Exec(20, "prep-explicit")
	if err != nil {
		t.Fatalf("exec prep-explicit: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 0, 1, "prepared explicit non-NULL")
}

func TestIssue448InsertSelectAndPartialFailure(t *testing.T) {
	db := openIssue448TestDB(t)
	for _, query := range []string{
		"CREATE DATABASE trial",
		"USE trial",
		"CREATE TABLE src (k BIGINT, label VARCHAR(20) NOT NULL)",
		"INSERT INTO src (k, label) VALUES (100, 'a'), (101, 'b')",
		"CREATE TABLE ids (id BIGINT PRIMARY KEY AUTO_INCREMENT, label VARCHAR(20) NOT NULL)",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("setup %q: %v", query, err)
		}
	}
	res, err := db.Exec("INSERT INTO ids (label) SELECT label FROM src ORDER BY k")
	if err != nil {
		t.Fatalf("insert select generated: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 1, 2, "insert select generated")
	res, err = db.Exec("INSERT INTO ids (id, label) SELECT k, label FROM src ORDER BY k")
	if err != nil {
		t.Fatalf("insert select explicit: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 0, 2, "insert select explicit")
	if _, err := db.Exec("INSERT INTO ids (id, label) VALUES (NULL, 'ok'), (100, 'dup')"); err == nil {
		t.Fatal("expected error for partial multi-row insert failure, got nil")
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM ids").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 4 {
		t.Fatalf("row count after failed multi-row insert = %d, want 4", count)
	}
}

func TestIssue448UpsertReplaceAndPlainTable(t *testing.T) {
	db := openIssue448TestDB(t)
	for _, query := range []string{
		"CREATE DATABASE trial",
		"USE trial",
		"CREATE TABLE ids (id BIGINT PRIMARY KEY AUTO_INCREMENT, label VARCHAR(20) NOT NULL)",
		"CREATE TABLE plain (id BIGINT PRIMARY KEY, label VARCHAR(20) NOT NULL)",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("setup %q: %v", query, err)
		}
	}
	res, err := db.Exec("INSERT INTO ids (label) VALUES ('a') ON DUPLICATE KEY UPDATE label = VALUES(label)")
	if err != nil {
		t.Fatalf("upsert new row: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 1, 1, "upsert inserted generated")
	res, err = db.Exec("INSERT INTO ids (id, label) VALUES (1, 'changed') ON DUPLICATE KEY UPDATE label = VALUES(label)")
	if err != nil {
		t.Fatalf("upsert update only: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 0, 2, "upsert update only")
	res, err = db.Exec("REPLACE INTO ids (label) VALUES ('r')")
	if err != nil {
		t.Fatalf("replace generated: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 2, 1, "replace generated")
	res, err = db.Exec("REPLACE INTO ids (id, label) VALUES (10, 'explicit-replace')")
	if err != nil {
		t.Fatalf("replace explicit: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 0, 1, "replace explicit")
	res, err = db.Exec("INSERT INTO plain (id, label) VALUES (5, 'p')")
	if err != nil {
		t.Fatalf("plain insert: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 0, 1, "plain table")
}

func TestIssue448DefaultAndSetForms(t *testing.T) {
	db := openIssue448TestDB(t)
	for _, query := range []string{
		"CREATE DATABASE trial",
		"USE trial",
		"CREATE TABLE dflt (id BIGINT PRIMARY KEY AUTO_INCREMENT, label VARCHAR(20) NOT NULL DEFAULT 'dflt')",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("setup %q: %v", query, err)
		}
	}
	res, err := db.Exec("INSERT INTO dflt (id, label) VALUES (DEFAULT, 'via-default')")
	if err != nil {
		t.Fatalf("default value insert: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 1, 1, "insert default value")
	res, err = db.Exec("INSERT INTO dflt SET label = 'via-set'")
	if err != nil {
		t.Fatalf("insert set: %v", err)
	}
	assertLastInsertIDAndAffected(t, res, 2, 1, "insert set")
}

func TestIssue448OKPacketEncodesGeneratedIDAbove250(t *testing.T) {
	executor := newIssue448PacketExecutor(t)
	seed448PacketExecutor(t, executor, "CREATE TABLE ids (id BIGINT PRIMARY KEY AUTO_INCREMENT, label VARCHAR(20) NOT NULL)")
	affected, id, payload := issue448PacketOK(t, executor, "INSERT INTO ids (id, label) VALUES (250, 'seed')")
	if affected != 1 || id != 0 {
		t.Fatalf("explicit 250: affected=%d id=%d, want 1 and 0", affected, id)
	}
	affected, id, payload = issue448PacketOK(t, executor, "INSERT INTO ids (label) VALUES ('big')")
	if affected != 1 || id != 251 {
		t.Fatalf("generated 251: affected=%d id=%d, want 1 and 251", affected, id)
	}
	if len(payload) < 5 || payload[0] != 0x00 || payload[1] != 1 || payload[2] != 0xfc || payload[3] != 0xfb || payload[4] != 0x00 {
		t.Fatalf("OK payload = %x, want length-encoded 251", payload)
	}
}

func newIssue448PacketExecutor(t *testing.T) *queryExecutor {
	t.Helper()
	store, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	server := newTestServer(t, Config{Catalog: store, Version: "0.1.0", TimeZone: "UTC"})
	session := newTestSession(server, testSessionOptions{database: "app"})
	executor := newQueryExecutor(session)
	seedSQL(t, &executor.statements, "CREATE DATABASE app", "USE app")
	return executor
}

func seed448PacketExecutor(t *testing.T, executor *queryExecutor, query string) {
	t.Helper()
	if _, err := executeStatement(&executor.statements, query); err != nil {
		t.Fatalf("execute %q: %v", query, err)
	}
}

func issue448PacketOK(t *testing.T, executor *queryExecutor, query string) (uint64, uint64, []byte) {
	t.Helper()
	client, server := net.Pipe()
	errCh := make(chan error, 1)
	go func() {
		errCh <- executor.writeQueryResult(server, 0, query, nil)
		_ = server.Close()
	}()
	defer func() { _ = client.Close() }()
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	header := make([]byte, 4)
	if _, err := io.ReadFull(client, header); err != nil {
		t.Fatalf("read OK header: %v", err)
	}
	payload := make([]byte, int(header[0])|int(header[1])<<8|int(header[2])<<16)
	if _, err := io.ReadFull(client, payload); err != nil {
		t.Fatalf("read OK payload: %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("write result: %v", err)
	}
	if len(payload) == 0 || payload[0] != 0x00 {
		t.Fatalf("not an OK packet: %x", payload)
	}
	affected, next := readLenencUintForIssue448(payload, 1)
	id, _ := readLenencUintForIssue448(payload, next)
	return affected, id, payload
}

func readLenencUintForIssue448(payload []byte, offset int) (uint64, int) {
	if offset >= len(payload) {
		return 0, offset
	}
	switch payload[offset] {
	case 0xfc:
		return uint64(binary.LittleEndian.Uint16(payload[offset+1:])), offset + 3
	case 0xfd:
		return uint64(payload[offset+1]) | uint64(payload[offset+2])<<8 | uint64(payload[offset+3])<<16, offset + 4
	case 0xfe:
		return binary.LittleEndian.Uint64(payload[offset+1:]), offset + 9
	default:
		return uint64(payload[offset]), offset + 1
	}
}
