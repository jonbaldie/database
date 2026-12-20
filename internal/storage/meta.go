package storage

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
)

const metaVersionHeader = "#tables-meta/v2\n"

type persistedTableMeta struct {
	Namespace string     `json:"namespace"`
	Name      string     `json:"name"`
	Columns   []string   `json:"columns"`
	Primary   []string   `json:"primary,omitempty"`
	Uniques   [][]string `json:"uniques,omitempty"`
}

// EnsureTable records schema for a table. It is idempotent and updates shape.
func (e *Engine) EnsureTable(namespace, name string, columns, primary []string, uniques [][]string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errClosed
	}
	key := tableKey(namespace, name)
	if current, ok := e.tables[key]; ok {
		if sameStrings(current.columns, columns) && sameStrings(current.primary, primary) && sameStringMatrix(current.uniques, uniques) {
			return nil
		}
		current.columns = append([]string(nil), columns...)
		current.primary = append([]string(nil), primary...)
		current.uniques = cloneStringMatrix(uniques)
		current.uniqueIdx = map[string]map[string]int{}
		for _, unique := range current.uniques {
			current.uniqueIdx[strings.Join(unique, "\x00")] = map[string]int{}
		}
		rebuildIndexes(current)
		current.version++
		return e.persistMetaLocked()
	}
	created := newTable(namespace, name, columns, primary, uniques)
	e.tables[key] = created
	return e.persistMetaLocked()
}

func rebuildIndexes(current *table) {
	current.primaryIdx = map[string]int{}
	for _, unique := range current.uniques {
		current.uniqueIdx[strings.Join(unique, "\x00")] = map[string]int{}
	}
	for index, row := range current.rows {
		if len(row) < len(current.columns) {
			padded := make([]string, len(current.columns))
			copy(padded, row)
			current.rows[index] = padded
			row = padded
		}
		if len(current.primary) > 0 {
			current.primaryIdx[current.primaryKey(row)] = index
		}
		for _, unique := range current.uniques {
			indexKey := strings.Join(unique, "\x00")
			indexes := current.columnIndexes(unique)
			if uniqueKeyNullable(row, indexes) {
				continue
			}
			current.uniqueIdx[indexKey][RowKey(row, current.columnIndexes(unique))] = index
		}
	}
}

func newTable(namespace, name string, columns, primary []string, uniques [][]string) *table {
	uniqueIdx := map[string]map[string]int{}
	for _, unique := range uniques {
		uniqueIdx[strings.Join(unique, "\x00")] = map[string]int{}
	}
	return &table{
		namespace:  namespace,
		name:       name,
		columns:    append([]string(nil), columns...),
		primary:    append([]string(nil), primary...),
		uniques:    cloneStringMatrix(uniques),
		primaryIdx: map[string]int{},
		uniqueIdx:  uniqueIdx,
	}
}

func (e *Engine) persistMetaLocked() error {
	payload, err := encodeTableMeta(e.tables)
	if err != nil {
		return err
	}
	temporary := rowsMetaPath(e.directory) + ".tmp"
	file, err := os.OpenFile(temporary, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(payload)
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(temporary, rowsMetaPath(e.directory)); err != nil {
		return err
	}
	return syncRowsDirectory(e.directory)
}

func encodeTableMeta(tables map[string]*table) ([]byte, error) {
	keys := make([]string, 0, len(tables))
	for key := range tables {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	records := make([]persistedTableMeta, 0, len(keys))
	for _, key := range keys {
		current := tables[key]
		records = append(records, persistedTableMeta{
			Namespace: current.namespace,
			Name:      current.name,
			Columns:   current.columns,
			Primary:   current.primary,
			Uniques:   current.uniques,
		})
	}
	encoded, err := json.Marshal(records)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(metaVersionHeader)+len(encoded)+1)
	out = append(out, metaVersionHeader...)
	out = append(out, encoded...)
	return append(out, '\n'), nil
}

func (e *Engine) loadMeta() error {
	content, err := os.ReadFile(rowsMetaPath(e.directory))
	if errorsIsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	text := string(content)
	if strings.HasPrefix(text, metaVersionHeader) {
		return e.loadJSONMeta(content[len(metaVersionHeader):])
	}
	return e.loadLegacyMeta(text)
}

func (e *Engine) loadJSONMeta(data []byte) error {
	var records []persistedTableMeta
	if err := json.Unmarshal(data, &records); err != nil {
		return fmt.Errorf("invalid table meta: %w", err)
	}
	for _, record := range records {
		created := newTable(record.Namespace, record.Name, record.Columns, record.Primary, record.Uniques)
		e.tables[tableKey(record.Namespace, record.Name)] = created
	}
	return nil
}

func (e *Engine) loadLegacyMeta(text string) error {
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) < 4 {
			return fmt.Errorf("invalid table meta line")
		}
		uniques := [][]string{}
		if len(parts) > 4 && parts[4] != "" {
			for _, group := range strings.Split(parts[4], ";") {
				uniques = append(uniques, splitCSV(group))
			}
		}
		created := newTable(parts[0], parts[1], splitCSV(parts[2]), splitCSV(parts[3]), uniques)
		e.tables[tableKey(parts[0], parts[1])] = created
	}
	return nil
}

