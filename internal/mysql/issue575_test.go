package mysql

import (
	"testing"

	"github.com/jonbaldie/database/internal/catalog"
)

func TestUnknownWindowUsesWindowErrorNumber(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	_, err := executeStatement(executor, "SELECT ROW_NUMBER() OVER w FROM items")
	if !isFailureCode(err, 3579) {
		t.Fatalf("unknown window err = %v, want 3579", err)
	}
}

func TestUnknownColumnCarriesClauseText(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	_, err := executeStatement(executor, "SELECT id FROM items WHERE nosuch = 1")
	if !isFailureCode(err, 1054) {
		t.Fatalf("where err = %v, want 1054", err)
	}
	if got, want := err.Error(), "Unknown column 'nosuch' in 'where clause'"; got != want {
		t.Fatalf("where err = %q, want %q", got, want)
	}
	_, err = executeStatement(executor, "SELECT nosuch FROM items")
	if got, want := errString(err), "Unknown column 'nosuch' in 'field list'"; got != want {
		t.Fatalf("field list err = %q, want %q", got, want)
	}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestCheckConstraintUsesStructuredColumn(t *testing.T) {
	err := checkConstraintColumnFailure(catalog.Constraint{Name: "c1"}, errUnknownColumn("nosuch", ""))
	if !isFailureCode(err, 3820) {
		t.Fatalf("check err = %v, want 3820", err)
	}
	if got, want := err.Error(), "Check constraint 'c1' refers to non-existing column 'nosuch'."; got != want {
		t.Fatalf("check err = %q, want %q", got, want)
	}
	legacy := sqlFailure{code: 1054, state: "42S22", message: "unknown column 'legacy'"}
	legacyErr := checkConstraintColumnFailure(catalog.Constraint{Name: "c1"}, legacy)
	if got, want := legacyErr.Error(), "Check constraint 'c1' refers to non-existing column 'legacy'."; got != want {
		t.Fatalf("legacy check err = %q, want %q", got, want)
	}
	if got := errUnknownColumn("x", "where clause"); got.code != 1054 || got.Error() != "Unknown column 'x' in 'where clause'" {
		t.Fatalf("constructor = %#v", got)
	}
	if got := unknownColumnInClause(errUnknownColumn("y", ""), "on clause"); got.Error() != "Unknown column 'y' in 'on clause'" {
		t.Fatalf("clause wrap = %q", got.Error())
	}
	other := sqlFailure{code: 1064, state: "42000", message: "syntax error"}
	if got := unknownColumnInClause(other, "where clause"); got != error(other) {
		t.Fatalf("non-1054 wrap changed err = %v", got)
	}
	claused := errUnknownColumn("z", "field list")
	if got := unknownColumnInClause(claused, "where clause"); got.Error() != "Unknown column 'z' in 'field list'" {
		t.Fatalf("existing clause overwritten = %q", got.Error())
	}
	unquoted := sqlFailure{code: 1054, state: "42S22", message: "unknown column without quotes"}
	if got := unknownColumnInClause(unquoted, "where clause"); got != error(unquoted) {
		t.Fatalf("unquoted wrap changed err = %v", got)
	}
}

func TestUnknownColumnConstructorAndUsingClause(t *testing.T) {
	if got := errUnknownColumn("a", ""); got.Error() != "Unknown column 'a'" {
		t.Fatalf("bare constructor = %q", got.Error())
	}
	if got := errUnknownColumn("b", "where clause"); got.Error() != "Unknown column 'b' in 'where clause'" {
		t.Fatalf("claused constructor = %q", got.Error())
	}
	executor := ddlExecutorForTest(t)
	for _, statement := range []string{
		"CREATE TABLE ua (id INT PRIMARY KEY, region INT)",
		"CREATE TABLE ub (id INT PRIMARY KEY)",
	} {
		if _, err := executeStatement(executor, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	source := &relationalSource{
		tables:  []relationalTableSource{{alias: "ua"}},
		columns: []relationColumn{{name: "id"}},
	}
	right := relationalTableSource{alias: "ub", columns: []relationColumn{{name: "id"}}}
	err := source.appendTable(right, []string{"region"})
	if got, want := errString(err), "Unknown column 'region' in 'USING clause'"; got != want {
		t.Fatalf("using err = %q, want %q", got, want)
	}
	if index, err := resolveRelationColumnMatch("id", []int{2}); err != nil || index != 2 {
		t.Fatalf("single match = %d, %v", index, err)
	}
	_, err = resolveRelationColumnMatch("id", []int{0, 1})
	if !isFailureCode(err, 1052) {
		t.Fatalf("ambiguous err = %v, want 1052", err)
	}
}

func TestUnknownColumnClauseCoverageRemainder(t *testing.T) {
	cases := []struct{ sql, want string }{
		{"SELECT label FROM items GROUP BY nosuch", "Unknown column 'nosuch' in 'group statement'"},
		{"SELECT label, COUNT(*) FROM items GROUP BY label HAVING nosuch > 1", "Unknown column 'nosuch' in 'having clause'"},
		{"SELECT label FROM items ORDER BY nosuch", "Unknown column 'nosuch' in 'order clause'"},
		{"INSERT INTO items (nosuch) VALUES (1)", "Unknown column 'nosuch' in 'field list'"},
		{"UPDATE items SET nosuch = 1 WHERE id = 7", "Unknown column 'nosuch' in 'field list'"},
		{"INSERT INTO items (id, label) VALUES (7, 'x') ON DUPLICATE KEY UPDATE label = VALUES(nosuch)", "Unknown column 'nosuch' in 'field list'"},
	}
	for _, tc := range cases {
		executor := newPointLookupTestExecutor(t)
		_, err := executeStatement(executor, tc.sql)
		if !isFailureCode(err, 1054) {
			t.Fatalf("%s: err = %v, want 1054", tc.sql, err)
		}
		if got := err.Error(); got != tc.want {
			t.Fatalf("%s: err = %q, want %q", tc.sql, got, tc.want)
		}
	}
}

func TestUnknownColumnLegacySeams(t *testing.T) {
	indexes := map[string]int{catalog.Key("id"): 0}
	if _, err := parseUpsertAssignments("nosuch = 1", indexes); errString(err) != "Unknown column 'nosuch' in 'field list'" {
		t.Fatalf("upsert assignment err = %v", err)
	}
	if _, _, err := upsertValuesReference("VALUES(nosuch)", indexes); errString(err) != "Unknown column 'nosuch' in 'field list'" {
		t.Fatalf("values ref err = %v", err)
	}
	table := catalog.Table{Columns: []string{"id"}}
	if _, err := rowMatcherAtOffset("nosuch = 1", table, indexes, 0); errString(err) != "Unknown column 'nosuch' in 'where clause'" {
		t.Fatalf("row matcher err = %v", err)
	}
	if _, _, err := projectedColumns(table, "nosuch", indexes); errString(err) != "Unknown column 'nosuch' in 'field list'" {
		t.Fatalf("projected columns err = %v", err)
	}
	view := informationSchemaView{columns: []informationSchemaColumn{{name: "x"}}}
	if _, err := informationSchemaColumnIndex(view, "nosuch"); errString(err) != "Unknown column 'nosuch' in 'field list'" {
		t.Fatalf("information schema err = %v", err)
	}
	if _, err := setOrderColumn("nosuch", []string{"a"}); errString(err) != "Unknown column 'nosuch' in 'order clause'" {
		t.Fatalf("order column err = %v", err)
	}
	if _, err := setOrderColumn("9", []string{"a"}); errString(err) != "Unknown column '9' in 'order clause'" {
		t.Fatalf("order ordinal err = %v", err)
	}
}

func TestGroupedHavingOnDeterminedColumnReturnsRows(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	result, err := executeStatement(executor, "SELECT label FROM items GROUP BY label HAVING label = 'grace'")
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(result.rows) != 1 || result.rows[0][0] != "grace" {
		t.Fatalf("rows = %v, want [[grace]]", result.rows)
	}
}

func TestUnknownColumnErrorIndexesAreZero(t *testing.T) {
	if index, err := setOrderColumn("nosuch", []string{"a"}); index != 0 || err == nil {
		t.Fatalf("order column index = %d err = %v", index, err)
	}
	if index, err := setOrderColumn("9", []string{"a"}); index != 0 || err == nil {
		t.Fatalf("order ordinal index = %d err = %v", index, err)
	}
	indexes := map[string]int{catalog.Key("id"): 0}
	if index, ok, err := upsertValuesReference("VALUES(nosuch)", indexes); index != 0 || ok || err == nil {
		t.Fatalf("values ref index = %d ok = %v err = %v", index, ok, err)
	}
	view := informationSchemaView{columns: []informationSchemaColumn{{name: "x"}}}
	if index, err := informationSchemaColumnIndex(view, "nosuch"); index != 0 || err == nil {
		t.Fatalf("information schema index = %d err = %v", index, err)
	}
	projections := []relationalProjection{{}}
	_, ordinal, err := relationalOrderOrdinal("9", relationalOrder{}, projections)
	if !ordinal || errString(err) != "Unknown column '9' in 'order clause'" {
		t.Fatalf("order ordinal ok = %v err = %v", ordinal, err)
	}
}

func TestGroupedIdentifierValueReturnsResolvedValue(t *testing.T) {
	columns := []relationColumn{{table: "items", name: "label", typeName: "VARCHAR"}}
	plan := &relationalSelectPlan{source: relationalSource{columns: columns}}
	determined := map[string]bool{relationTableInstanceKey(columns[0]): true}
	value, err := plan.groupedIdentifierValue("label", determined)
	if err != nil {
		t.Fatalf("grouped identifier: %v", err)
	}
	if value.kind != valueString {
		t.Fatalf("grouped identifier kind = %v, want string", value.kind)
	}
}
