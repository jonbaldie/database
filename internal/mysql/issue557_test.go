package mysql

import (
	"testing"

	"github.com/jonbaldie/database/internal/catalog"
)

func TestDecimalTableMetadataCarriesScale(t *testing.T) {
	table := catalog.Table{
		Name:        "amounts",
		Columns:     []string{"amount", "whole", "count"},
		ColumnTypes: []string{"DECIMAL(10,2)", "DECIMAL(10,0)", "INT"},
	}
	metadata := tableMetadata("app", "amounts", table, []int{0, 1, 2})
	want := []byte{2, 0, 0}
	for index, definition := range metadata {
		if definition.decimals != want[index] {
			t.Errorf("column %q decimals = %d, want %d", definition.name, definition.decimals, want[index])
		}
	}
	if metadata[0].typ != mysqlTypeNewDecimal {
		t.Fatalf("amount typ = %d, want NEWDECIMAL %d", metadata[0].typ, mysqlTypeNewDecimal)
	}
}
