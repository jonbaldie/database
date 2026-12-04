package mysql

import (
	"strings"
	"testing"

	"github.com/jonbaldie/database/internal/catalog"
)

// Direct fillAutoIncrementValue checks: the generated value is only
// observable from the return value for explicit rows, because the reported
// insert ID comes from autoIncrementState.firstGenerated.
func TestIssue448MutationFillReturns(t *testing.T) {
	plain := catalog.Table{
		Name:        "plain",
		Columns:     []string{"id", "code"},
		ColumnTypes: []string{"INT", "VARCHAR(8)"},
	}
	row := []string{"7", "'a'"}
	state, generated, err := fillAutoIncrementValue(plain, row, autoIncrementState{next: 3}, 1)
	if err != nil || generated != 0 || state.next != 3 {
		t.Fatalf("plain fill = (%+v, %d, %v), want next 3, generated 0, no error", state, generated, err)
	}
	if row[0] != "7" {
		t.Fatalf("plain row = %v, want unchanged", row)
	}

	auto := issue448AutoTableForMutation()
	for _, tc := range []struct {
		name      string
		value     string
		wantNext  uint64
		wantGen   uint64
		wantFirst uint64
		wantRow   string
	}{
		{"explicit positive advances without generating", "10", 11, 0, 0, "10"},
		{"explicit zero does not advance", "0", 1, 0, 0, "0"},
		{"explicit negative does not advance", "-5", 1, 0, 0, "-5"},
	} {
		row := []string{tc.value, "'x'"}
		var err error
		state, generated, err = fillAutoIncrementValue(auto, row, autoIncrementState{next: 1}, 1)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if generated != tc.wantGen || state.next != tc.wantNext || state.firstGenerated != tc.wantFirst || row[0] != tc.wantRow {
			t.Fatalf("%s: generated=%d next=%d first=%d row=%v, want gen %d next %d first %d row %s",
				tc.name, generated, state.next, state.firstGenerated, row, tc.wantGen, tc.wantNext, tc.wantFirst, tc.wantRow)
		}
	}

	// First generation records; second keeps the first.
	row = []string{storedSQLNullValue, "'a'"}
	state, generated, err = fillAutoIncrementValue(auto, row, autoIncrementState{next: 1}, 1)
	if err != nil || generated != 1 || state.next != 2 || state.firstGenerated != 1 || row[0] != "1" {
		t.Fatalf("first generate = (%+v, %d, %v, %v), want gen 1 next 2 first 1 row 1", state, generated, row, err)
	}
	row = []string{storedSQLNullValue, "'b'"}
	state, generated, err = fillAutoIncrementValue(auto, row, state, 2)
	if err != nil || generated != 2 || state.next != 3 || state.firstGenerated != 1 || row[0] != "2" {
		t.Fatalf("second generate = (%+v, %d, %v, %v), want gen 2 next 3 first 1 row 2", state, generated, row, err)
	}

	// A pre-existing first value is kept.
	row = []string{storedSQLNullValue, "'c'"}
	state, generated, err = fillAutoIncrementValue(auto, row, autoIncrementState{next: 5, firstGenerated: 3}, 3)
	if err != nil || generated != 5 || state.next != 6 || state.firstGenerated != 3 || row[0] != "5" {
		t.Fatalf("generate with kept first = (%+v, %d, %v, %v), want gen 5 next 6 first 3 row 5", state, generated, row, err)
	}
}

