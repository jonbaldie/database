package blackbox_test

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/jonbaldie/database/test/blackbox"
)

func TestLoginThrottleDelaysRepeatedFailures(t *testing.T) {
	runner := blackbox.Runner{Executable: executable}
	directory := filepath.Join(t.TempDir(), "instance")
	initializeServer(t, runner, directory, "probe-admin-secret")
	process, address := startMySQLServer(t, runner, directory)
	defer func() { _ = process.Stop(); _ = process.Wait() }()

	ping := func(password string) error {
		db, err := sql.Open("mysql", "admin:"+password+"@tcp("+address+")/")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		return db.Ping()
	}

	start := time.Now()
	for i := 0; i < 6; i++ {
		if err := ping("wrong-password-" + string(rune('a'+i))); err == nil {
			t.Fatalf("wrong password %d was accepted", i)
		}
	}
	if elapsed := time.Since(start); elapsed < 3*time.Second {
		t.Fatalf("six wrong-password attempts took %s, want at least 3s of throttle delay", elapsed)
	}

	if err := ping("probe-admin-secret"); err != nil {
		t.Fatalf("correct password rejected after throttled failures: %v", err)
	}

	// Success resets the counter: the next failure must not wait.
	start = time.Now()
	if err := ping("wrong-password-z"); err == nil {
		t.Fatal("wrong password was accepted after reset")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("wrong attempt after successful login took %s, want no throttle delay", elapsed)
	}
}
