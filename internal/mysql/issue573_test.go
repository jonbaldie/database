package mysql

import "testing"

func TestNumericEqualityKeyCanonicalForms(t *testing.T) {
	cases := []struct {
		value exprValue
		want  string
	}{
		{intValue(1), "1"},
		{exprValue{kind: valueUint, u: 1}, "1"},
		{decimalValueOf(mustDecimalForTest("1.00")), "1"},
		{decimalValueOf(mustDecimalForTest("-0.00")), "0"},
		{decimalValueOf(mustDecimalForTest("-2.50")), "-2.5"},
		{decimalValueOf(mustDecimalForTest("0.500")), "0.5"},
		{intValue(-7), "-7"},
		{intValue(19), "19"},
		{exprValue{kind: valueUint, u: 29}, "29"},
	}
	for _, tc := range cases {
		got, ok := numericEqualityKey(tc.value)
		if !ok || got != tc.want {
			t.Fatalf("numericEqualityKey(%s) = %q, %t; want %q", tc.value.render(), got, ok, tc.want)
		}
	}
	if _, ok := numericEqualityKey(exprValue{kind: valueString, s: "1"}); ok {
		t.Fatal("string value took the numeric key path")
	}
	if got := canonicalDecimalText("001.2300"); got != "1.23" {
		t.Fatalf("canonicalDecimalText = %q, want 1.23", got)
	}
	if got := canonicalDecimalText("-2.50"); got != "-2.5" {
		t.Fatalf("canonicalDecimalText negative = %q, want -2.5", got)
	}
	if got := canonicalDecimalText("0.500"); got != "0.5" {
		t.Fatalf("canonicalDecimalText fraction = %q, want 0.5", got)
	}
	if got := canonicalDecimalText("-0.00"); got != "0" {
		t.Fatalf("canonicalDecimalText negative zero = %q, want 0", got)
	}
	if got := canonicalDecimalText("+004"); got != "4" {
		t.Fatalf("canonicalDecimalText plus = %q, want 4", got)
	}
	if got, ok := numericTextEqualityKey(valueDecimal, "2.500"); !ok || got != "2.5" {
		t.Fatalf("numericTextEqualityKey = %q, %t; want 2.5", got, ok)
	}
	if _, ok := numericTextEqualityKey(valueString, "2.5"); ok {
		t.Fatal("string kind took the numeric text key path")
	}
}

func mustDecimalForTest(text string) decimalValue {
	value, ok := parseDecimalText(text)
	if !ok {
		panic(text)
	}
	return value
}

func TestDistinctValueKeyNumericCanonicalForms(t *testing.T) {
	decimalRow := relationalResultRow{values: []string{"1.00"}, projections: []exprValue{{kind: valueDecimal}}}
	intRow := relationalResultRow{values: []string{"1"}, projections: []exprValue{{kind: valueInt}}}
	if got := distinctValueKey(decimalRow, 0, "1.00", nil, nil); got != "1" {
		t.Fatalf("decimal distinct key = %q, want 1", got)
	}
	if got := distinctValueKey(intRow, 0, "1", nil, nil); got != "1" {
		t.Fatalf("int distinct key = %q, want 1", got)
	}
	if got := distinctValueKey(decimalRow, 5, "raw", nil, nil); got != "raw" {
		t.Fatalf("out-of-projection distinct key = %q, want raw", got)
	}
	stringRow := relationalResultRow{values: []string{"1"}, projections: []exprValue{{kind: valueString}}}
	got := distinctValueKey(stringRow, 0, "1", []relationalProjection{{scalar: true}}, nil)
	if want := characterComparisonKey(defaultStringType, "1"); got != want {
		t.Fatalf("string distinct key = %q, want %q", got, want)
	}
}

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

func TestGroupingSeparatesUnequalMixedNumerics(t *testing.T) {
	executor := ddlExecutorForTest(t)
	for _, query := range []string{
		"CREATE TABLE cd2 (id INT PRIMARY KEY, i INT, d DECIMAL(5,2))",
		"INSERT INTO cd2 VALUES (1, NULL, 2.00), (2, 2, NULL), (3, 1, NULL), (4, NULL, 1.00)",
	} {
		if _, err := executeStatement(executor, query); err != nil {
			t.Fatalf("setup %q: %v", query, err)
		}
	}
	result, err := executeStatement(executor, "SELECT COUNT(*) FROM cd2 GROUP BY COALESCE(i, d) ORDER BY 1")
	if err != nil {
		t.Fatalf("group by: %v", err)
	}
	if !equalRows(result.rows, [][]string{{"2"}, {"2"}}) {
		t.Fatalf("group rows = %#v, want [[2] [2]]", result.rows)
	}
}