func TestIssue448MutationFillErrors(t *testing.T) {
	auto := issue448AutoTableForMutation()
	// Invalid auto-increment column type: limit lookup must fail and
	// generate nothing.
	bad := auto
	bad.ColumnTypes = []string{"VARCHAR(8)", "VARCHAR(8)"}
	row := []string{storedSQLNullValue, "'a'"}
	state, generated, err := fillAutoIncrementValue(bad, row, autoIncrementState{next: 1}, 1)
	if err == nil || !strings.Contains(err.Error(), "Incorrect column") {
		t.Fatalf("bad type fill err = %v, want Incorrect column", err)
	}
	if generated != 0 || state.next != 1 || state.firstGenerated != 0 {
		t.Fatalf("bad type fill = (%+v, %d), want next 1 gen 0 first 0", state, generated)
	}

	// Each overflow condition alone must overflow.
	limit, err := autoIncrementLimit(auto, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		state autoIncrementState
	}{
		{"exhausted", autoIncrementState{next: 1, exhausted: true}},
		{"zero next", autoIncrementState{next: 0}},
		{"next over limit", autoIncrementState{next: limit + 1}},
	} {
		row = []string{storedSQLNullValue, "'x'"}
		state, generated, err = fillAutoIncrementValue(auto, row, tc.state, 2)
		if err == nil || !strings.Contains(err.Error(), "Failed to read auto-increment") {
			t.Fatalf("%s: err = %v, want Failed to read auto-increment", tc.name, err)
		}
		if generated != 0 || state != tc.state {
			t.Fatalf("%s: (%+v, %d), want unchanged state and gen 0", tc.name, state, generated)
		}
	}

	// Generating the limit itself exhausts the counter; the next value overflows.
	row = []string{storedSQLNullValue, "'a'"}
	state, generated, err = fillAutoIncrementValue(auto, row, autoIncrementState{next: limit}, 1)
	if err != nil || generated != limit || !state.exhausted || state.next != limit || state.firstGenerated != limit || row[0] == storedSQLNullValue {
		t.Fatalf("limit generate = (%+v, %d, %v, %v), want gen limit exhausted", state, generated, row, err)
	}
	row = []string{storedSQLNullValue, "'b'"}
	state, generated, err = fillAutoIncrementValue(auto, row, state, 2)
	if err == nil || generated != 0 {
		t.Fatalf("after limit: (%+v, %d, %v), want overflow gen 0", state, generated, err)
	}
}

func TestIssue448MutationApplyInsertPlan(t *testing.T) {
	auto := issue448AutoTableForMutation()

	// Missing NOT NULL field without default fails before any row is stored.
	strict := auto
	strict.ColumnAttributes = []catalog.ColumnAttribute{{AutoIncrement: true}, {Nullable: false}}
	// Second column is not nullable and has no default.
	plan := insertPlan{table: strict, columns: []int{0}, groups: [][]string{{"NULL"}}}
	if _, count, state, generated, err := applyInsertPlan(plan); err == nil || count != 0 || generated != nil || state != (autoIncrementState{}) {
		t.Fatalf("missing field plan err = %v count %d generated %v state %+v, want error count 0 nil state zero", err, count, generated, state)
	} else if !strings.Contains(err.Error(), "doesn't have a default value") {
		t.Fatalf("missing field err = %v, want default value error", err)
	}

	// Column-count mismatch fails with count 0 and no generated values.
	plan = insertPlan{table: auto, columns: []int{0, 1}, groups: [][]string{{"1"}}}
	if _, count, _, generated, err := applyInsertPlan(plan); err == nil || count != 0 || generated != nil {
		t.Fatalf("count mismatch err = %v count %d generated %v, want error", err, count, generated)
	} else if !strings.Contains(err.Error(), "column count does not match") {
		t.Fatalf("count mismatch err = %v, want column count error", err)
	}

	// Mixed generated and explicit rows: generated slice tracks each row.
	plan = insertPlan{table: auto, columns: []int{0, 1}, groups: [][]string{{"NULL", "'a'"}, {"10", "'b'"}, {"NULL", "'c'"}}}
	rows, count, state, generated, err := applyInsertPlan(plan)
	if err != nil || count != 3 || state.firstGenerated != 1 || state.next != 12 {
		t.Fatalf("mixed plan rows=%v count=%d state=%+v generated=%v err=%v, want count 3 first 1 next 12", rows, count, state, generated, err)
	}
	if len(generated) != 3 || generated[0] != 1 || generated[1] != 0 || generated[2] != 11 {
		t.Fatalf("mixed generated = %v, want [1 0 11]", generated)
	}
	if len(rows) != 3 || rows[0][0] != "1" || rows[1][0] != "10" || rows[2][0] != "11" {
		t.Fatalf("mixed rows = %v, want ids 1,10,11", rows)
	}

	// Stored rows with spare capacity must not be corrupted by append.
	plan = insertPlan{table: auto, columns: []int{0, 1}, groups: [][]string{{"NULL", "'b'"}}}
	backing := make([][]string, 1, 8)
	backing[0] = []string{"1", "'a'"}
	autoWithRows := auto
	autoWithRows.Rows = backing
	plan.table = autoWithRows
	rows2, count2, state2, generated2, err := applyInsertPlan(plan)
	if err != nil || count2 != 1 || len(rows2) != 2 || rows2[1][0] != "1" || state2.firstGenerated != 1 || len(generated2) != 1 || generated2[0] != 1 {
		t.Fatalf("alias plan rows=%v count=%d state=%+v generated=%v err=%v, want second row 1 first 1", rows2, count2, state2, generated2, err)
	}
	if backing[0][1] != "'a'" || len(backing) != 1 {
		t.Fatalf("plan rows aliased backing: %#v", backing)
	}

	// Exhausted counter makes fill fail with count 0 and no generated values.
	exhausted := auto
	exhausted.AutoIncrement = 1
	exhausted.AutoIncrementExhausted = true
	plan = insertPlan{table: exhausted, columns: []int{0, 1}, groups: [][]string{{"NULL", "'x'"}}}
	if _, count, _, generated, err := applyInsertPlan(plan); err == nil || count != 0 || generated != nil {
		t.Fatalf("exhausted plan err = %v count %d generated %v, want overflow error", err, count, generated)
	} else if !strings.Contains(err.Error(), "Failed to read auto-increment") {
		t.Fatalf("exhausted plan err = %v, want Failed to read auto-increment", err)
	}
}

