package webapp

// The web tier's row models pinned to its schema — the same naming-strategy
// guard as the metadata plane (docs/storage/storage.md §2.3).
import (
	"path/filepath"
	"testing"
	"time"

	"github.com/banyan-vcs/banyan/internal/ddl"
)

func TestRowModelsMatchSchema(t *testing.T) {
	w, err := OpenDB("sqlite:" + filepath.Join(t.TempDir(), "web.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	if err := ddl.AssertModelColumns(w.orm,
		webSessionRow{}, webOAuthStateRow{}, webImportRow{}, webCLIGrantRow{}, webLinkTicketRow{},
	); err != nil {
		t.Fatal(err)
	}
}

// TestSsoStateMigration: a database from before step 0003 — the state row
// without the verifier and the binding account, no ticket table — takes the
// step and ends where a fresh one starts: the same columns, the same table.
func TestSsoStateMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "web.db")
	old, err := OpenDB("sqlite:" + path)
	if err != nil {
		t.Fatal(err)
	}
	// Step 0001's shape, written by hand over the migrated file: drop what
	// 0003 added and record the ledger as if it had never run.
	for _, stmt := range []string{
		"DROP TABLE web_link_tickets",
		"DELETE FROM web_migrations WHERE name = '0003-sso-states'",
		"CREATE TABLE web_oauth_states_old (state VARCHAR(64) NOT NULL PRIMARY KEY, provider_id VARCHAR(64) NOT NULL, expires_at BIGINT NOT NULL)",
		"INSERT INTO web_oauth_states_old SELECT state, provider_id, expires_at FROM web_oauth_states",
		"DROP TABLE web_oauth_states",
		"ALTER TABLE web_oauth_states_old RENAME TO web_oauth_states",
	} {
		if err := old.orm.Exec(stmt).Error; err != nil {
			t.Fatalf("rewind: %v", err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	w, err := OpenDB("sqlite:" + path)
	if err != nil {
		t.Fatalf("reopen takes step 0003: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	st, ok := w.TakeOAuthState("nope")
	if ok || st != (OAuthState{}) {
		t.Fatalf("an absent state = %+v, %t", st, ok)
	}
	if err := w.PutOAuthState("s1", OAuthState{ProviderID: "feishu", CodeVerifier: "v-1", BindUser: "alice"}, time.Minute); err != nil {
		t.Fatal(err)
	}
	got, ok := w.TakeOAuthState("s1")
	if !ok || got != (OAuthState{ProviderID: "feishu", CodeVerifier: "v-1", BindUser: "alice"}) {
		t.Fatalf("the round trip = %+v, %t", got, ok)
	}
	if _, ok := w.TakeOAuthState("s1"); ok {
		t.Fatal("a state is single use")
	}
	// A parked sign-in: readable until taken, gone after.
	id, err := w.PutLinkTicket(LinkTicket{ProviderID: "feishu", Ticket: "t-1", Name: "张三", SuggestedUsername: "zhangsan"}, time.Minute)
	if err != nil || id == "" {
		t.Fatalf("park: %q %v", id, err)
	}
	if peek, ok := w.PeekLinkTicket(id); !ok || peek.Ticket != "" || peek.Name != "张三" {
		t.Fatalf("peek = %+v, %t (the ticket stays behind the peek)", peek, ok)
	}
	got1, ok := w.TakeLinkTicket(id)
	if !ok || got1.Ticket != "t-1" || got1.SuggestedUsername != "zhangsan" || got1.UsernameTaken {
		t.Fatalf("take = %+v, %t", got1, ok)
	}
	if _, ok := w.TakeLinkTicket(id); ok {
		t.Fatal("a parked sign-in is handed out once")
	}
}
