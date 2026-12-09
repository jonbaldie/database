package catalog

import "github.com/jonbaldie/database/internal/storage"

func sameRowSlice(left, right [][]string) bool {
	if len(left) != len(right) {
		return false
	}
	if len(left) == 0 {
		return true
	}
	return &left[0] == &right[0]
}

func sameRowRef(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	if len(left) == 0 {
		return true
	}
	return &left[0] == &right[0]
}

func columnPositions(table Table, names []string) []int {
	indexes := make([]int, len(names))
	for number, name := range names {
		for index, column := range table.Columns {
			if Key(column) == Key(name) {
				indexes[number] = index
				break
			}
		}
	}
	return indexes
}

func rowKey(row []string, indexes []int) string {
	return storage.RowKey(row, indexes)
}

func rowEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if left[index] != right[index] {
			return false
		}
	}
	return true
}

func (s *Store) syncRowsLocked(previous, next Definition) error {
	prepared, err := s.prepareRowSync(previous, next)
	if err != nil {
		return err
	}
	return prepared.commit()
}
