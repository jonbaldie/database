package mysql

import "testing"

func TestPointLookupHonoursLimitAndOffset(t *testing.T) {
	executor := newPointLookupTestExecutor(t)
	cases := []struct {
		query string
		rows  int
	}{
		{"SELECT label FROM items WHERE id = 7 LIMIT 0", 0},
		{"SELECT label FROM items WHERE id = 7 LIMIT 1 OFFSET 1", 0},
		{"SELECT label FROM items WHERE id = 7 LIMIT 1", 1},
		{"SELECT label FROM items WHERE id = 7", 1},
	}
	for _, tc := range cases {
		result, err := executeStatement(executor, tc.query)
		if err != nil {
			t.Fatalf("%q: %v", tc.query, err)
		}
		if len(result.rows) != tc.rows {
			t.Fatalf("%q rows = %d, want %d", tc.query, len(result.rows), tc.rows)
		}
	}
}