func TestIssue448MutationInsertErrorPaths(t *testing.T) {
	executor := newSeededExecutor(t,
		"CREATE TABLE ids (id INT PRIMARY KEY AUTO_INCREMENT, code VARCHAR(8), n INT)",
	)
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"INSERT INTO ids (code) VALUES ('x') ON DUPLICATE KEY UPDATE", "malformed INSERT"},
		{"INSERT INTO missing (id) VALUES (1)", "table does not exist"},
		{"INSERT INTO ids (missing) VALUES (1)", "unknown or duplicate column"},
		{"INSERT INTO ids (id, code) VALUES (1)", "column count does not match"},
		{"INSERT INTO ids (id, code) VALUES ('bad', 'x')", "Incorrect integer value"},
	} {
		result, err := executeStatement(executor, tc.query)
		if err == nil {
			t.Fatalf("%q returned a result", tc.query)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%q err = %q, want %q", tc.query, err.Error(), tc.want)
		}
		if result != nil && (result.affected != 0 || result.lastInsertID != 0) {
			t.Fatalf("%q result affected=%d id=%d, want 0,0 on error", tc.query, result.affected, result.lastInsertID)
		}
	}

	// Duplicate primary key fails in the catalog commit and reports no ID.
	if _, err := executeStatement(executor, "INSERT INTO ids (id, code) VALUES (1, 'a')"); err != nil {
		t.Fatal(err)
	}
	result, err := executeStatement(executor, "INSERT INTO ids (id, code) VALUES (1, 'b')")
	if err == nil || !strings.Contains(err.Error(), "Duplicate entry") {
		t.Fatalf("duplicate err = %v, want Duplicate entry", err)
	}
	if result != nil && (result.affected != 0 || result.lastInsertID != 0) {
		t.Fatalf("duplicate result affected=%d id=%d, want 0,0", result.affected, result.lastInsertID)
	}
}

func TestIssue448MutationUpsertErrorPaths(t *testing.T) {
	executor := newSeededExecutor(t,
		"CREATE TABLE ids (id INT PRIMARY KEY AUTO_INCREMENT, code VARCHAR(8) UNIQUE, n INT)",
		"INSERT INTO ids (code, n) VALUES ('a', 1)",
	)
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"INSERT INTO missing (code, n) VALUES ('x', 1) ON DUPLICATE KEY UPDATE n = 1", "table does not exist"},
		{"INSERT INTO ids (code, n) VALUES ('b', 'bad') ON DUPLICATE KEY UPDATE n = 1", "Incorrect integer value"},
		{"INSERT INTO ids (code, n) VALUES ('a', 2) ON DUPLICATE KEY UPDATE n = 'bad'", "Incorrect integer value"},
	} {
		result, err := executeStatement(executor, tc.query)
		if err == nil {
			t.Fatalf("%q returned a result", tc.query)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%q err = %q, want %q", tc.query, err.Error(), tc.want)
		}
		if result != nil && (result.affected != 0 || result.lastInsertID != 0) {
			t.Fatalf("%q result affected=%d id=%d, want 0,0 on error", tc.query, result.affected, result.lastInsertID)
		}
	}
}

