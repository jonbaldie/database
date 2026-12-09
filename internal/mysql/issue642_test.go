package mysql

import (
	"errors"
	"reflect"
	"testing"
)

func TestIssue642MatchScalarWhereWrapsAmbiguity(t *testing.T) {
	outer := &outerRelationScope{
		columns: []relationColumn{
			{name: "id", typeName: "INT", index: 0},
			{name: "id", typeName: "INT", index: 1},
		},
		row: relationRow{values: []string{"1", "1"}},
	}

	matched, err := matchScalarWhere(nil, "id = 1", "issue642", outer)
	if matched {
		t.Fatal("matchScalarWhere matched an ambiguous predicate")
	}
	assertIssue642SQLFailure(t, err, 1052, "23000", "Column 'id' in where clause is ambiguous")
}

func TestIssue642CompileRelationOperandLocalColumn(t *testing.T) {
	columns := []relationColumn{
		{name: "label", typeName: "VARCHAR(20)", index: 17},
		{qualifier: "items", name: "id", typeName: "INT", index: 23},
	}

	got, err := compileRelationOperandContext("id", columns, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := relationOperand{
		column:     1,
		isColumn:   true,
		raw:        "id",
		definition: columns[1],
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("operand = %#v, want %#v", got, want)
	}
}

func TestIssue642CompileRelationOperandOuterColumn(t *testing.T) {
	outer := &outerRelationScope{
		columns: []relationColumn{{name: "outer_id", typeName: "INT", index: 0}},
		row:     relationRow{values: []string{"7"}},
	}

	got, err := compileRelationOperandContext("outer_id", nil, nil, outer, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := relationOperand{raw: "outer_id", value: intValue(7), bound: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("operand = %#v, want %#v", got, want)
	}
}

func TestIssue642CompileRelationOperandAmbiguousInput(t *testing.T) {
	columns := []relationColumn{
		{name: "id", typeName: "INT", index: 0},
		{name: "id", typeName: "INT", index: 1},
	}

	got, err := compileRelationOperandContext("id", columns, nil, nil, nil)
	if !reflect.DeepEqual(got, relationOperand{}) {
		t.Fatalf("operand = %#v, want zero relationOperand", got)
	}
	ambiguous, ok := err.(ambiguousPredicateColumn)
	if !ok || string(ambiguous) != "id" {
		t.Fatalf("error = %#v, want ambiguous column 'id'", err)
	}
	if err.Error() != "ambiguous column 'id'" {
		t.Fatalf("error message = %q, want %q", err.Error(), "ambiguous column 'id'")
	}
}

func TestIssue642CompileRelationOperandAmbiguousCast(t *testing.T) {
	columns := []relationColumn{
		{name: "cast", typeName: "INT", index: 0},
		{name: "cast", typeName: "INT", index: 1},
	}

	got, err := compileRelationOperandContext("cast", columns, nil, nil, nil)
	if !reflect.DeepEqual(got, relationOperand{}) {
		t.Fatalf("operand = %#v, want zero relationOperand", got)
	}
	ambiguous, ok := err.(ambiguousPredicateColumn)
	if !ok || string(ambiguous) != "cast" {
		t.Fatalf("error = %#v, want ambiguous column 'cast'", err)
	}
}

func TestIssue642RelationOperandValueComputedOuterScope(t *testing.T) {
	columns := []relationColumn{{name: "local_value", typeName: "INT", index: 11}}
	outer := &outerRelationScope{
		columns: []relationColumn{{name: "outer_value", typeName: "INT", index: 0}},
		row:     relationRow{values: []string{"7"}},
	}

	got, err := compileRelationOperandContext("local_value + outer_value", columns, nil, outer, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := relationOperand{
		computed: true,
		raw:      "local_value + outer_value",
		columns:  columns,
		outer:    outer,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("operand = %#v, want %#v", got, want)
	}

	value, err := relationOperandValue(got, relationRow{values: []string{"3"}})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(value, intValue(10)) {
		t.Fatalf("computed value = %#v, want %#v", value, intValue(10))
	}
}

func TestIssue642LookupPredicateColumnParentScope(t *testing.T) {
	parent := &outerRelationScope{
		columns: []relationColumn{{name: "parent_id", typeName: "INT", index: 0}},
		row:     relationRow{values: []string{"7"}},
	}
	local := &outerRelationScope{parent: parent}

	scope, index, err := lookupPredicateColumn("parent_id", local)
	if err != nil {
		t.Fatal(err)
	}
	if scope != parent {
		t.Fatalf("scope = %p, want parent scope %p", scope, parent)
	}
	if index != 0 {
		t.Fatalf("index = %d, want 0", index)
	}
}

func TestIssue642LookupPredicateColumnAmbiguousAndUnknown(t *testing.T) {
	ambiguousScope := &outerRelationScope{
		columns: []relationColumn{
			{name: "id", typeName: "INT", index: 0},
			{name: "id", typeName: "INT", index: 1},
		},
	}
	local := &outerRelationScope{parent: ambiguousScope}

	scope, index, err := lookupPredicateColumn("id", local)
	if scope != nil {
		t.Fatalf("ambiguous scope = %p, want nil", scope)
	}
	if index != 0 {
		t.Fatalf("ambiguous index = %d, want 0", index)
	}
	ambiguous, ok := err.(ambiguousPredicateColumn)
	if !ok || string(ambiguous) != "id" {
		t.Fatalf("ambiguous error = %#v, want ambiguous column 'id'", err)
	}

	scope, index, err = lookupPredicateColumn("missing", &outerRelationScope{})
	if scope != nil {
		t.Fatalf("unknown scope = %p, want nil", scope)
	}
	if index != 0 {
		t.Fatalf("unknown index = %d, want 0", index)
	}
	assertIssue642SQLFailure(t, err, 1054, "42S22", "Unknown column 'missing'")
}

func TestIssue642LookupPredicateColumnPreservesOuterUnsupportedError(t *testing.T) {
	parent := &outerRelationScope{}
	local := &outerRelationScope{parent: parent}

	scope, index, err := lookupPredicateColumn("a.b.c", local)
	if scope != nil {
		t.Fatalf("scope = %p, want nil", scope)
	}
	if index != 0 {
		t.Fatalf("index = %d, want 0", index)
	}
	assertIssue642SQLFailure(t, err, 1064, "42000", "unsupported expression")
}

func TestIssue642ResolveRelationColumnMatchDuplicate(t *testing.T) {
	index, err := resolveRelationColumnMatch("id", []int{2, 5})
	if index != 0 {
		t.Fatalf("index = %d, want 0", index)
	}
	assertIssue642SQLFailure(t, err, 1052, "23000", "Column 'id' in field list is ambiguous")
}

func TestIssue642PredicateAmbiguityPassesThroughNonAmbiguousError(t *testing.T) {
	original := errors.New("original non-ambiguous error")
	if got := predicateAmbiguityInClause(original, "where clause"); got != original {
		t.Fatalf("error = %#v, want original error", got)
	}
}

func TestIssue642CompileShowWhereDuplicateNames(t *testing.T) {
	predicate, err := compileShowWhere(nil, []string{"name", "name"}, []string{"INT", "INT"}, "name = 1")
	if predicate != nil {
		t.Fatal("compileShowWhere returned a predicate for duplicate names")
	}
	assertIssue642SQLFailure(t, err, 1052, "23000", "Column 'name' in where clause is ambiguous")
}

func assertIssue642SQLFailure(t *testing.T, err error, code uint16, state, message string) {
	t.Helper()
	failure, ok := err.(sqlFailure)
	if !ok {
		t.Fatalf("error = %T(%v), want sqlFailure", err, err)
	}
	if failure.code != code || failure.state != state || failure.message != message {
		t.Fatalf("sqlFailure = %#v, want code=%d state=%q message=%q", failure, code, state, message)
	}
}
