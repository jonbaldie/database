package mysql

import (
	"fmt"
	"testing"

	"github.com/jonbaldie/database/internal/catalog"
	"github.com/jonbaldie/database/internal/queryexplanation"
)

func TestLiveExplanationDoesNotDisablePointLookup(t *testing.T) {
	store, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	server, err := NewWithConfig("127.0.0.1:0", Config{Catalog: store, Version: "0.1.0", TimeZone: "UTC"})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { _ = server.Listener.Close() })

	executor := &textStatementExecutor{session: newTestSession(server, testSessionOptions{database: "app", connectionID: 7})}
	for _, query := range []string{
		"CREATE DATABASE app",
		"USE app",
		"CREATE TABLE items (id INT PRIMARY KEY, label VARCHAR(32) NOT NULL)",
		"INSERT INTO items VALUES (7, 'grace')",
	} {
		if _, err := executeStatement(executor, query); err != nil {
			t.Fatalf("setup %q: %v", query, err)
		}
	}

	relations := &relationExecutor{session: executor.session}
	plan, err := parseRelationalSelect(relations, "SELECT id, label FROM items WHERE id = 7")
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	recorder, finish := server.explanations.begin(executor.session.connectionID, &queryexplanation.Document{}, executor.session)
	defer finish()
	plan.runtime = newSelectRuntimeBinding(recorder, plan)
	result, ok, err := tryRelationalPointLookup(plan)
	if err != nil {
		t.Fatalf("point lookup error: %v", err)
	}
	if !ok {
		t.Fatal("expected point lookup during live explanation")
	}
	defer result.close()
	if len(result.rows) != 1 || result.rows[0][0] != "7" || result.rows[0][1] != "grace" {
		t.Fatalf("point lookup rows = %#v", result.rows)
	}
}

func newPointLookupTestExecutor(t *testing.T) *textStatementExecutor {
	t.Helper()
	store, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	server, err := NewWithConfig("127.0.0.1:0", Config{Catalog: store, Version: "0.1.0", TimeZone: "UTC"})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { _ = server.Listener.Close() })
	executor := &textStatementExecutor{session: newTestSession(server, testSessionOptions{database: "app", connectionID: 7})}
	for _, query := range []string{
		"CREATE DATABASE app",
		"USE app",
		"CREATE TABLE items (id INT PRIMARY KEY, code VARCHAR(8) NOT NULL UNIQUE, label VARCHAR(32) NOT NULL)",
		"INSERT INTO items VALUES (7, 'g', 'grace'), (9, 'a', 'ada')",
	} {
		if _, err := executeStatement(executor, query); err != nil {
			t.Fatalf("setup %q: %v", query, err)
		}
	}
	return executor
}

func pointLookupQueryRows(t *testing.T, executor *textStatementExecutor, query string) [][]string {
	t.Helper()
	result, err := executeStatement(executor, query)
	if err != nil {
		t.Fatalf("%q: %v", query, err)
	}
	result, err = materializeQueryResult(result)
	if err != nil {
		t.Fatalf("materialize %q: %v", query, err)
	}
	return result.rows
}

func TestPointLookupSeesTransactionStagedRows(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	for _, query := range []string{
		"BEGIN",
		"INSERT INTO items VALUES (8, 'h', 'hopper')",
		"DELETE FROM items WHERE id = 7",
		"UPDATE items SET label = 'lovelace' WHERE id = 9",
	} {
		if _, err := executeStatement(executor, query); err != nil {
			t.Fatalf("%q: %v", query, err)
		}
	}
	for _, check := range []struct {
		query string
		want  string
	}{
		{"SELECT id, label FROM items WHERE id = 8", "[[8 hopper]]"},
		{"SELECT id, label FROM items WHERE code = 'h'", "[[8 hopper]]"},
		{"SELECT id, label FROM items WHERE id = 7", "[]"},
		{"SELECT id, label FROM items WHERE code = 'g'", "[]"},
		{"SELECT id, label FROM items WHERE id = 9", "[[9 lovelace]]"},
		{"SELECT id, label FROM items WHERE code = 'a'", "[[9 lovelace]]"},
	} {
		if got := fmt.Sprint(pointLookupQueryRows(t, executor, check.query)); got != check.want {
			t.Errorf("in transaction %q = %s, want %s", check.query, got, check.want)
		}
	}
	if _, err := executeStatement(executor, "ROLLBACK"); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := fmt.Sprint(pointLookupQueryRows(t, executor, "SELECT id, label FROM items WHERE id = 7")); got != "[[7 grace]]" {
		t.Errorf("after rollback id = 7 = %s", got)
	}
}