func TestIssue448MutationReplaceErrorPaths(t *testing.T) {
	executor := newSeededExecutor(t,
		"CREATE TABLE ids (id INT PRIMARY KEY AUTO_INCREMENT, code VARCHAR(8), n INT)",
	)
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"REPLACE INTO missing (id, code) VALUES (1, 'x')", "table does not exist"},
		{"REPLACE INTO ids (missing) VALUES ('x')", "unknown or duplicate column"},
		{"REPLACE INTO ids (code, n) VALUES ('x', 'bad')", "Incorrect integer value"},
		{"REPLACE INTO ids (id, code) VALUES (1)", "column count does not match"},
	} {
		result, err := executeStatement(executor, tc.query)
		if err == nil {
			t.Fatalf("%q returned a result", tc.query)
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%q err = %q, want %q", tc.query, err.Error(), tc.want)
		}
		if result != nil && (result.affected != 0 || result.lastInsertID != 0) {
			t.Fatalf("%q result affected=%d id=%d, want 0,0 on error", tc.query, result.affected, result.lastInsertID)
		}
	}
}

func TestIssue448MutationDirectErrorReturns(t *testing.T) {
	executor := newSeededExecutor(t,
		"CREATE TABLE ids (id INT PRIMARY KEY AUTO_INCREMENT, code VARCHAR(8), n INT)",
		"CREATE TABLE uniq (id INT PRIMARY KEY AUTO_INCREMENT, code VARCHAR(8) UNIQUE, n INT)",
	)
	relations := relationExecutor{session: executor.session}
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"INSERT INTO ids (code) VALUES ('x') ON DUPLICATE KEY UPDATE", "malformed INSERT"},
		{"INSERT INTO missing (id) VALUES (1)", "table does not exist"},
		{"INSERT INTO ids (missing) VALUES (1)", "unknown or duplicate column"},
		{"INSERT INTO ids (id, code) VALUES (1)", "column count does not match"},
		{"INSERT INTO ids (id, code) VALUES ('bad', 'x')", "Incorrect integer value"},
		{"INSERT INTO missing (code, n) VALUES ('x', 1) ON DUPLICATE KEY UPDATE n = 1", "table does not exist"},
		{"INSERT INTO uniq (code, n) VALUES ('b', 'bad') ON DUPLICATE KEY UPDATE n = 1", "Incorrect integer value"},
	} {
		affected, id, err := insertRows(&relations, tc.query)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("insertRows %q err = %v, want %q", tc.query, err, tc.want)
		}
		if affected != 0 || id != 0 {
			t.Fatalf("insertRows %q = (%d, %d), want 0,0 on error", tc.query, affected, id)
		}
	}
	// Duplicate key fails in the catalog commit and reports no ID.
	if _, _, err := insertRows(&relations, "INSERT INTO ids (id, code) VALUES (1, 'a')"); err != nil {
		t.Fatal(err)
	}
	if affected, id, err := insertRows(&relations, "INSERT INTO ids (id, code) VALUES (1, 'b')"); err == nil || affected != 0 || id != 0 {
		t.Fatalf("duplicate insertRows = (%d, %d, %v), want 0,0,Duplicate entry", affected, id, err)
	} else if !strings.Contains(err.Error(), "Duplicate entry") {
		t.Fatalf("duplicate err = %v, want Duplicate entry", err)
	}
	for _, tc := range []struct {
		query string
		want  string
	}{
		{"REPLACE INTO missing (id, code) VALUES (1, 'x')", "table does not exist"},
		{"REPLACE INTO ids (missing) VALUES ('x')", "unknown or duplicate column"},
		{"REPLACE INTO ids (code, n) VALUES ('x', 'bad')", "Incorrect integer value"},
		{"REPLACE INTO ids (id, code) VALUES (1)", "column count does not match"},
	} {
		affected, id, err := replaceRows(&relations, tc.query)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("replaceRows %q err = %v, want %q", tc.query, err, tc.want)
		}
		if affected != 0 || id != 0 {
			t.Fatalf("replaceRows %q = (%d, %d), want 0,0 on error", tc.query, affected, id)
		}
	}
}

