package blackbox_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/jonbaldie/database/test/blackbox"
)

func TestDroppedInitialAdministratorStaysDropped(t *testing.T) {
	runner := blackbox.Runner{Executable: executable}
	directory := filepath.Join(t.TempDir(), "instance")
	initializeServer(t, runner, directory, "account-admin-secret")

	process, address := startMySQLServer(t, runner, directory)
	admin := newWireClient(t, address, "admin", "account-admin-secret")
	mustQuery(t, admin, "CREATE USER 'ops' IDENTIFIED BY 'ops-password-123'")
	mustQuery(t, admin, "GRANT ACCOUNT_MANAGER ON *.* TO 'ops'")
	_ = admin.close()

	ops := newWireClient(t, address, "ops", "ops-password-123")
	mustQuery(t, ops, "DROP USER 'admin'")
	_ = ops.close()
	_ = process.Stop()
	_ = process.Wait()

	process, address = startMySQLServer(t, runner, directory)
	defer func() { _ = process.Stop(); _ = process.Wait() }()

	if err := tryLogin(address, "admin", "account-admin-secret"); err == nil {
		t.Fatal("dropped initial administrator logged in after restart")
	} else if !strings.Contains(err.Error(), "access denied") && !strings.Contains(err.Error(), "Error 1045") {
		t.Fatalf("unexpected error for dropped admin login: %v", err)
	}

	opsAfter := newWireClient(t, address, "ops", "ops-password-123")
	defer opsAfter.close()
	mustQuery(t, opsAfter, "SELECT 1")
}

func tryLogin(address, username, password string) error {
	cfg := driver.NewConfig()
	cfg.User, cfg.Passwd = username, password
	cfg.Net, cfg.Addr = "tcp", address
	cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 5*time.Second, 5*time.Second, 5*time.Second
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		return err
	}
	defer db.Close()
	return db.Ping()
}
