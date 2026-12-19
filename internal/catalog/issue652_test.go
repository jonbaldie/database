package catalog

import (
	"errors"
	"fmt"
	"sync"
	"testing"
)

func openIssue652Store(t *testing.T, directory string) *Store {
	t.Helper()
	store, err := Open(directory)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	if err := store.ApplyDurable(func(definition Definition) (Definition, error) {
		definition.Namespaces["app"] = Namespace{
			Name: "app",
			Tables: map[string]Table{
				"items": {
					Name:        "items",
					Columns:     []string{"id"},
					Constraints: []Constraint{{Name: "PRIMARY", Type: ConstraintTypePrimary, Columns: []string{"id"}}},
				},
			},
		}
		return definition, nil
	}); err != nil {
		t.Fatalf("create table: %v", err)
	}
	return store
}

func closeIssue652Store(t *testing.T, store *Store) {
	t.Helper()
	if store.writes != nil {
		close(store.writes)
	}
	if err := store.rows.Close(); err != nil {
		t.Fatalf("close row engine: %v", err)
	}
}

func TestIssue652ConflictedBatchDoesNotPersistRows(t *testing.T) {
	directory := t.TempDir()
	store := openIssue652Store(t, directory)

	base, baseRevision := store.SnapshotWithRevision()
	staged := cloneDefinition(base)
	table := staged.Namespaces["app"].Tables["items"]
	table.Rows = append(append([][]string(nil), table.Rows...), []string{"1"})
	staged.Namespaces["app"].Tables["items"] = table

	if err := store.CreateAccount(Account{Name: "keeper", PasswordHash: "hash"}); err != nil {
		t.Fatalf("create account: %v", err)
	}

	err := store.commitWriteBatch(base, staged, baseRevision)
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale commitWriteBatch err = %v, want ErrRevisionConflict", err)
	}
	closeIssue652Store(t, store)

	reopened, err := Open(directory)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer reopened.rows.Close()

	if row, found := reopened.LookupPrimary(TableRef{namespace: "app", table: "items"}, "1"); found {
		t.Fatalf("conflicted row resurrected after reopen: %v", row)
	}
	if rows := reopened.Snapshot().Namespaces["app"].Tables["items"].Rows; len(rows) != 0 {
		t.Fatalf("reopened rows = %v, want empty", rows)
	}
}

func TestIssue652ConcurrentMutateAndWriteBatchStayConsistentAcrossReopen(t *testing.T) {
	directory := t.TempDir()
	store := openIssue652Store(t, directory)

	var mu sync.Mutex
	succeeded := map[string]bool{}
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			name := fmt.Sprintf("acct_%d", i)
			if err := store.CreateAccount(Account{Name: name, PasswordHash: "hash"}); err != nil {
				t.Errorf("create account %s: %v", name, err)
				return
			}
		}
	}()

	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 40; i++ {
			id := fmt.Sprintf("row_%d", i)
			err := store.ApplyDurable(func(definition Definition) (Definition, error) {
				table := definition.Namespaces["app"].Tables["items"]
				table.Rows = append(append([][]string(nil), table.Rows...), []string{id})
				definition.Namespaces["app"].Tables["items"] = table
				return definition, nil
			})
			if err == nil {
				mu.Lock()
				succeeded[id] = true
				mu.Unlock()
			} else if !errors.Is(err, ErrRevisionConflict) {
				t.Errorf("unexpected error inserting %s: %v", id, err)
				return
			}
		}
	}()

	wg.Wait()
	closeIssue652Store(t, store)

	reopened, err := Open(directory)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer reopened.rows.Close()

	rows := reopened.Snapshot().Namespaces["app"].Tables["items"].Rows
	if len(rows) != len(succeeded) {
		t.Fatalf("reopened row count = %d, want %d succeeded writes", len(rows), len(succeeded))
	}
	for _, row := range rows {
		if !succeeded[row[0]] {
			t.Fatalf("uncommitted row %q resurrected after reopen", row[0])
		}
	}
}