func TestIssue448MutationUpsertFiltering(t *testing.T) {
	executor := newSeededExecutor(t,
		"CREATE TABLE ids (id INT PRIMARY KEY AUTO_INCREMENT, code VARCHAR(8) UNIQUE, n INT)",
		"INSERT INTO ids (code, n) VALUES ('a', 1)",
	)
	// Seed row has id 1. First candidate updates it (code 'a' conflicts);
	// second inserts with generated id 2. The report is 3? No: the update
	// candidate allocates 2 but is discarded; the inserted candidate
	// allocates 3. The report must be 3, the first inserted generated ID.
	result, err := executeStatement(executor, "INSERT INTO ids (code, n) VALUES ('a', 2), ('b', 3) ON DUPLICATE KEY UPDATE n = VALUES(n)")
	if err != nil {
		t.Fatal(err)
	}
	if result.affected != 3 || result.lastInsertID != 3 {
		t.Fatalf("mixed upsert affected=%d id=%d, want 3,3", result.affected, result.lastInsertID)
	}

	// Update-only upsert reports 0 even though a value was allocated.
	result, err = executeStatement(executor, "INSERT INTO ids (code, n) VALUES ('a', 9) ON DUPLICATE KEY UPDATE n = VALUES(n)")
	if err != nil {
		t.Fatal(err)
	}
	if result.affected != 2 || result.lastInsertID != 0 {
		t.Fatalf("update-only affected=%d id=%d, want 2,0", result.affected, result.lastInsertID)
	}

	// Two inserted generated rows report the first of them.
	result, err = executeStatement(executor, "INSERT INTO ids (code, n) VALUES ('c', 1), ('d', 1) ON DUPLICATE KEY UPDATE n = VALUES(n)")
	if err != nil {
		t.Fatal(err)
	}
	if result.affected != 2 {
		t.Fatalf("two-insert affected=%d, want 2", result.affected)
	}
	if result.lastInsertID == 0 {
		t.Fatal("two-insert id = 0, want non-zero first generated")
	}
	// Counter after mixed test is 4, update-only allocated 4, so c=5 d=6 first=5.
	if result.lastInsertID != 5 {
		t.Fatalf("two-insert id=%d, want 5", result.lastInsertID)
	}

	// Explicit first insert then generated insert reports the generated one.
	result, err = executeStatement(executor, "INSERT INTO ids (id, code, n) VALUES (20, 'e', 1), (NULL, 'f', 1) ON DUPLICATE KEY UPDATE n = VALUES(n)")
	if err != nil {
		t.Fatal(err)
	}
	if result.affected != 2 || result.lastInsertID != 21 {
		t.Fatalf("explicit then generated affected=%d id=%d, want 2,21", result.affected, result.lastInsertID)
	}
}

func TestIssue448MutationOKPackets(t *testing.T) {
	// Zero-arg auth/ping packet: affected 0, ID 0, status 02 00.
	payload := okPacket()
	want := []byte{0x00, 0x00, 0x00, 0x02, 0x00, 0x00, 0x00}
	if len(payload) != len(want) {
		t.Fatalf("okPacket() = %x, want %x", payload, want)
	}
	for i := range want {
		if payload[i] != want[i] {
			t.Fatalf("okPacket() = %x, want %x", payload, want)
		}
	}
	// One-arg packet carries the affected count and ID 0.
	payload = okPacket(7)
	want = []byte{0x00, 0x07, 0x00, 0x02, 0x00, 0x00, 0x00}
	if len(payload) != len(want) {
		t.Fatalf("okPacket(7) = %x, want %x", payload, want)
	}
	for i := range want {
		if payload[i] != want[i] {
			t.Fatalf("okPacket(7) = %x, want %x", payload, want)
		}
	}
	// Direct packet with large ID and warnings checks status and warning bytes.
	payload = okPacketWithWarnings(1, 251, 3)
	// affected 1, id 251 as 0xfc 0xfb 0x00, status 02 00, warnings 03 00.
	want = []byte{0x00, 0x01, 0xfc, 0xfb, 0x00, 0x02, 0x00, 0x03, 0x00}
	if len(payload) != len(want) {
		t.Fatalf("okPacketWithWarnings = %x, want %x", payload, want)
	}
	for i := range want {
		if payload[i] != want[i] {
			t.Fatalf("okPacketWithWarnings = %x, want %x", payload, want)
		}
	}
}

func issue448AutoTableForMutation() catalog.Table {
	return catalog.Table{
		Name:             "ids",
		Columns:          []string{"id", "code"},
		ColumnTypes:      []string{"INT", "VARCHAR(8)"},
		ColumnAttributes: []catalog.ColumnAttribute{{AutoIncrement: true}, {}},
	}
}