func TestRuntimeMetricsDoNotChangePointLookupRows(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	for _, query := range []string{"BEGIN", "DELETE FROM items WHERE id = 7"} {
		if _, err := executeStatement(executor, query); err != nil {
			t.Fatalf("%q: %v", query, err)
		}
	}
	lookup := func(recorder *queryexplanation.RuntimeMetrics) string {
		relations := &relationExecutor{session: executor.session, recorder: recorder}
		plan, err := parseRelationalSelect(relations, "SELECT id, label FROM items WHERE id = 7")
		if err != nil {
			t.Fatalf("plan: %v", err)
		}
		result, err := executeRelationalSelectPlan(plan, false)
		if err != nil {
			t.Fatalf("execute: %v", err)
		}
		return fmt.Sprint(result.rows)
	}
	without := lookup(nil)
	with := lookup(&queryexplanation.RuntimeMetrics{})
	if without != with || without != "[]" {
		t.Fatalf("rows without metrics = %s, with metrics = %s, want []", without, with)
	}
}

func TestPlanPointLookupRequiresSimpleIndexedEquality(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	relations := &relationExecutor{session: executor.session}
	plan := func(query string) *relationalSelectPlan {
		t.Helper()
		plan, err := parseRelationalSelect(relations, query)
		if err != nil {
			t.Fatalf("plan %q: %v", query, err)
		}
		return plan
	}
	lookup, ok := planPointLookup(plan("SELECT id, label FROM items WHERE id = 7"))
	if !ok || lookup.index != "PRIMARY" || lookup.column != "id" || lookup.value != "7" {
		t.Fatalf("primary lookup = %#v, %v", lookup, ok)
	}
	lookup, ok = planPointLookup(plan("SELECT id FROM items WHERE code = 'g'"))
	if !ok || lookup.column != "code" || lookup.value != "g" || lookup.index == "" || lookup.index == "PRIMARY" {
		t.Fatalf("unique lookup = %#v, %v", lookup, ok)
	}
	for _, query := range []string{
		"SELECT id FROM items WHERE id > 7",
		"SELECT id FROM items WHERE label = 'grace'",
		"SELECT id FROM items WHERE id = 7 AND label = 'grace'",
	} {
		if _, ok := planPointLookup(plan(query)); ok {
			t.Fatalf("%q planned a point lookup", query)
		}
	}
}