func (e *Engine) loadLegacyCheckpoints() error {
	for _, current := range e.tables {
		if err := e.loadTableLegacyCheckpoint(current); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) loadTableLegacyCheckpoint(current *table) error {
	file, err := openLegacyCheckpointFile(e.directory, current.namespace, current.name)
	if errorsIsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := loadLegacyCheckpoint(file, current); err != nil {
		_ = file.Close()
		return err
	}
	return file.Close()
}

func openLegacyCheckpointFile(directory, namespace, name string) (*os.File, error) {
	file, err := os.Open(rowsCheckpointPath(directory, namespace, name))
	if !errorsIsNotExist(err) {
		return file, err
	}
	rawPath, ok := legacyRawCheckpointPath(directory, namespace, name)
	if !ok {
		return nil, os.ErrNotExist
	}
	return os.Open(rawPath)
}

func loadLegacyCheckpoint(file *os.File, current *table) error {
	info, err := file.Stat()
	if err != nil {
		return err
	}
	limited := &io.LimitedReader{R: bufio.NewReader(file), N: info.Size()}
	for {
		row, err := readRow(limited)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := current.appendRow(row); err != nil {
			return err
		}
	}
}

func splitCSV(value string) []string {
	if value == "" {
		return nil
	}
	return strings.Split(value, ",")
}

func sameStrings(left, right []string) bool {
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

func sameStringMatrix(left, right [][]string) bool {
	if len(left) != len(right) {
		return false
	}
	for index := range left {
		if !sameStrings(left[index], right[index]) {
			return false
		}
	}
	return true
}

func cloneStringMatrix(values [][]string) [][]string {
	if values == nil {
		return nil
	}
	copy := make([][]string, len(values))
	for index, row := range values {
		copy[index] = append([]string(nil), row...)
	}
	return copy
}

func errorsIsNotExist(err error) bool {
	return err != nil && os.IsNotExist(err)
}

// DropTable removes a table's schema, rows, and indexes from the durable row
// image. It is idempotent, and checkpoints so that historical WAL records for
// the dropped table cannot resurrect it on replay.
func (e *Engine) DropTable(namespace, name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return errClosed
	}
	key := tableKey(namespace, name)
	removed, found := e.tables[key]
	if !found {
		return nil
	}
	position, err := e.wal.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	delete(e.tables, key)
	published, err := e.checkpointWithStatusLocked(position)
	if err != nil {
		if !published {
			e.tables[key] = removed
		} else {
			e.stopAfterPublicationFailure()
		}
		return err
	}
	if err := e.persistMetaLocked(); err != nil {
		e.stopAfterPublicationFailure()
		return err
	}
	if err := removeLegacyCheckpoint(e.directory, namespace, name); err != nil {
		e.stopAfterPublicationFailure()
		return err
	}
	return nil
}

func removeLegacyCheckpoint(directory, namespace, name string) error {
	if err := os.Remove(rowsCheckpointPath(directory, namespace, name)); err != nil && !errorsIsNotExist(err) {
		return err
	}
	if rawPath, ok := legacyRawCheckpointPath(directory, namespace, name); ok {
		if err := os.Remove(rawPath); err != nil && !errorsIsNotExist(err) {
			return err
		}
	}
	return nil
}
