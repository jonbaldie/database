// Package storage owns durable row images and point-lookup indexes for one
// data directory. Schema metadata remains in the catalog package.
package storage

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// ErrDuplicateKey indicates that an insert or update violates a primary or unique key constraint.
var ErrDuplicateKey = errors.New("duplicate key")

// Engine is the durable row store for one initialized data directory.
type Engine struct {
	mu                     sync.RWMutex
	directory              string
	tables                 map[string]*table
	wal                    *os.File
	walGeneration          uint64
	walHeaderSize          int64
	commitsSinceCheckpoint int
	checkpoint             checkpointState
	checkpointHook         func(checkpointPhase) error
	checkpointSyncHook     func() error
	closed                 bool
}

type table struct {
	namespace  string
	name       string
	version    uint64
	columns    []string
	primary    []string
	uniques    [][]string
	rows       [][]string
	primaryIdx map[string]int
	uniqueIdx  map[string]map[string]int
}

var (
	errClosed       = errString("storage engine is closed")
	errDuplicateKey = ErrDuplicateKey
	errMissingTable = errString("table does not exist")
	errMissingRow   = errString("row does not exist")
	errInvalidRow   = errString("row has invalid column count")
	errFinishedTxn  = errString("transaction is finished")
)

type errString string

func (e errString) Error() string { return string(e) }

const (
	walInsert byte = 1
	walUpdate byte = 2
	walClear  byte = 3
	walDelete byte = 4
	walBegin  byte = 5
	walCommit byte = 6
)

// Open loads durable row state from directory, replaying the WAL when present.
func Open(directory string) (*Engine, error) {
	if err := os.MkdirAll(filepath.Join(directory, "rows"), 0o755); err != nil {
		return nil, err
	}
	engine, truncateOffset, needsTruncate, err := loadEngineState(directory)
	if err != nil {
		return nil, err
	}
	file, err := openWALFile(engine.directory, truncateOffset, needsTruncate)
	if err != nil {
		return nil, err
	}
	engine.wal = file
	return engine, nil
}

// Verify validates durable row state in directory without modifying files on disk.
func Verify(directory string) error {
	_, _, _, err := loadEngineState(directory)
	return err
}

func loadEngineState(directory string) (*Engine, int64, bool, error) {
	engine := &Engine{directory: directory, tables: map[string]*table{}}
	if err := engine.loadMeta(); err != nil {
		return nil, 0, false, err
	}
	if err := engine.loadCheckpoints(); err != nil {
		return nil, 0, false, err
	}
	truncateOffset, needsTruncate, err := engine.replayWAL()
	if err != nil {
		return nil, 0, false, err
	}
	return engine, truncateOffset, needsTruncate, nil
}

func (e *Engine) loadCheckpoints() error {
	loaded, err := e.loadGlobalCheckpoint()
	if err != nil || loaded {
		return err
	}
	return e.loadLegacyCheckpoints()
}

func openWALFile(directory string, truncateOffset int64, needsTruncate bool) (*os.File, error) {
	file, err := os.OpenFile(rowsWalPath(directory), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if needsTruncate {
		if err := truncateWALFile(file, truncateOffset); err != nil {
			_ = file.Close()
			return nil, err
		}
	}
	if _, err := file.Seek(0, ioSeekEnd); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func truncateWALFile(file *os.File, size int64) error {
	if err := file.Truncate(size); err != nil {
		return err
	}
	return file.Sync()
}

// Close releases the WAL file handle.
func (e *Engine) Close() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	if e.wal == nil {
		return nil
	}
	err := e.wal.Close()
	e.wal = nil
	return err
}

func tableKey(namespace, name string) string {
	return namespace + "\x00" + name
}

func rowsWalPath(directory string) string {
	return filepath.Join(rowsWalDirectory(directory), "wal.log")
}

func rowsWalDirectory(directory string) string { return filepath.Join(directory, "rows") }

func rowsMetaPath(directory string) string {
	return filepath.Join(directory, "rows", "tables.meta")
}

func rowsCheckpointPath(directory, namespace, name string) string {
	return filepath.Join(directory, "rows", namespace+"."+name+".chk")
}

func rowsGlobalCheckpointPath(directory string) string {
	return filepath.Join(directory, "rows", "checkpoint.dat")
}

const ioSeekEnd = 2
