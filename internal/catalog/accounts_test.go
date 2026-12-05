package catalog

import (
	"reflect"
	"strings"
	"testing"
)

func TestMigrateInitialAdministratorOnlyWhenCatalogIsEmpty(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}

	migrated, err := store.MigrateInitialAdministrator("admin", "legacy-hash")
	if err != nil || !migrated {
		t.Fatalf("migrate empty catalog: migrated=%t err=%v", migrated, err)
	}
	admin, found := store.Account("admin")
	wantGrants := []Grant{
		{Privilege: "ACCOUNT_MANAGER"},
		{Privilege: "NAMESPACE_MANAGER"},
		{Privilege: "OPERATIONAL_OBSERVATION"},
		{Privilege: "OPERATIONAL_CONTROL"},
	}
	if !found || admin.PasswordHash != "legacy-hash" || !reflect.DeepEqual(admin.Grants, wantGrants) {
		t.Fatalf("migrated administrator = %#v, found=%t", admin, found)
	}

	if err := store.DeleteAccount("admin"); err != nil {
		t.Fatalf("delete migrated administrator: %v", err)
	}
	if err := store.CreateAccount(Account{Name: "ops", PasswordHash: "ops-hash"}); err != nil {
		t.Fatalf("create operator account: %v", err)
	}
	migrated, err = store.MigrateInitialAdministrator("admin", "legacy-hash")
	if err != nil || migrated {
		t.Fatalf("migrate catalog with accounts: migrated=%t err=%v", migrated, err)
	}
	if _, found := store.Account("admin"); found {
		t.Fatal("migration restored a missing administrator beside an existing account")
	}
}

func TestMigrateInitialAdministratorRejectsIncompleteInput(t *testing.T) {
	store, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	for _, test := range []struct{ name, administrator, hash string }{
		{"empty administrator", "", "legacy-hash"},
		{"empty hash", "admin", ""},
		{"both empty", "", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			migrated, err := store.MigrateInitialAdministrator(test.administrator, test.hash)
			if migrated || err == nil || !strings.Contains(err.Error(), "legacy initial administrator is incomplete") {
				t.Fatalf("migrate(%q, %q) = %t, %v; want false + incomplete error", test.administrator, test.hash, migrated, err)
			}
		})
	}
	if accounts := store.Snapshot().Accounts; len(accounts) != 0 {
		t.Fatalf("incomplete migration left accounts: %#v", accounts)
	}
}
