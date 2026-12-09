package storage_test

import (
	"testing"

	"github.com/jonbaldie/database/internal/storage"
)

func TestRowKeyUniqueIndexSurvivesDeleteAndReopen(t *testing.T) {
	directory := t.TempDir()
	engine, err := storage.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.EnsureTable("app", "items", []string{"id", "code", "val"}, []string{"id"}, [][]string{{"code"}}); err != nil {
		t.Fatal(err)
	}
	txn, err := engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range [][]string{{"1", "a", "x"}, {"2", "b", "y"}, {"3", "c", "z"}} {
		if err := txn.Insert("app", "items", row); err != nil {
			t.Fatal(err)
		}
	}
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}

	txn, err = engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := txn.DeletePrimary("app", "items", "1"); err != nil {
		t.Fatal(err)
	}
	if err := txn.Insert("app", "items", []string{"4", "a", "w"}); err != nil {
		t.Fatalf("insert freed unique code a: %v", err)
	}
	if err := txn.Insert("app", "items", []string{"5", "c", "dup"}); err == nil {
		t.Fatal("insert duplicate unique code c after delete succeeded")
	}
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}
	row, found := engine.LookupUnique("app", "items", "code", "c")
	if !found || len(row) != 3 || row[0] != "3" {
		t.Fatalf("unique lookup c = %#v found=%t, want row id 3", row, found)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}

	engine, err = storage.Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	txn, err = engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := txn.Insert("app", "items", []string{"6", "c", "dup"}); err == nil {
		t.Fatal("insert duplicate unique code c after reopen succeeded")
	}
	if err := txn.Insert("app", "items", []string{"7", "d", "ok"}); err != nil {
		t.Fatalf("insert fresh unique code d after reopen: %v", err)
	}
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestRowKeyRebuildOnSchemaChange(t *testing.T) {
	engine, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	if err := engine.EnsureTable("app", "items", []string{"id", "code"}, []string{"id"}, [][]string{{"code"}}); err != nil {
		t.Fatal(err)
	}
	txn, err := engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := txn.Insert("app", "items", []string{"1", "a"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := engine.EnsureTable("app", "items", []string{"id", "code", "val"}, []string{"id"}, [][]string{{"code"}}); err != nil {
		t.Fatal(err)
	}
	row, found := engine.LookupUnique("app", "items", "code", "a")
	if !found || len(row) == 0 || row[0] != "1" {
		t.Fatalf("unique lookup a after schema change = %#v found=%t, want row id 1", row, found)
	}
	txn, err = engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := txn.Insert("app", "items", []string{"2", "a", "dup"}); err == nil {
		t.Fatal("insert duplicate unique code a after schema change succeeded")
	}
	if err := txn.Insert("app", "items", []string{"2", "b", "ok"}); err != nil {
		t.Fatalf("insert fresh unique code b after schema change: %v", err)
	}
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestRowKeyOverlayForgetOnDeleteWithinTransaction(t *testing.T) {
	engine, err := storage.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer engine.Close()
	if err := engine.EnsureTable("app", "items", []string{"id", "code"}, []string{"id"}, [][]string{{"code"}}); err != nil {
		t.Fatal(err)
	}
	txn, err := engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := txn.Insert("app", "items", []string{"1", "e"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}

	txn, err = engine.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := txn.DeletePrimary("app", "items", "1"); err != nil {
		t.Fatal(err)
	}
	if err := txn.Insert("app", "items", []string{"1", "f"}); err != nil {
		t.Fatal(err)
	}
	if err := txn.DeletePrimary("app", "items", "1"); err != nil {
		t.Fatal(err)
	}
	if err := txn.Insert("app", "items", []string{"2", "f"}); err != nil {
		t.Fatalf("reinsert code f after second delete in same transaction: %v", err)
	}
	if err := txn.Commit(); err != nil {
		t.Fatal(err)
	}
}