func TestPlanPointLookupRejectsIneligiblePlans(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	relations := &relationExecutor{session: executor.session}
	parse := func() *relationalSelectPlan {
		t.Helper()
		plan, err := parseRelationalSelect(relations, "SELECT id, label FROM items WHERE id = 7")
		if err != nil {
			t.Fatal(err)
		}
		return plan
	}
	if _, ok := planPointLookup(nil); ok {
		t.Fatal("nil plan planned a point lookup")
	}
	cases := []struct {
		name   string
		mutate func(plan *relationalSelectPlan)
	}{
		{"nil session", func(plan *relationalSelectPlan) { plan.session = nil }},
		{"join", func(plan *relationalSelectPlan) { plan.source.joins = []relationalJoin{{}} }},
		{"locking read", func(plan *relationalSelectPlan) { plan.source.locking = &lockingRead{} }},
		{"aggregate", func(plan *relationalSelectPlan) { plan.aggregation.having = "COUNT(*) > 0" }},
		{"distinct", func(plan *relationalSelectPlan) { plan.distinct = true }},
		{"order by", func(plan *relationalSelectPlan) { plan.order = []relationalOrder{{}} }},
		{"no tables", func(plan *relationalSelectPlan) { plan.source.tables = nil }},
	}
	for _, test := range cases {
		plan := parse()
		test.mutate(plan)
		if pointLookupEligible(plan) {
			t.Fatalf("%s: plan is eligible", test.name)
		}
		if _, ok := planPointLookup(plan); ok {
			t.Fatalf("%s: planned a point lookup", test.name)
		}
	}
	plan := parse()
	store := plan.session.server.config.Catalog
	plan.session.server.config.Catalog = nil
	defer func() { plan.session.server.config.Catalog = store }()
	if pointLookupEligible(plan) {
		t.Fatal("missing catalog: plan is eligible")
	}
}

func TestTryPointLookupFallsBackWhenProjectionFails(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	relations := &relationExecutor{session: executor.session}
	plan, err := parseRelationalSelect(relations, "SELECT id, label FROM items WHERE id = 7")
	if err != nil {
		t.Fatal(err)
	}
	plan.where = func(relationRow) (exprValue, error) {
		return exprValue{}, fmt.Errorf("predicate unavailable")
	}
	rows, ok := tryPointLookup(plan)
	if ok || rows != nil {
		t.Fatalf("tryPointLookup = %#v, %v, want a fallback", rows, ok)
	}
}

func TestUniqueKeyName(t *testing.T) {
	table := catalog.Table{
		Constraints: []catalog.Constraint{
			{Type: catalog.ConstraintTypeUnique, Columns: []string{"other"}, Name: "uq_other"},
			{Type: catalog.ConstraintTypeUnique, Columns: []string{"code", "other"}, Name: "uq_pair"},
			{Type: catalog.ConstraintTypeUnique, Columns: []string{"code"}, Name: "uq_code"},
		},
		Indexes: []catalog.Index{{Unique: true, Name: "ix_code", Parts: []catalog.IndexPart{{Column: "code"}}}},
	}
	if got := uniqueKeyName(table, "code"); got != "uq_code" {
		t.Fatalf("constraint name = %q, want uq_code", got)
	}
	table.Constraints = nil
	if got := uniqueKeyName(table, "code"); got != "ix_code" {
		t.Fatalf("index name = %q, want ix_code", got)
	}
	table.Indexes = []catalog.Index{{Unique: false, Name: "ix_plain", Parts: []catalog.IndexPart{{Column: "code"}}}}
	if got := uniqueKeyName(table, "code"); got != "code" {
		t.Fatalf("fallback name = %q, want code", got)
	}
}

func TestActiveExplanationBeginGuards(t *testing.T) {
	var nilRegistry *activeExplanationRegistry
	if recorder, finish := nilRegistry.begin(1, &queryexplanation.Document{}, nil); recorder != nil || finish == nil {
		t.Fatal("nil registry returned a recorder")
	} else {
		finish()
	}
	registry := newActiveExplanationRegistry()
	for _, test := range []struct {
		name         string
		connectionID uint32
		plan         *queryexplanation.Document
	}{
		{"zero connection", 0, &queryexplanation.Document{}},
		{"nil plan", 1, nil},
	} {
		recorder, finish := registry.begin(test.connectionID, test.plan, nil)
		if recorder != nil {
			t.Fatalf("%s returned a recorder", test.name)
		}
		finish()
	}
	recorder, finish := registry.begin(9, &queryexplanation.Document{}, nil)
	if recorder == nil {
		t.Fatal("valid begin returned no recorder")
	}
	finish()
	if _, ok := registry.snapshot(9); ok {
		t.Fatal("finish left the explanation registered")
	}
}

