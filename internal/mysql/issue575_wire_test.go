package mysql

import (
	"errors"
	"testing"

	driver "github.com/go-sql-driver/mysql"
)

func wireError(t *testing.T, err error) *driver.MySQLError {
	t.Helper()
	var mysqlErr *driver.MySQLError
	if !errors.As(err, &mysqlErr) {
		t.Fatalf("wire err = %T %v, want MySQLError", err, err)
	}
	return mysqlErr
}

func TestWireUnknownColumnClauseText(t *testing.T) {
	db := openIssue448TestDB(t)
	for _, query := range []string{
		"CREATE DATABASE trial",
		"USE trial",
		"CREATE TABLE t (id INT PRIMARY KEY, label VARCHAR(20))",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	rows, err := db.Query("SELECT id FROM t WHERE nosuch = 1")
	if rows != nil {
		rows.Close()
	}
	mysqlErr := wireError(t, err)
	if mysqlErr.Number != 1054 || string(mysqlErr.SQLState[:]) != "42S22" || mysqlErr.Message != "Unknown column 'nosuch' in 'where clause'" {
		t.Fatalf("wire where err = %d %s %q", mysqlErr.Number, mysqlErr.SQLState, mysqlErr.Message)
	}
}

func TestWireDuplicateColumnIsNotUnknownColumn(t *testing.T) {
	db := openIssue448TestDB(t)
	for _, query := range []string{
		"CREATE DATABASE trial",
		"USE trial",
		"CREATE TABLE t (id INT PRIMARY KEY, label VARCHAR(20))",
		"INSERT INTO t VALUES (1, 'a')",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	cases := []struct{ query, message string }{
		{"INSERT INTO t (id, id) VALUES (2, 3)", "Column 'id' specified twice"},
		{"UPDATE t SET label = 'b', label = 'c' WHERE id = 1", "Column 'label' specified twice"},
		{"INSERT INTO t (id, label) VALUES (1, 'x') ON DUPLICATE KEY UPDATE label = 'b', label = 'c'", "Column 'label' specified twice"},
	}
	for _, tc := range cases {
		_, err := db.Exec(tc.query)
		mysqlErr := wireError(t, err)
		if mysqlErr.Number != 1110 || string(mysqlErr.SQLState[:]) != "42000" || mysqlErr.Message != tc.message {
			t.Fatalf("%s: wire err = %d %s %q, want 1110 42000 %q", tc.query, mysqlErr.Number, mysqlErr.SQLState, mysqlErr.Message, tc.message)
		}
	}
}
