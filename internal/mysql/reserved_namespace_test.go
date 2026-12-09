package mysql

import (
	"strings"
	"testing"
)

func TestReservedNamespaceNamesCannotBeCreated(t *testing.T) {
	executor := ddlExecutorForTest(t)
	queries := []string{
		"CREATE DATABASE mysql",
		"CREATE DATABASE performance_schema",
		"CREATE DATABASE sys",
		"CREATE SCHEMA mysql",
		"CREATE DATABASE MYSQL",
		"CREATE DATABASE Performance_Schema",
		"CREATE DATABASE SYS",
		"CREATE DATABASE IF NOT EXISTS mysql",
		"CREATE SCHEMA IF NOT EXISTS sys",
	}
	for _, query := range queries {
		if _, err := executeStatement(executor, query); err == nil || !strings.Contains(err.Error(), "reserved") || !isFailureCode(err, 1044) {
			t.Fatalf("%q: error = %v, want reserved error 1044", query, err)
		}
	}
	if _, err := executeStatement(executor, "CREATE TABLE mysql.t (id INT)"); err == nil {
		t.Fatal("CREATE TABLE in a reserved namespace succeeded")
	}
	result, err := executeStatement(executor, "SHOW DATABASES")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range result.rows {
		for _, name := range []string{"mysql", "performance_schema", "sys"} {
			if strings.EqualFold(row[0], name) {
				t.Fatalf("SHOW DATABASES lists reserved namespace %q", row[0])
			}
		}
	}
}

func TestOrdinaryNamespaceCreationStillWorks(t *testing.T) {
	executor := ddlExecutorForTest(t)
	for _, query := range []string{
		"CREATE DATABASE trial",
		"CREATE DATABASE IF NOT EXISTS trial",
		"CREATE TABLE trial.t (id INT)",
	} {
		if _, err := executeStatement(executor, query); err != nil {
			t.Fatalf("%q: %v", query, err)
		}
	}
	if _, err := executeStatement(executor, "CREATE DATABASE information_schema"); err == nil || !strings.Contains(err.Error(), "read-only") || !isFailureCode(err, 1044) {
		t.Fatalf("information_schema: error = %v, want read-only error 1044", err)
	}
	if _, err := executeStatement(executor, "CREATE DATABASE IF NOT EXISTS information_schema"); err == nil || !strings.Contains(err.Error(), "read-only") || !isFailureCode(err, 1044) {
		t.Fatalf("information_schema if not exists: error = %v, want read-only error 1044", err)
	}
}
