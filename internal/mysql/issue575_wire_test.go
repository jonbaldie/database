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
	if mysqlErr.Number != 1054 || mysqlErr.Message != "Unknown column 'nosuch' in 'where clause'" {
		t.Fatalf("wire where err = %d %q", mysqlErr.Number, mysqlErr.Message)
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
	cases := []string{
		"INSERT INTO t (id, id) VALUES (2, 3)",
		"UPDATE t SET label = 'b', label = 'c' WHERE id = 1",
		"INSERT INTO t (id, label) VALUES (1, 'x') ON DUPLICATE KEY UPDATE label = 'b', label = 'c'",
	}
	for _, query := range cases {
		_, err := db.Exec(query)
		mysqlErr := wireError(t, err)
		if mysqlErr.Number != 1110 || mysqlErr.Message != "Column 'label' specified twice" && query != cases[0] {
			t.Fatalf("%s: wire err = %d %q, want 1110", query, mysqlErr.Number, mysqlErr.Message)
		}
	}
}
