package blackbox_test

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jonbaldie/database/test/blackbox"
)

func TestMySQLSessionObservationAndQueryCancellation(t *testing.T) {
	runner := blackbox.Runner{Executable: executable}
	directory := filepath.Join(t.TempDir(), "instance")
	initializeServer(t, runner, directory, "session-control-secret")
	process, address := startMySQLServer(t, runner, directory)
	defer func() { _ = process.Stop(); _ = process.Wait() }()

	admin := newWireClient(t, address, "admin", "session-control-secret")
	defer admin.close()
	mustQuery(t, admin, "CREATE DATABASE control_data")
	mustQuery(t, admin, "USE control_data")
	mustQuery(t, admin, "CREATE TABLE records (id INT)")
	mustQuery(t, admin, "INSERT INTO records VALUES (1)")
	mustQuery(t, admin, "CREATE USER 'writer' IDENTIFIED BY 'session-writer-secret'")
	mustQuery(t, admin, "GRANT DATA_WRITE ON control_data.* TO 'writer'")
	mustQuery(t, admin, "GRANT DATA_READ ON control_data.* TO 'writer'")
	mustQuery(t, admin, "CREATE USER 'observer' IDENTIFIED BY 'session-observer-secret'")
	mustQuery(t, admin, "GRANT OPERATIONAL_OBSERVATION ON *.* TO 'observer'")
	mustQuery(t, admin, "GRANT OPERATIONAL_CONTROL ON *.* TO 'observer'")

	owner := newWireClient(t, address, "admin", "session-control-secret")
	defer owner.close()
	mustQuery(t, owner, "USE control_data")
	mustQuery(t, owner, "BEGIN")
	mustQuery(t, owner, "SELECT id FROM records WHERE id = 1 FOR UPDATE")

	writer := newWireClient(t, address, "writer", "session-writer-secret")
	defer writer.close()
	mustQuery(t, writer, "USE control_data")
	writerControl := newWireClient(t, address, "writer", "session-writer-secret")
	defer writerControl.close()
	observer := newWireClient(t, address, "observer", "session-observer-secret")
	defer observer.close()

	if result := writerControl.query("KILL QUERY " + strconv.FormatUint(uint64(owner.connectionID), 10)); result.errCode != 1094 {
		t.Fatalf("unprivileged cross-account kill: %#v", result)
	}
	if users := processListUsers(t, writerControl.query("SHOW PROCESSLIST")); users["admin"] || users["observer"] || !users["writer"] {
		t.Fatalf("unprivileged process list: %#v", users)
	}

	const ownQuery = "UPDATE records SET id = 2 WHERE id = 1"
	pending := queryAsync(writer, ownQuery)
	waitForProcessListQuery(t, writerControl, writer.connectionID, ownQuery)
	mustQuery(t, writerControl, "KILL QUERY "+strconv.FormatUint(uint64(writer.connectionID), 10))
	result := <-pending
	if result.errCode != 1317 {
		t.Fatalf("cancelled own writer result: %#v", result)
	}

	const elevatedQuery = "UPDATE records SET id = 3 WHERE id = 1"
	pending = queryAsync(writer, elevatedQuery)
	waitForProcessListQuery(t, observer, writer.connectionID, elevatedQuery)
	mustQuery(t, observer, "KILL QUERY "+strconv.FormatUint(uint64(writer.connectionID), 10))
	if result := <-pending; result.errCode != 1317 {
		t.Fatalf("cancelled elevated writer result: %#v", result)
	}
	if result := writer.query("SELECT 1"); result.err != "" {
		t.Fatalf("writer session after cancellation: %#v", result)
	}

	mustQuery(t, owner, "COMMIT")
	mustQuery(t, writer, "BEGIN")
	mustQuery(t, writer, "INSERT INTO records VALUES (2)")
	mustQuery(t, observer, "KILL CONNECTION "+strconv.FormatUint(uint64(writer.connectionID), 10))
	waitForProcessListGone(t, observer, writer.connectionID)
	if result := admin.query("SELECT id FROM records WHERE id = 2"); result.err != "" || len(result.rows) != 0 {
		t.Fatalf("killed session transaction was not rolled back: %#v", result)
	}
}

func processListHasQuery(result wireResult, connectionID uint32, query string) bool {
	for _, row := range result.rows {
		if len(row) > 7 && row[0] == strconv.FormatUint(uint64(connectionID), 10) && row[4] == "Query" && row[7] == query {
			return true
		}
	}
	return false
}

func processListUsers(t *testing.T, result wireResult) map[string]bool {
	t.Helper()
	if result.err != "" {
		t.Fatalf("show processlist: %#v", result)
	}
	users := make(map[string]bool)
	for _, row := range result.rows {
		if len(row) > 1 {
			users[row[1]] = true
		}
	}
	return users
}

func waitForProcessListQuery(t *testing.T, client *wireClient, connectionID uint32, query string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		result := client.query("SHOW PROCESSLIST")
		if result.err != "" {
			t.Fatalf("show processlist: %#v", result)
		}
		if processListHasQuery(result, connectionID, query) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("connection %d did not show active query %q: %#v", connectionID, query, result)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitForLiveLockWait polls the live explanation of an active statement until
// it reports a positive lock wait. A statement is visible as active before it
// reaches the lock manager, so an immediate snapshot can report zero.
func waitForLiveLockWait(t *testing.T, client *wireClient, connectionID uint32) map[string]any {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		snapshot := liveQueryExplanation(t, client, connectionID)
		if snapshot["plan"].(map[string]any)["actual"].(map[string]any)["wait"].(map[string]any)["lock_ms"].(float64) > 0 {
			return snapshot
		}
		if time.Now().After(deadline) {
			t.Fatalf("live Query explanation reported no lock wait: %#v", snapshot)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitForProcessListGone(t *testing.T, client *wireClient, connectionID uint32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		result := client.query("SHOW PROCESSLIST")
		if result.err != "" {
			t.Fatalf("show processlist: %#v", result)
		}
		if !processListHasConnection(result, connectionID) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("connection %d did not end: %#v", connectionID, result)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func processListHasConnection(result wireResult, connectionID uint32) bool {
	for _, row := range result.rows {
		if len(row) > 0 && row[0] == strconv.FormatUint(uint64(connectionID), 10) {
			return true
		}
	}
	return false
}