func TestRelationalHashKeyAgreesOnMixedNumerics(t *testing.T) {
	intOperand := relationOperand{column: 0, isColumn: true, definition: relationColumn{typeName: "INT"}}
	decimalOperand := relationOperand{column: 0, isColumn: true, definition: relationColumn{typeName: "DECIMAL(5,2)"}}
	intKey, ok, err := relationalHashKey(intOperand, characterType{}, relationRow{values: []string{"1"}})
	if err != nil || !ok {
		t.Fatalf("int key: ok=%v err=%v", ok, err)
	}
	decimalKey, ok, err := relationalHashKey(decimalOperand, characterType{}, relationRow{values: []string{"1.00"}})
	if err != nil || !ok {
		t.Fatalf("decimal key: ok=%v err=%v", ok, err)
	}
	if intKey != decimalKey {
		t.Fatalf("hash keys differ: int=%q decimal=%q, want equal for equal numerics", intKey, decimalKey)
	}
	twoKey, _, err := relationalHashKey(decimalOperand, characterType{}, relationRow{values: []string{"2.00"}})
	if err != nil {
		t.Fatalf("two key: %v", err)
	}
	if intKey == twoKey {
		t.Fatal("hash keys for 1 and 2.00 must differ")
	}
	if _, allowed := hashJoinComparison(intOperand, decimalOperand); !allowed {
		t.Fatal("hash join must accept INT and DECIMAL operands")
	}
	varcharOperand := relationOperand{column: 0, isColumn: true, definition: relationColumn{typeName: "VARCHAR(10)"}}
	if _, allowed := hashJoinComparison(intOperand, varcharOperand); allowed {
		t.Fatal("hash join must decline INT against VARCHAR")
	}
	doubleOperand := relationOperand{column: 0, isColumn: true, definition: relationColumn{typeName: "DOUBLE"}}
	if _, allowed := hashJoinComparison(intOperand, doubleOperand); allowed {
		t.Fatal("hash join must decline INT against DOUBLE")
	}
}

func TestMixedNumericJoinMatchesEqualValues(t *testing.T) {
	executor := ddlExecutorForTest(t)
	for _, statement := range []string{
		"CREATE TABLE ja (i INT)",
		"CREATE TABLE jb (d DECIMAL(5,2))",
		"INSERT INTO ja VALUES (1), (2)",
		"INSERT INTO jb VALUES (1.00), (3.00)",
	} {
		if _, err := executeStatement(executor, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	result, err := executeStatement(executor, "SELECT ja.i FROM ja JOIN jb ON ja.i = jb.d")
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if !equalRows(result.rows, [][]string{{"1"}}) {
		t.Fatalf("join rows = %#v, want [[1]]", result.rows)
	}
}

func TestMixedNumericOrderingAndSetOperationsAgree(t *testing.T) {
	executor := ddlExecutorForTest(t)
	for _, statement := range []string{
		"CREATE TABLE mo (id INT PRIMARY KEY, i INT, d DECIMAL(5,2))",
		"INSERT INTO mo VALUES (1, 10, NULL), (2, NULL, 2.00), (3, 1, NULL), (4, NULL, 1.00)",
	} {
		if _, err := executeStatement(executor, statement); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	result, err := executeStatement(executor, "SELECT COALESCE(i, d) FROM mo ORDER BY 1")
	if err != nil {
		t.Fatalf("order by: %v", err)
	}
	wantOrder := [][]string{{"1"}, {"1.00"}, {"2.00"}, {"10"}}
	if !equalRows(result.rows, wantOrder) {
		t.Fatalf("order rows = %#v, want %#v", result.rows, wantOrder)
	}
	result, err = executeStatement(executor, "SELECT COALESCE(i, d) FROM mo UNION SELECT COALESCE(i, d) FROM mo")
	if err != nil {
		t.Fatalf("union: %v", err)
	}
	if len(result.rows) != 3 {
		t.Fatalf("union rows = %#v, want 3 distinct numeric values", result.rows)
	}
	result, err = executeStatement(executor, "SELECT id, ROW_NUMBER() OVER (ORDER BY COALESCE(i, d)) FROM mo")
	if err != nil {
		t.Fatalf("window: %v", err)
	}
	rankByID := map[string]string{}
	for _, row := range result.rows {
		rankByID[row[0]] = row[1]
	}
	if rankByID["1"] != "4" || rankByID["2"] != "3" {
		t.Fatalf("window ranks = %#v, want id1 rank 4 and id2 rank 3", rankByID)
	}
}
