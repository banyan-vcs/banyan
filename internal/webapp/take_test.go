package webapp

// take_test.go — T306 (docs/operations/testing.md): a parked state and a
// parked ticket are each handed out once, however many calls arrive
// together. Two callers may both read the row before either deletes it;
// the delete is what takes the row, so the one that removed nothing
// answers "not found". The race is made certain rather than hoped for: a
// held write lock lets every caller read (WAL readers do not wait) and
// parks every delete at the lock — all of them hold the row by the time
// the first delete lands. The transaction form was not used: the web
// tier's sqlite DSN begins its transactions immediately, and a session
// that cannot open one must still be refused (session_failure_test.go).
import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestTakeIsOnce(t *testing.T) {
	_, db := newTestStack(t, http.NotFoundHandler().ServeHTTP)
	if err := db.PutOAuthState("s-1", OAuthState{ProviderID: "feishu"}, time.Minute); err != nil {
		t.Fatal(err)
	}
	id, err := db.PutLinkTicket(LinkTicket{ProviderID: "feishu", Ticket: "t-1"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// One connection of the pool holds the write lock across each race.
	hold, err := db.db.Conn(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Close()
	ctx := context.Background()

	// Eight callers at once, behind one barrier: each reads, then waits
	// at the lock to delete.
	const callers = 8
	for name, take := range map[string]func() bool{
		"state":  func() bool { _, ok := db.TakeOAuthState("s-1"); return ok },
		"ticket": func() bool { _, ok := db.TakeLinkTicket(id); return ok },
	} {
		if _, err := hold.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		var (
			start = make(chan struct{})
			mu    sync.Mutex
			won   int
			wg    sync.WaitGroup
		)
		for i := 0; i < callers; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if take() {
					mu.Lock()
					won++
					mu.Unlock()
				}
			}()
		}
		close(start)
		time.Sleep(200 * time.Millisecond) // every caller has read by now
		if _, err := hold.ExecContext(ctx, "ROLLBACK"); err != nil {
			t.Fatal(err)
		}
		wg.Wait()
		if won != 1 {
			t.Errorf("%s: %d of %d callers were handed the row, want exactly 1", name, won, callers)
		}
		if take() {
			t.Errorf("%s: a later call was handed the row too", name)
		}
	}
}
