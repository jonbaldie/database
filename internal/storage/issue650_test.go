package storage

import (
	"os"
	"path/filepath"
	"testing"
)

func setupIssue650Engine(t *testing.T, directory string, withPriorCheckpoint bool) *Engine {
	t.Helper()
	engine := openCheckpointTestEngine(t, directory)
	if err := engine.EnsureTable("app", "keep", []string{"id"}, []string{"id"}, nil); err != nil {
		t.Fatal(err)
	}
	insertCheckpointTestRow(t, engine, 1)
	txn, err := engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := txn.Insert("app", "keep", []string{"k1"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}
	if withPriorCheckpoint {
		if err := engine.Checkpoint(); err != nil {
			t.Fatal(err)
		}
		insertCheckpointTestRow(t, engine, 2)
	}
	return engine
}

func assertIssue650Recovery(t *testing.T, directory string, wantTable bool, wantItems int) {
	t.Helper()
	reopened, err := Open(directory)
	if err != nil {
		t.Fatalf("Open failed after recovery: %v", err)
	}
	defer reopened.Close()
	row, ok := reopened.LookupPrimary("app", "keep", "k1")
	if !ok || row[0] != "k1" {
		t.Fatalf("unrelated table row lost after recovery: (%v, %v)", row, ok)
	}
	rows, found := reopened.SnapshotRows("app", "items")
	if found != wantTable || len(rows) != wantItems {
		t.Fatalf("items snapshot = (found=%t, len=%d), want (found=%t, len=%d)", found, len(rows), wantTable, wantItems)
	}
}

func assertIssue650StoppedAfterFailure(t *testing.T, engine *Engine, pending *Transaction) {
	t.Helper()
	if _, err := engine.Begin(); err != errClosed {
		t.Fatalf("Begin after publication failure = %v, want %v", err, errClosed)
	}
	if err := pending.Commit(); err != errClosed {
		t.Fatalf("pending Commit after publication failure = %v, want %v", err, errClosed)
	}
}

func runIssue650PhaseCase(t *testing.T, withPriorCheckpoint bool, phase checkpointPhase) {
	directory := t.TempDir()
	engine := setupIssue650Engine(t, directory, withPriorCheckpoint)
	pending, err := engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := pending.Insert("app", "keep", []string{"k2"}); err != nil {
		t.Fatal(err)
	}

	stopped := false
	engine.checkpointHook = func(current checkpointPhase) error {
		if current != phase {
			return nil
		}
		stopped = true
		return errString("simulated crash during drop table")
	}
	if err := engine.DropTable("app", "items"); err == nil {
		t.Fatalf("DropTable succeeded despite crash hook at %q", phase)
	}
	if !stopped {
		t.Fatalf("DropTable did not reach checkpoint phase %q", phase)
	}
	if phase == checkpointTempSynced {
		row, ok := engine.LookupPrimary("app", "items", "1")
		if !ok || row[0] != "1" {
			t.Fatalf("pre-publication failure lost in-memory row: (%v, %v)", row, ok)
		}
		engine.checkpointHook = nil
		if err := engine.Close(); err != nil {
			t.Fatal(err)
		}
		wantItems := 1
		if withPriorCheckpoint {
			wantItems = 2
		}
		assertIssue650Recovery(t, directory, true, wantItems)
		return
	}
	assertIssue650StoppedAfterFailure(t, engine, pending)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	assertIssue650Recovery(t, directory, true, 0)
}

func TestIssue650DropTableCrashRecoveryAtEveryCheckpointPhase(t *testing.T) {
	phases := []checkpointPhase{
		checkpointTempSynced,
		checkpointPublished,
		checkpointWALSynced,
		checkpointWALRotated,
	}
	for _, withPriorCheckpoint := range []bool{false, true} {
		prefix := "wal_only"
		if withPriorCheckpoint {
			prefix = "with_checkpoint"
		}
		for _, phase := range phases {
			t.Run(prefix+"/"+string(phase), func(t *testing.T) {
				runIssue650PhaseCase(t, withPriorCheckpoint, phase)
			})
		}
	}
}

func TestIssue650DropTableDirectorySyncFailureStopsWritesAndRecovers(t *testing.T) {
	directory := t.TempDir()
	engine := setupIssue650Engine(t, directory, true)
	pending, err := engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := pending.Insert("app", "keep", []string{"k2"}); err != nil {
		t.Fatal(err)
	}
	engine.checkpointSyncHook = func() error {
		return errString("simulated directory sync failure after checkpoint rename")
	}
	if err := engine.DropTable("app", "items"); err == nil {
		t.Fatal("DropTable succeeded despite checkpoint directory sync failure")
	}
	assertIssue650StoppedAfterFailure(t, engine, pending)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	assertIssue650Recovery(t, directory, true, 0)
}

func TestIssue650DropTableMetadataFailureStopsDivergentWritesAndRecovers(t *testing.T) {
	directory := t.TempDir()
	engine := setupIssue650Engine(t, directory, true)
	pending, err := engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := pending.Insert("app", "keep", []string{"k2"}); err != nil {
		t.Fatal(err)
	}

	metaTmp := rowsMetaPath(directory) + ".tmp"
	if err := os.Mkdir(metaTmp, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := engine.DropTable("app", "items"); err == nil {
		t.Fatal("DropTable succeeded despite unwritable tables.meta.tmp")
	}
	assertIssue650StoppedAfterFailure(t, engine, pending)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(metaTmp); err != nil {
		t.Fatal(err)
	}
	assertIssue650Recovery(t, directory, true, 0)
}

func TestIssue650DropTableLegacyCleanupFailureStopsWritesAndNormalDropRemovesLegacyFile(t *testing.T) {
	directory := t.TempDir()
	engine := setupIssue650Engine(t, directory, false)
	engine.checkpointHook = func(current checkpointPhase) error {
		if current == checkpointTempSynced {
			return errString("transient pre-publication failure")
		}
		return nil
	}
	if err := engine.DropTable("app", "items"); err == nil {
		t.Fatal("expected pre-publication failure")
	}
	if row, ok := engine.LookupPrimary("app", "items", "1"); !ok || row[0] != "1" {
		t.Fatalf("row missing after pre-publication failure: (%v, %v)", row, ok)
	}
	engine.checkpointHook = nil

	legacyPath := rowsCheckpointPath(directory, "app", "items")
	if err := os.Mkdir(legacyPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacyPath, "blocker"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	pending, err := engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.DropTable("app", "items"); err == nil {
		t.Fatal("expected legacy checkpoint removal failure")
	}
	assertIssue650StoppedAfterFailure(t, engine, pending)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	assertIssue650Recovery(t, directory, false, 0)
	if err := os.RemoveAll(legacyPath); err != nil {
		t.Fatal(err)
	}

	cleanDir := t.TempDir()
	cleanEngine := setupIssue650Engine(t, cleanDir, false)
	cleanLegacy := rowsCheckpointPath(cleanDir, "app", "items")
	if err := os.WriteFile(cleanLegacy, []byte("legacy"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cleanEngine.DropTable("app", "items"); err != nil {
		t.Fatalf("DropTable with legacy checkpoint file: %v", err)
	}
	if _, err := os.Stat(cleanLegacy); !os.IsNotExist(err) {
		t.Fatalf("legacy checkpoint file still exists after DropTable: %v", err)
	}
	if err := cleanEngine.Close(); err != nil {
		t.Fatal(err)
	}
	assertIssue650Recovery(t, cleanDir, false, 0)
}
