package catalog

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestIssue649VerifyValidatesCatalogAndStorageReadOnly(t *testing.T) {
	directory := t.TempDir()
	store, err := Open(directory)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.ApplyDurable(func(definition Definition) (Definition, error) {
		definition.Namespaces["app"] = Namespace{
			Name: "app",
			Tables: map[string]Table{
				"items": {Name: "items", Columns: []string{"id"}},
			},
		}
		return definition, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.rows.Close(); err != nil {
		t.Fatal(err)
	}

	if err := Verify(directory); err != nil {
		t.Fatalf("Verify valid directory = %v, want nil", err)
	}

	corruptCatalogDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(corruptCatalogDir, "catalog.json"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Verify(corruptCatalogDir); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Verify damaged catalog = %v, want ErrCorrupt", err)
	}

	if err := os.WriteFile(filepath.Join(directory, "rows", "tables.meta"), []byte("broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Verify(directory); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Verify damaged storage = %v, want ErrCorrupt", err)
	}
}