func TestTryPointLookupRecordsLookupAndPipeline(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	relations := &relationExecutor{session: executor.session}
	plan, err := parseRelationalSelect(relations, "SELECT id, label FROM items WHERE id = 7")
	if err != nil {
		t.Fatal(err)
	}
	document := plan.explanation("0.1.0", "app", "SELECT id, label FROM items WHERE id = 7")
	recorder, finish := executor.session.server.explanations.begin(7, document, executor.session)
	defer finish()
	plan.runtime = newSelectRuntimeBinding(recorder, plan)
	rows, ok := tryPointLookup(plan)
	if !ok || len(rows) != 1 {
		t.Fatalf("tryPointLookup = %#v, %v", rows, ok)
	}
	snapshot, found := executor.session.server.explanations.snapshot(7)
	if !found {
		t.Fatal("no live explanation snapshot")
	}
	encoded, err := renderExplanation("json", snapshot)
	if err != nil {
		t.Fatal(err)
	}
	operators := issue465Operators(t, encoded.rows[0][0])
	lookup := issue465Kind(operators, "lookup")
	if lookup == nil {
		t.Fatalf("snapshot operators = %#v, want lookup", operators)
	}
	actual := lookup["actual"].(map[string]any)
	storage := actual["storage"].(map[string]any)
	if storage["bytes_read"] != float64(7) {
		t.Fatalf("lookup bytes_read = %#v, want 7 for '7', 'g', 'grace'", storage)
	}
	filter := issue465Kind(operators, "filter")
	if filter == nil {
		t.Fatalf("snapshot operators = %#v, want a filter", operators)
	}
	filterActual := filter["actual"].(map[string]any)
	if filterActual["invocations"] != float64(1) || filterActual["output_rows"] != float64(1) {
		t.Fatalf("filter actual = %#v, want one matched row", filterActual)
	}
}

func TestTryPointLookupWithNilRuntime(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	relations := &relationExecutor{session: executor.session}
	plan, err := parseRelationalSelect(relations, "SELECT id, label FROM items WHERE id = 7")
	if err != nil {
		t.Fatal(err)
	}
	plan.runtime = nil
	rows, ok := tryPointLookup(plan)
	if !ok || len(rows) != 1 || len(rows[0].values) != 2 || rows[0].values[1] != "grace" {
		t.Fatalf("tryPointLookup = %#v, %v", rows, ok)
	}
}

func TestRecordPreparedExplanationGuards(t *testing.T) {
	executor := issue465Executor(t)
	executor.session.connectionID = 465
	execution := &preparedExecution{session: executor.session}
	if recorder, finish := execution.recordPreparedExplanation(nil); recorder != nil {
		t.Fatal("nil statement returned a recorder")
	} else {
		finish()
	}
	if recorder, finish := (&preparedExecution{}).recordPreparedExplanation(&preparedStatement{query: "SELECT v FROM t WHERE id = ?"}); recorder != nil {
		t.Fatal("sessionless execution returned a recorder")
	} else {
		finish()
	}
	if recorder, finish := execution.recordPreparedExplanation(&preparedStatement{query: "SELECT v FROM t WHERE id = 3", parameters: 1}); recorder != nil {
		t.Fatal("parameter mismatch returned a recorder")
	} else {
		finish()
	}
	if recorder, finish := execution.recordPreparedExplanation(&preparedStatement{query: "SELECT v FROM missing WHERE id = ?", parameters: 1}); recorder != nil {
		t.Fatal("unplannable query returned a recorder")
	} else {
		finish()
	}
	statement := &preparedStatement{query: "SELECT v FROM t WHERE id = ?", parameters: 1}
	recorder, finish := execution.recordPreparedExplanation(statement)
	if recorder == nil {
		t.Fatal("valid prepared statement returned no recorder")
	}
	finish()
	recorder, finish = execution.recordPreparedExplanation(statement)
	if recorder == nil {
		t.Fatal("cached prepared explanation returned no recorder")
	}
	finish()
}
