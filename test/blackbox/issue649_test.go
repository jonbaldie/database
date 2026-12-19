package blackbox_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/jonbaldie/database/test/blackbox"
)

func seedIssue649Instance(t *testing.T, runner blackbox.Runner, directory, secret string) {
	t.Helper()
	initializeServer(t, runner, directory, secret)
	process, address := startMySQLServer(t, runner, directory)
	client := newWireClient(t, address, "admin", secret)
	for _, query := range []string{
		"CREATE DATABASE app",
		"USE app",
		"CREATE TABLE items (id INT PRIMARY KEY, name VARCHAR(32))",
		"INSERT INTO items (id, name) VALUES (1, 'alpha')",
	} {
		mustQuery(t, client, query)
	}
	client.close()
	stopIssue649Server(t, process)
}

func stopIssue649Server(t *testing.T, process *blackbox.Process) {
	t.Helper()
	if err := process.Stop(); err != nil {
		t.Fatal(err)
	}
	if result := process.Wait(); result.ExitCode != 0 {
		t.Fatalf("server stop failed: %#v", result)
	}
}

func appendIssue649Tail(t *testing.T, walPath string, tail []byte) int64 {
	t.Helper()
	beforeInfo, err := os.Stat(walPath)
	if err != nil {
		t.Fatal(err)
	}
	walFile, err := os.OpenFile(walPath, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := walFile.Write(tail); err != nil {
		_ = walFile.Close()
		t.Fatal(err)
	}
	if err := walFile.Close(); err != nil {
		t.Fatal(err)
	}
	return beforeInfo.Size() + int64(len(tail))
}

func assertIssue649ValidateReadOnly(t *testing.T, runner blackbox.Runner, directory, walPath string, wantSize int64) {
	t.Helper()
	validated := runner.Run(context.Background(), "data", "validate",
		"--data-directory", directory, "--result=json", "--progress=none")
	if validated.ExitCode != 0 {
		t.Fatalf("data validate on torn WAL tail exit = %d: %#v", validated.ExitCode, validated)
	}
	info, err := os.Stat(walPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != wantSize {
		t.Fatalf("data validate mutated WAL size to %d, want %d", info.Size(), wantSize)
	}
}

func TestIssue649ServerStartsAfterSixByteTornWALTail(t *testing.T) {
	runner := blackbox.Runner{Executable: executable}
	directory := filepath.Join(t.TempDir(), "instance")
	secret := "torn-wal-secret"
	seedIssue649Instance(t, runner, directory, secret)

	walPath := filepath.Join(directory, "rows", "wal.log")
	tornSize := appendIssue649Tail(t, walPath, []byte{0x10, 0x00, 0x00, 0x00, 0xde, 0xad})
	assertIssue649ValidateReadOnly(t, runner, directory, walPath, tornSize)

	restarted, address := startMySQLServer(t, runner, directory)
	client := newWireClient(t, address, "admin", secret)
	mustQuery(t, client, "USE app")
	got := client.query("SELECT id, name FROM items")
	if got.err != "" || len(got.rows) != 1 || got.rows[0][0] != "1" || got.rows[0][1] != "alpha" {
		t.Fatalf("recovered rows = %#v, want [[1 alpha]]", got)
	}
	mustQuery(t, client, "INSERT INTO items (id, name) VALUES (2, 'beta')")
	client.close()
	stopIssue649Server(t, restarted)

	finalServer, finalAddress := startMySQLServer(t, runner, directory)
	defer func() { _ = finalServer.Stop(); _ = finalServer.Wait() }()
	client2 := newWireClient(t, finalAddress, "admin", secret)
	defer client2.close()
	mustQuery(t, client2, "USE app")
	after := client2.query("SELECT id, name FROM items ORDER BY id")
	if after.err != "" || len(after.rows) != 2 || after.rows[1][0] != "2" || after.rows[1][1] != "beta" {
		t.Fatalf("post-recovery rows after second restart = %#v, want 2 rows", after)
	}
}
