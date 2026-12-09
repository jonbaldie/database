package mysql

import "testing"

func TestGroupingAndDistinctAgreeWithEqualityOnMixedNumerics(t *testing.T) {
	executor := ddlExecutorForTest(t)
	for _, query := range []string{
		"CREATE TABLE cd (id INT PRIMARY KEY, i INT, d DECIMAL(5,2))",
		"INSERT INTO cd VALUES (1, 1, NULL), (2, 1, 2.00)",
	} {
		if _, err := executeStatement(executor, query); err != nil {
			t.Fatalf("setup %q: %v", query, err)
		}
	}
	result, err := executeStatement(executor, "SELECT COUNT(*) FROM cd WHERE COALESCE(i, d) = 1")
	if err != nil {
		t.Fatalf("where count: %v", err)
	}
	if !equalRows(result.rows, [][]string{{"2"}}) {
		t.Fatalf("where equality rows = %#v, want [[2]]", result.rows)
	}
	result, err = executeStatement(executor, "SELECT COUNT(*) FROM cd GROUP BY COALESCE(i, d)")
	if err != nil {
		t.Fatalf("group by: %v", err)
	}
	if !equalRows(result.rows, [][]string{{"2"}}) {
		t.Fatalf("group by rows = %#v, want one group [[2]]", result.rows)
	}
	result, err = executeStatement(executor, "SELECT DISTINCT COALESCE(i, d) FROM cd")
	if err != nil {
		t.Fatalf("distinct: %v", err)
	}
	if len(result.rows) != 1 {
		t.Fatalf("distinct rows = %#v, want 1 row", result.rows)
	}
}
