package storage

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func assertIssue648RestoredRow(t *testing.T, reopened *Engine, ns, name, uniqueCol string) {
	t.Helper()
	row, ok := reopened.LookupPrimary(ns, name, "k1")
	if !ok || len(row) != 2 || row[1] != "v1" {
		t.Fatalf("reopened primary lookup = (%v, %v), want [k1 v1]", row, ok)
	}
	uniqueRow, ok := reopened.LookupUnique(ns, name, uniqueCol, "v1")
	if !ok || len(uniqueRow) != 2 || uniqueRow[0] != "k1" {
		t.Fatalf("reopened unique lookup = (%v, %v), want [k1 v1]", uniqueRow, ok)
	}
}

func TestIssue648TablesMetaRoundTripsSpecialCharacters(t *testing.T) {
	directory := t.TempDir()
	engine, err := Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	ns := "ns\twith\nnewline,comma;semi"
	name := "tbl\twith\nnewline/../../\\x"
	cols := []string{"id,1", "val;2\tcol\n"}
	if err := engine.EnsureTable(ns, name, cols, []string{cols[0]}, [][]string{{cols[1]}}); err != nil {
		t.Fatal(err)
	}
	txn, err := engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := txn.Insert(ns, name, []string{"k1", "v1"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := engine.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(directory)
	if err != nil {
		t.Fatalf("Open failed with special characters in tables.meta: %v", err)
	}
	defer reopened.Close()
	assertIssue648RestoredRow(t, reopened, ns, name, cols[1])
}

func TestIssue648LoadsLegacyTablesMetaAndRejectsCorruptV2(t *testing.T) {
	legacyDir := t.TempDir()
	if err := os.MkdirAll(rowsWalDirectory(legacyDir), 0o700); err != nil {
		t.Fatal(err)
	}
	legacyMeta := "app\titems\tid,code\tid\tcode;id\n"
	if err := os.WriteFile(rowsMetaPath(legacyDir), []byte(legacyMeta), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyEngine, err := Open(legacyDir)
	if err != nil {
		t.Fatalf("Open legacy tables.meta failed: %v", err)
	}
	defer legacyEngine.Close()
	if _, ok := legacyEngine.SnapshotRows("app", "items"); !ok {
		t.Fatal("legacy tables.meta table not loaded")
	}

	corruptDir := t.TempDir()
	if err := os.MkdirAll(rowsWalDirectory(corruptDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rowsMetaPath(corruptDir), []byte(metaVersionHeader+"{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if bad, err := Open(corruptDir); err == nil {
		_ = bad.Close()
		t.Fatal("Open succeeded on corrupt v2 tables.meta")
	}
}

func TestIssue648LegacyCheckpointMigrationPreservesRowsAndRemovesOldFile(t *testing.T) {
	directory := t.TempDir()
	engine := openCheckpointTestEngine(t, directory)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	if err := writeRow(&raw, []string{"legacy-row"}); err != nil {
		t.Fatal(err)
	}
	legacyRawFile := filepath.Join(rowsWalDirectory(directory), "app.items.chk")
	if err := os.WriteFile(legacyRawFile, raw.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(directory)
	if err != nil {
		t.Fatalf("Open with legacy raw .chk file failed: %v", err)
	}
	row, ok := reopened.LookupPrimary("app", "items", "legacy-row")
	if !ok || row[0] != "legacy-row" {
		_ = reopened.Close()
		t.Fatalf("legacy raw checkpoint row = (%v, %v), want [legacy-row]", row, ok)
	}
	if err := reopened.DropTable("app", "items"); err != nil {
		_ = reopened.Close()
		t.Fatalf("DropTable with legacy raw .chk file: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(legacyRawFile); !os.IsNotExist(err) {
		t.Fatalf("DropTable left legacy raw checkpoint behind: %v", err)
	}
}

func TestIssue648LegacyCheckpointPathConfinedToRowsDirectory(t *testing.T) {
	root := t.TempDir()
	directory := filepath.Join(root, "data")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	dataCanary := filepath.Join(directory, "canary.chk")
	parentCanary := filepath.Join(root, "canary.chk")
	for _, canary := range []string{dataCanary, parentCanary} {
		if err := os.WriteFile(canary, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	path := rowsCheckpointPath(directory, "scratch", "/../../canary")
	if filepath.Dir(path) != rowsWalDirectory(directory) {
		t.Fatalf("rowsCheckpointPath escaped rows dir: %q", path)
	}
	if _, ok := legacyRawCheckpointPath(directory, "scratch", "/../../canary"); ok {
		t.Fatal("legacyRawCheckpointPath accepted path traversal in table name")
	}
	if _, ok := legacyRawCheckpointPath(directory, "../scratch", "items"); ok {
		t.Fatal("legacyRawCheckpointPath accepted path traversal in namespace")
	}
	if _, ok := legacyRawCheckpointPath(directory, "scratch", `a\b`); ok {
		t.Fatal("legacyRawCheckpointPath accepted backslash")
	}

	// Deterministic sorted meta order across tables.
	records := sortedTableMeta(map[string]*table{
		tableKey("app", "zeta"):  newTable("app", "zeta", []string{"id"}, nil, nil),
		tableKey("app", "alpha"): newTable("app", "alpha", []string{"id"}, nil, nil),
	})
	if len(records) != 2 || records[0].Name != "alpha" || records[1].Name != "zeta" {
		t.Fatalf("sortedTableMeta order = %+v, want [alpha zeta]", records)
	}

	// Non-empty directory blocking raw legacy checkpoint removal must return an error.
	blockedDir := t.TempDir()
	blockedEngine := openCheckpointTestEngine(t, blockedDir)
	rawDir := filepath.Join(rowsWalDirectory(blockedDir), "app.items.chk")
	if err := os.MkdirAll(rawDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rawDir, "keep"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := removeLegacyCheckpoint(blockedDir, "app", "items"); err == nil {
		t.Fatal("removeLegacyCheckpoint succeeded despite non-empty raw checkpoint dir")
	}
	if err := blockedEngine.Close(); err != nil {
		t.Fatal(err)
	}

	// Unreadable legacy checkpoint file must propagate Open error.
	unreadableDir := t.TempDir()
	unreadableEngine := openCheckpointTestEngine(t, unreadableDir)
	if err := unreadableEngine.Close(); err != nil {
		t.Fatal(err)
	}
	unreadablePath := rowsCheckpointPath(unreadableDir, "app", "items")
	if err := os.WriteFile(unreadablePath, []byte("data"), 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(unreadablePath, 0o600) })
	if bad, err := Open(unreadableDir); err == nil {
		_ = bad.Close()
		t.Fatal("Open succeeded on unreadable legacy checkpoint")
	}

	engine, err := Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.EnsureTable("scratch", "/../../canary", []string{"id"}, []string{"id"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := engine.DropTable("scratch", "/../../canary"); err != nil {
		t.Fatal(err)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	for _, canary := range []string{dataCanary, parentCanary} {
		if _, err := os.Stat(canary); err != nil {
			t.Fatalf("DropTable removed canary %q outside rows directory: %v", canary, err)
		}
	}
}
