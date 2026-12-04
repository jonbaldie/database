package mysql

import (
	"testing"

	"github.com/jonbaldie/database/internal/catalog"
)

// Issue 461: the empty table-name fallback must use the canonical key.
// A declared name stays as declared. A missing name takes the key.
func TestIssue461ShowColumnFallbackUsesCatalogKey(t *testing.T) {
	executor := ddlExecutorForTest(t)
	seedSQL(t, executor, "CREATE TABLE `straße` (id INT)")

	lookup := catalogExecutor{executor.session}
	// A declared name stays as declared.
	_, table, err := lookup.resolveShowTableParts([]string{"app", "STRASSE"}, "")
	if err != nil {
		t.Fatalf("resolve declared: %v", err)
	}
	if table.Name != "straße" {
		t.Fatalf("declared name = %q, want straße", table.Name)
	}

	// An old catalog shape may hold an empty name.
	if err := executor.server.config.Catalog.ApplyDurable(func(definition catalog.Definition) (catalog.Definition, error) {
		namespace := definition.Namespaces[catalog.Key("app")]
		stored := namespace.Tables[catalog.Key("straße")]
		stored.Name = ""
		namespace.Tables[catalog.Key("straße")] = stored
		definition.Namespaces[catalog.Key("app")] = namespace
		return definition, nil
	}); err != nil {
		t.Fatalf("clear name: %v", err)
	}

	// The fallback takes the canonical key, not ToLower.
	_, table, err = lookup.resolveShowTableParts([]string{"app", "STRAßE"}, "")
	if err != nil {
		t.Fatalf("resolve empty: %v", err)
	}
	if want := catalog.Key("STRAßE"); table.Name != want {
		t.Fatalf("fallback name = %q, want %q", table.Name, want)
	}
	if table.Name == "straße" {
		t.Fatalf("fallback name = %q, want canonical %q", table.Name, catalog.Key("STRAßE"))
	}
}

// The view name `proceßlist` names the `processlist` view.
func TestIssue461InformationSchemaViewAcceptsCanonicalSpelling(t *testing.T) {
	view, found := findInformationSchemaView("proceßlist")
	if !found || view.name != "processlist" {
		t.Fatalf("view = %#v found = %v, want processlist", view, found)
	}
	executor := ddlExecutorForTest(t)
	result, err := executeStatement(executor, "SELECT USER FROM information_schema.`proceßlist`")
	if err != nil {
		t.Fatalf("select from proceßlist: %v", err)
	}
	if len(result.columns) != 1 || result.columns[0] != "USER" {
		t.Fatalf("proceßlist columns = %#v, want USER", result.columns)
	}
}

// Table and namespace lists order by the canonical key.
func TestIssue461SortOrderFollowsCatalogKey(t *testing.T) {
	namespace := catalog.Namespace{Name: "app", Tables: map[string]catalog.Table{
		catalog.Key("z"):   {Name: "z", Columns: []string{"id"}},
		catalog.Key("ß"):   {Name: "ß", Columns: []string{"id"}},
		catalog.Key("app"): {Name: "app", Columns: []string{"id"}},
	}}
	sorted := sortedTables(namespace)
	if len(sorted) != 3 || sorted[0].Name != "app" || sorted[1].Name != "ß" || sorted[2].Name != "z" {
		t.Fatalf("sorted tables = %#v, want app ß z", sorted)
	}

	definition := catalog.Definition{Namespaces: map[string]catalog.Namespace{
		catalog.Key("z"):   {Name: "z", Tables: map[string]catalog.Table{}},
		catalog.Key("ß"):   {Name: "ß", Tables: map[string]catalog.Table{}},
		catalog.Key("app"): {Name: "app", Tables: map[string]catalog.Table{}},
	}, Accounts: map[string]catalog.Account{}}
	sortedNamespacesResult := sortedNamespaces(definition)
	if len(sortedNamespacesResult) != 3 || sortedNamespacesResult[0].Name != "app" || sortedNamespacesResult[1].Name != "ß" || sortedNamespacesResult[2].Name != "z" {
		t.Fatalf("sorted namespaces = %#v, want app ß z", sortedNamespacesResult)
	}
}

