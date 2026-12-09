package mysql

import "testing"

func TestUnrenderTimestampResultConvertsOnlyTimestampCells(t *testing.T) {
	result := &queryResult{
		columns:  []string{"ts", "label"},
		rows:     [][]string{{"2024-01-01 12:00:00", "2024-01-01 12:00:00"}},
		nulls:    [][]bool{{false, false}},
		metadata: []columnMetadata{{typ: mysqlTypeTimestamp}, {typ: mysqlTypeVarchar}},
	}
	unrenderTimestampResult(result, 120)
	if result.rows[0][0] != "2024-01-01 10:00:00" {
		t.Fatalf("timestamp cell = %q, want UTC 10:00", result.rows[0][0])
	}
	if result.rows[0][1] != "2024-01-01 12:00:00" {
		t.Fatalf("varchar cell changed: %q", result.rows[0][1])
	}
	unrenderTimestampResult(result, 0)
	if result.rows[0][0] != "2024-01-01 10:00:00" {
		t.Fatalf("zero offset changed cell: %q", result.rows[0][0])
	}
	unrenderTimestampResult(nil, 120)
	nullResult := &queryResult{columns: []string{"ts"}, rows: [][]string{{"2024-01-01 12:00:00"}}, nulls: [][]bool{{true}}, metadata: []columnMetadata{{typ: mysqlTypeTimestamp}}}
	unrenderTimestampResult(nullResult, 120)
	if nullResult.rows[0][0] != "2024-01-01 12:00:00" {
		t.Fatalf("null cell changed: %q", nullResult.rows[0][0])
	}
}

func TestTimestampRenderingThroughAggregatesAndSubqueries(t *testing.T) {
	executor := ddlExecutorForTest(t)
	for _, query := range []string{
		"SET time_zone = '+02:00'",
		"CREATE TABLE ts (id INT PRIMARY KEY, ts TIMESTAMP)",
		"INSERT INTO ts VALUES (1, '2024-01-01 10:00:00')",
	} {
		if _, err := executeStatement(executor, query); err != nil {
			t.Fatalf("setup %q: %v", query, err)
		}
	}
	result, err := executeStatement(executor, "SELECT ts, MAX(ts), COALESCE(ts) FROM ts GROUP BY id, ts")
	if err != nil {
		t.Fatalf("aggregate select: %v", err)
	}
	want := [][]string{{"2024-01-01 10:00:00", "2024-01-01 10:00:00", "2024-01-01 10:00:00"}}
	if !equalRows(result.rows, want) {
		t.Fatalf("aggregate rows = %#v, want %#v", result.rows, want)
	}
	result, err = executeStatement(executor, "SELECT id FROM ts WHERE ts = (SELECT ts FROM ts)")
	if err != nil {
		t.Fatalf("scalar subquery select: %v", err)
	}
	if !equalRows(result.rows, [][]string{{"1"}}) {
		t.Fatalf("scalar subquery rows = %#v, want [[1]]", result.rows)
	}
	result, err = executeStatement(executor, "SELECT ts FROM (SELECT ts FROM ts) d")
	if err != nil {
		t.Fatalf("derived select: %v", err)
	}
	if !equalRows(result.rows, [][]string{{"2024-01-01 10:00:00"}}) {
		t.Fatalf("derived rows = %#v, want [[2024-01-01 10:00:00]]", result.rows)
	}
}
