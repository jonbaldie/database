package catalog

import (
	"errors"
	"testing"
)

func TestCommitWriteBatchRefusesStaleBase(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	store.mu.Lock()
	base := cloneDefinition(store.definition)
	baseRevision := store.revision
	store.mu.Unlock()
	staged := cloneDefinition(base)
	staged.Accounts["stagedacct"] = Account{Name: "stagedacct", PasswordHash: "hash"}

	if err := store.CreateAccount(Account{Name: "keeper", PasswordHash: "hash"}); err != nil {
		t.Fatalf("create keeper: %v", err)
	}
	err = store.commitWriteBatch(base, staged, baseRevision)
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("stale publish err = %v, want ErrRevisionConflict", err)
	}
	if _, found := store.Account("keeper"); !found {
		t.Fatal("keeper account lost to stale publish")
	}
	if _, found := store.Account("stagedacct"); found {
		t.Fatal("staged account published over a moved base")
	}
}
