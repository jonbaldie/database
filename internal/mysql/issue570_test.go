package mysql

import "testing"

func TestUnrenderTimestampRowsConvertsCopiedRows(t *testing.T) {
	defs := []columnMetadata{{typ: mysqlTypeTimestamp}, {typ: mysqlTypeVarchar}, {typ: mysqlTypeTimestamp}}
	rows := [][]string{
		{"2024-01-01 12:00:00", "2024-01-01 12:00:00", storedSQLNullValue},
		{"not-a-date", "x", "2024-06-01 12:00:00"},
	}
	unrenderTimestampRows(rows, defs, 120)
	want := [][]string{
		{"2024-01-01 10:00:00", "2024-01-01 12:00:00", storedSQLNullValue},
		{"not-a-date", "x", "2024-06-01 10:00:00"},
	}
	if !equalRows(rows, want) {
		t.Fatalf("rows = %#v, want %#v", rows, want)
	}
	unrenderTimestampRows(rows, defs, 0)
	if !equalRows(rows, want) {
		t.Fatalf("zero offset changed rows = %#v", rows)
	}
	if got := contextTimeZoneOffset(&composedQueryContext{executor: &relationExecutor{}}); got != 0 {
		t.Fatalf("sessionless executor context offset = %d, want 0", got)
	}
}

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
	multi := &queryResult{
		columns:  []string{"a", "b"},
		rows:     [][]string{{"2024-01-01 12:00:00", "2024-06-01 12:00:00"}, {"2024-02-01 12:00:00", "not-a-date"}},
		nulls:    [][]bool{{false, false}, {false, false}},
		metadata: []columnMetadata{{typ: mysqlTypeTimestamp}, {typ: mysqlTypeTimestamp}},
	}
	unrenderTimestampResult(multi, 120)
	wantMulti := [][]string{{"2024-01-01 10:00:00", "2024-06-01 10:00:00"}, {"2024-02-01 10:00:00", "not-a-date"}}
	if !equalRows(multi.rows, wantMulti) {
		t.Fatalf("multi rows = %#v, want %#v", multi.rows, wantMulti)
	}
}

func TestTimeZoneOffsetHelpers(t *testing.T) {
	if got := executorTimeZoneOffset(nil); got != 0 {
		t.Fatalf("nil executor offset = %d, want 0", got)
	}
	if got := executorTimeZoneOffset(&relationExecutor{}); got != 0 {
		t.Fatalf("sessionless executor offset = %d, want 0", got)
	}
	if got := executorTimeZoneOffset(&relationExecutor{session: &session{timeZone: "+02:00"}}); got != 120 {
		t.Fatalf("executor offset = %d, want 120", got)
	}
	if got := executorTimeZoneOffset(&relationExecutor{session: &session{timeZone: "bogus"}}); got != 0 {
		t.Fatalf("bogus executor offset = %d, want 0", got)
	}
	if got := contextTimeZoneOffset(nil); got != 0 {
		t.Fatalf("nil context offset = %d, want 0", got)
	}
	if got := contextTimeZoneOffset(&composedQueryContext{}); got != 0 {
		t.Fatalf("executorless context offset = %d, want 0", got)
	}
	ctx := &composedQueryContext{executor: &relationExecutor{session: &session{timeZone: "-05:00"}}}
	if got := contextTimeZoneOffset(ctx); got != -300 {
		t.Fatalf("context offset = %d, want -300", got)
	}
	ctx.executor.session.timeZone = "bogus"
	if got := contextTimeZoneOffset(ctx); got != 0 {
		t.Fatalf("bogus context offset = %d, want 0", got)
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
	result, err = executeStatement(executor, "SELECT (SELECT ts FROM ts)")
	if err != nil {
		t.Fatalf("scalar row select: %v", err)
	}
	if !equalRows(result.rows, [][]string{{"2024-01-01 10:00:00"}}) {
		t.Fatalf("scalar row rows = %#v, want [[2024-01-01 10:00:00]]", result.rows)
	}
	result, err = executeStatement(executor, "SELECT id FROM ts WHERE ts IN (SELECT ts FROM ts)")
	if err != nil {
		t.Fatalf("in subquery select: %v", err)
	}
	if !equalRows(result.rows, [][]string{{"1"}}) {
		t.Fatalf("in subquery rows = %#v, want [[1]]", result.rows)
	}
	result, err = executeStatement(executor, "WITH d AS (SELECT ts FROM ts) SELECT d1.ts, d2.ts FROM d d1, d d2")
	if err != nil {
		t.Fatalf("cte double reference: %v", err)
	}
	if !equalRows(result.rows, [][]string{{"2024-01-01 10:00:00", "2024-01-01 10:00:00"}}) {
		t.Fatalf("cte rows = %#v, want one 10:00 pair", result.rows)
	}
}