// The read-only namespace stays closed for grants.
func TestIssue461InformationSchemaGrantsStayClosed(t *testing.T) {
	for _, name := range []string{"information_schema", "INFORMATION_SCHEMA", "Information_Schema"} {
		if privilege, namespace := writeGrant(name); privilege != "" || namespace != "" {
			t.Fatalf("writeGrant(%q) = %q %q, want empty", name, privilege, namespace)
		}
		if privilege, namespace := schemaGrant(name); privilege != "" || namespace != "" {
			t.Fatalf("schemaGrant(%q) = %q %q, want empty", name, privilege, namespace)
		}
		if privilege, namespace := readGrant(name); privilege != "" || namespace != "" {
			t.Fatalf("readGrant(%q) = %q %q, want empty", name, privilege, namespace)
		}
	}
	if privilege, namespace := writeGrant("app"); privilege != "DATA_WRITE" || namespace != "app" {
		t.Fatalf("writeGrant(app) = %q %q, want DATA_WRITE app", privilege, namespace)
	}
}

// The legacy information_schema parser uses the same view rule.
func TestIssue461InformationSchemaViewParser(t *testing.T) {
	for source, want := range map[string]string{
		"information_schema.schemata":   "schemata",
		"information_schema.TABLES":     "tables",
		"information_schema.proceßlist": "processlist",
	} {
		view, err := informationSchemaViewFor(source)
		if err != nil || view.name != want {
			t.Fatalf("view for %q = %#v %v, want %s", source, view, err, want)
		}
	}
	for _, source := range []string{
		"information_schema",
		"foo.schemata",
		"information_schema.not_a_view",
		"information_schema.",
		"information_schema.schemata ",
	} {
		if _, err := informationSchemaViewFor(source); err == nil {
			t.Fatalf("view for %q = nil error, want error", source)
		}
	}
}

// The table-name helper keeps the two information_schema shapes apart.
func TestIssue461InformationSchemaTableName(t *testing.T) {
	executor := ddlExecutorForTest(t)
	information := &relationExecutor{session: executor.session}
	app := &relationExecutor{session: executor.session}

	information.session.database = "information_schema"
	if name, ok := informationSchemaTableName(information, []string{"schemata"}); !ok || name != "schemata" {
		t.Fatalf("len one in information_schema = %q %v, want schemata true", name, ok)
	}
	if name, ok := informationSchemaTableName(information, []string{"foo", "bar"}); ok || name != "" {
		t.Fatalf("len two in information_schema = %q %v, want false", name, ok)
	}
	app.session.database = "app"
	if name, ok := informationSchemaTableName(app, []string{"schemata"}); ok || name != "" {
		t.Fatalf("len one in app = %q %v, want false", name, ok)
	}
	if name, ok := informationSchemaTableName(app, []string{"information_schema", "schemata"}); !ok || name != "schemata" {
		t.Fatalf("len two qualified = %q %v, want schemata true", name, ok)
	}
	if name, ok := informationSchemaTableName(app, []string{"foo", "schemata"}); ok || name != "" {
		t.Fatalf("len two foreign = %q %v, want false", name, ok)
	}
	if name, ok := informationSchemaTableName(app, []string{"information_schema"}); ok || name != "" {
		t.Fatalf("len one bare information_schema = %q %v, want false", name, ok)
	}
	if name, ok := informationSchemaTableName(nil, []string{"schemata"}); ok || name != "" {
		t.Fatalf("len one nil session = %q %v, want false", name, ok)
	}
}

// An empty namespace stays empty for grants.
func TestIssue461EmptyGrantNamespace(t *testing.T) {
	if privilege, namespace := writeGrant(""); privilege != "" || namespace != "" {
		t.Fatalf("writeGrant empty = %q %q, want empty", privilege, namespace)
	}
	if privilege, namespace := schemaGrant(""); privilege != "" || namespace != "" {
		t.Fatalf("schemaGrant empty = %q %q, want empty", privilege, namespace)
	}
	if privilege, namespace := readGrant(""); privilege != "" || namespace != "" {
		t.Fatalf("readGrant empty = %q %q, want empty", privilege, namespace)
	}
}

// SHOW DATABASES must keep canonical order, not byte order.
func TestIssue461ShowDatabasesFollowsCatalogKey(t *testing.T) {
	executor := ddlExecutorForTest(t)
	seedSQL(t, executor, "CREATE DATABASE `z`", "CREATE DATABASE `ß`")
	result, err := executeStatement(executor, "SHOW DATABASES")
	if err != nil {
		t.Fatalf("show databases: %v", err)
	}
	index := map[string]int{}
	for i, row := range result.rows {
		index[row[0]] = i
	}
	if _, ok := index["ß"]; !ok {
		t.Fatalf("rows = %#v, want ß present", result.rows)
	}
	if _, ok := index["z"]; !ok {
		t.Fatalf("rows = %#v, want z present", result.rows)
	}
	if index["ß"] > index["z"] {
		t.Fatalf("rows = %#v, want ß before z", result.rows)
	}
}
