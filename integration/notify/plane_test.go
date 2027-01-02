// plane_test.go — the plane the notification flows run on: a git front-end
// and an API behind one address, the queue's emitter and worker on one
// clock, and the accounts that drive them. The chat side stays each flow's
// own double.
package notify

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/gitwire"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	bnotify "github.com/banyan-vcs/banyan/internal/notify"
	"github.com/banyan-vcs/banyan/internal/storage"
)

// plane is the SQLite plane with the queue wired around the sinks.
type plane struct {
	ms     *meta.SQLiteMetaStore
	sinks  []bnotify.Sink
	worker *bnotify.Worker
	now    time.Time // what the emitter and the worker read
	url    string    // where the git front-end and the API answer
}

// newPlane stands the plane up around the sinks on a SQLite store. The
// accounts are alice, bob, carol and boss — the administrator — each with
// the password "pw". Ids count up, so the listing's order is the queue's.
func newPlane(t *testing.T, sinks []bnotify.Sink) *plane {
	t.Helper()
	ms, err := meta.NewSQLiteMetaStore(filepath.Join(support.TempDirQuiet(t), "meta.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = ms.Close() })
	policy := &auth.TokenPolicy{Inner: &auth.StaticPolicy{
		Users:  map[string]string{"alice": "pw", "bob": "pw", "carol": "pw", "boss": "pw"},
		Admins: []string{"boss"},
	}, Tokens: ms}
	objects := storage.NewObjectService(ms, storage.NewLocalShardStore(support.TempDirQuiet(t)), []storage.Node{{ID: "t1", Local: true}}, model.SHA1)
	gw := gitwire.NewServer(ms, objects, model.SHA1)
	gw.Auth = policy
	api := support.NewAPI(ms, objects)
	api.Auth = policy
	mux := http.NewServeMux()
	gw.Register(mux)
	api.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	p := &plane{ms: ms, sinks: sinks, now: time.Unix(1000, 0), url: hs.URL}
	n := 0
	api.Notify = &bnotify.Emitter{Outbox: ms, MergeRequests: ms, Identities: ms, Sinks: sinks, WebURL: hs.URL,
		Now: func() time.Time { return p.now },
		NewID: func() string {
			n++
			return fmt.Sprintf("%08d", n)
		}}
	p.worker = &bnotify.Worker{Outbox: ms, Sinks: sinks, Pace: time.Nanosecond,
		Now: func() time.Time { return p.now }, Log: func(string, ...any) {}}
	return p
}

// call answers the status and the JSON body of an API call made as the
// account, with the body JSON-encoded when there is one.
func (p *plane) call(t *testing.T, method, path, user string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = strings.NewReader(string(raw))
	} else {
		rdr = strings.NewReader("")
	}
	req, _ := http.NewRequest(method, p.url+path, rdr)
	req.SetBasicAuth(user, "pw")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// poll is one pass of the worker; it answers how many rows it took.
func (p *plane) poll(t *testing.T) int {
	t.Helper()
	return p.worker.Poll(t.Context())
}

// seedRepo makes boss create the repository proj and alice push it over
// git: a main with a README, and a branch per name given, each holding a
// file of its own.
func (p *plane) seedRepo(t *testing.T, branches ...string) {
	t.Helper()
	status, _ := p.call(t, http.MethodPost, "/api/v1/repos", "boss", map[string]any{"name": "proj"})
	require.Equal(t, http.StatusOK, status)
	seed := t.TempDir()
	support.Git(t, seed, "init", "-q", "-b", "main", ".")
	support.Write(t, filepath.Join(seed, "README.md"), "seed\n")
	support.Git(t, seed, "add", "-A")
	support.Git(t, seed, "commit", "-qm", "seed")
	pushURL := strings.Replace(p.url, "http://", "http://alice:pw@", 1) + "/r/proj.git"
	support.Git(t, seed, "push", "-q", pushURL, "main")
	for _, branch := range branches {
		support.Git(t, seed, "checkout", "-q", "-b", branch)
		support.Write(t, filepath.Join(seed, branch+".txt"), branch+"\n")
		support.Git(t, seed, "add", "-A")
		support.Git(t, seed, "commit", "-qm", branch)
		support.Git(t, seed, "push", "-q", pushURL, branch)
	}
}

// openRequest opens a request from the branch into main, as the account,
// and answers the status.
func (p *plane) openRequest(t *testing.T, user, branch, title string) int {
	t.Helper()
	status, _ := p.call(t, http.MethodPost, "/api/v1/repos/proj/merge-requests", user,
		map[string]any{"source": branch, "target": "main", "title": title})
	return status
}

// unsent reads the queue's rows that are not sent, oldest first, as
// "event sink→receiver status".
func (p *plane) unsent(t *testing.T) []string {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, p.url+"/api/v1/notify?limit=500", nil)
	req.SetBasicAuth("boss", "pw")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var out struct {
		Notifications []struct {
			Event     string `json:"event"`
			Sink      string `json:"sink"`
			ReceiveID string `json:"receiveId"`
			Status    string `json:"status"`
		} `json:"notifications"`
	}
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
	var lines []string
	for i := len(out.Notifications) - 1; i >= 0; i-- { // newest first on the wire
		n := out.Notifications[i]
		if n.Status != "sent" {
			lines = append(lines, fmt.Sprintf("%s %s→%s %s", n.Event, n.Sink, n.ReceiveID, n.Status))
		}
	}
	return lines
}
