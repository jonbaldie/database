package mysql

import "testing"

func TestCompositePrimaryKeyUpdateFindsRow(t *testing.T) {
	executor := ddlExecutorForTest(t)
	for _, query := range []string{
		"CREATE TABLE pairs (a VARCHAR(8) NOT NULL, b VARCHAR(8) NOT NULL, v INT, PRIMARY KEY (a, b))",
		"INSERT INTO pairs VALUES ('x', 'y', 1), ('a;b', 'c', 2)",
	} {
		if _, err := executeStatement(executor, query); err != nil {
			t.Fatalf("setup %q: %v", query, err)
		}
	}
	if _, err := executeStatement(executor, "UPDATE pairs SET v = 10 WHERE a = 'x' AND b = 'y'"); err != nil {
		t.Fatalf("update x,y: %v", err)
	}
	if _, err := executeStatement(executor, "UPDATE pairs SET v = 20 WHERE a = 'a;b' AND b = 'c'"); err != nil {
		t.Fatalf("update a;b,c: %v", err)
	}
	result, err := executeStatement(executor, "SELECT v FROM pairs WHERE a = 'a;b' AND b = 'c'")
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if !equalRows(result.rows, [][]string{{"20"}}) {
		t.Fatalf("rows = %#v, want [[20]]", result.rows)
	}
}
