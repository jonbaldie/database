package mysql

import (
	"testing"
)

func TestWireAmbiguousWhereColumn(t *testing.T) {
	db := openIssue448TestDB(t)
	for _, query := range []string{
		"CREATE DATABASE trial",
		"USE trial",
		"CREATE TABLE a (id INT PRIMARY KEY, v INT)",
		"CREATE TABLE b (id INT PRIMARY KEY, w INT)",
		"INSERT INTO a VALUES (1, 10)",
		"INSERT INTO b VALUES (1, 20)",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	rows, err := db.Query("SELECT * FROM a, b WHERE id = 1")
	if rows != nil {
		defer rows.Close()
		for rows.Next() {
		}
		err = rows.Err()
	}
	mysqlErr := wireError(t, err)
	if mysqlErr.Number != 1052 || string(mysqlErr.SQLState[:]) != "23000" || mysqlErr.Message != "Column 'id' in where clause is ambiguous" {
		t.Fatalf("wire where err = %d %s %q", mysqlErr.Number, mysqlErr.SQLState, mysqlErr.Message)
	}
	rows, err = db.Query("SELECT * FROM a, b WHERE id + 1 = 2")
	if rows != nil {
		defer rows.Close()
		for rows.Next() {
		}
		err = rows.Err()
	}
	mysqlErr = wireError(t, err)
	if mysqlErr.Number != 1052 || string(mysqlErr.SQLState[:]) != "23000" || mysqlErr.Message != "Column 'id' in where clause is ambiguous" {
		t.Fatalf("wire computed where err = %d %s %q", mysqlErr.Number, mysqlErr.SQLState, mysqlErr.Message)
	}
}

func TestWireAmbiguousOnColumn(t *testing.T) {
	db := openIssue448TestDB(t)
	for _, query := range []string{
		"CREATE DATABASE trial",
		"USE trial",
		"CREATE TABLE a (id INT PRIMARY KEY, v INT)",
		"CREATE TABLE b (id INT PRIMARY KEY, w INT)",
		"INSERT INTO a VALUES (1, 10)",
		"INSERT INTO b VALUES (1, 20)",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	rows, err := db.Query("SELECT * FROM a JOIN b ON id = b.id")
	if rows != nil {
		defer rows.Close()
		for rows.Next() {
		}
		err = rows.Err()
	}
	mysqlErr := wireError(t, err)
	if mysqlErr.Number != 1052 || string(mysqlErr.SQLState[:]) != "23000" || mysqlErr.Message != "Column 'id' in on clause is ambiguous" {
		t.Fatalf("wire on err = %d %s %q", mysqlErr.Number, mysqlErr.SQLState, mysqlErr.Message)
	}
}
