package mysql

import (
	"testing"

	"github.com/jonbaldie/database/internal/catalog"
	"github.com/jonbaldie/database/internal/queryexplanation"
)

func TestSnapshotExplanationRequiresObservationRight(t *testing.T) {
	store, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open catalog: %v", err)
	}
	server, err := NewWithConfig("127.0.0.1:0", Config{Catalog: store, Version: "0.1.0", TimeZone: "UTC"})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	t.Cleanup(func() { _ = server.Listener.Close() })
	for _, account := range []catalog.Account{
		{Name: "victim", PasswordHash: "hash"},
		{Name: "observer", PasswordHash: "hash"},
		{Name: "watcher", PasswordHash: "hash", Grants: []catalog.Grant{{Privilege: "OPERATIONAL_OBSERVATION"}}},
	} {
		if err := store.CreateAccount(account); err != nil {
			t.Fatalf("create %s: %v", account.Name, err)
		}
	}
	victim := newTestSession(server, testSessionOptions{account: "victim", database: "app", connectionID: 7})
	server.connections.registerConversation(&conversation{
		server: server, session: victim, connectionID: 7, control: &conversationControl{},
	})
	_, finish := server.explanations.begin(7, &queryexplanation.Document{}, victim)
	defer finish()

	observer := &textStatementExecutor{session: newTestSession(server, testSessionOptions{account: "observer", database: "app", connectionID: 8})}
	if _, err := observer.snapshotExplanation("json", 7); !isFailureCode(err, 1094) {
		t.Fatalf("observer read victim explanation: err = %v, want 1094", err)
	}
	watcher := &textStatementExecutor{session: newTestSession(server, testSessionOptions{account: "watcher", database: "app", connectionID: 9})}
	if _, err := watcher.snapshotExplanation("json", 7); err != nil {
		t.Fatalf("watcher read victim explanation: %v", err)
	}
	self := &textStatementExecutor{session: victim}
	if _, err := self.snapshotExplanation("json", 7); err != nil {
		t.Fatalf("victim read own explanation: %v", err)
	}
	if _, err := observer.snapshotExplanation("json", 999); !isFailureCode(err, 1094) {
		t.Fatalf("unknown connection: err = %v, want 1094", err)
	}
}
