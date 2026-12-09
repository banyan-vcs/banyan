package gitwire

// Discovery takes the fetcher's permission (T219, docs/gateway/authorization.md
// §2c): the advertisement names every visible ref and its tip, so it is a
// read like the pack behind it. Whoever may not fetch a repository reads
// neither over HTTP nor at the start of an SSH session; the push's pack
// meets the same refusal before a byte of it is read, and an admitted
// pusher's session goes on to the per-ref gate as before.

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
	"github.com/banyan-vcs/banyan/internal/view"
)

// gatedPolicy authenticates against a user table and lets the listed
// fetchers fetch and the listed pushers push. Nobody else reads or writes.
// A pusher who is no fetcher can be listed here — a shape no real policy
// answers — for the wire not to take the push's yes for the session's.
type gatedPolicy struct {
	*auth.StaticPolicy
	fetchers map[string]bool
	pushers  map[string]bool
}

func (p *gatedPolicy) CanFetch(id auth.Identity, _, _ string) bool   { return p.fetchers[id.User] }
func (p *gatedPolicy) CanPush(id auth.Identity, _, _, _ string) bool { return p.pushers[id.User] }

// oneCommitServer is a gitwire server over a repository with one commit on
// main — the commit is returned too — so that an advertisement has a ref to
// name.
func oneCommitServer(t *testing.T) (*Server, model.OID) {
	t.Helper()
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(t.Context(), "r", model.SHA1))
	svc := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "n1", Local: true}}, model.SHA1)
	blob := model.ObjectOID(model.BlobType, []byte("hello\n"), model.SHA1)
	tree := &model.Tree{Entries: []model.TreeEntry{{Name: "README", Mode: "100644", Target: blob}}}
	treeRaw, _ := tree.Encode()
	treeOID := model.ObjectOID(model.TreeType, treeRaw, model.SHA1)
	ident := model.Identity{Name: "v", Email: "v@x", When: time.Unix(1760000000, 0).UTC()}
	commit := &model.AnchoredCommit{TreeOID: treeOID, Author: ident, Committer: ident, Message: "one\n"}
	svc.BeginSynthBatch("r")
	svc.PutSynthetic("r", blob, model.BlobType, []byte("hello\n"))
	svc.PutSynthetic("r", treeOID, model.TreeType, treeRaw)
	svc.PutSynthetic("r", commit.OID(model.SHA1), model.CommitType, commit.Encode())
	svc.EndSynthBatch("r")
	require.NoError(t, svc.FlushSynthBatch("r"))
	require.NoError(t, ms.EnsureTimeline(t.Context(), model.Timeline{Repo: "r", Anchor: model.RootAnchor, Name: "main"}, commit.OID(model.SHA1), model.OID("")))
	return &Server{Meta: ms, Objects: svc, Views: view.New(ms, svc, model.SHA1), Algo: model.SHA1}, commit.OID(model.SHA1)
}

func TestDiscoveryTakesTheFetchersPermission(t *testing.T) {
	s, commit := oneCommitServer(t)
	s.Auth = &gatedPolicy{
		StaticPolicy: &auth.StaticPolicy{Users: map[string]string{"alice": "a", "bob": "b", "carol": "c"}},
		fetchers:     map[string]bool{"alice": true},
		pushers:      map[string]bool{"alice": true, "carol": true},
	}
	vr := VirtualRepo{Repo: "r", Sub: model.RootAnchor}

	mux := http.NewServeMux()
	s.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)
	discover := func(user, pass, service, protocol string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, hs.URL+"/r/r/info/refs?service="+service, nil)
		require.NoError(t, err)
		req.SetBasicAuth(user, pass)
		if protocol != "" {
			req.Header.Set("Git-Protocol", protocol)
		}
		resp, err := hs.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		var body bytes.Buffer
		_, _ = body.ReadFrom(resp.Body)
		return resp.StatusCode, body.String()
	}

	// A fetcher reads the advertisement; whoever may not fetch reads a
	// refusal and not one ref — on either protocol, and on the push's
	// discovery too (receive-pack has no v2: the header is ignored there,
	// the gate is not).
	for _, service := range []string{"git-upload-pack", "git-receive-pack"} {
		for _, protocol := range []string{"", "version=2"} {
			code, body := discover("alice", "a", service, protocol)
			require.Equal(t, http.StatusOK, code, "%s %s: %q", service, protocol, body)
			if service == "git-upload-pack" && protocol != "" {
				assert.Contains(t, body, "version 2", "the v2 capability advertisement")
			} else {
				assert.Contains(t, body, "# service="+service, service)
			}
		}
	}
	code, body := discover("alice", "a", "git-upload-pack", "")
	assert.Contains(t, body, "refs/heads/main", "the fetcher's advertisement names the branch")
	for _, ask := range []struct{ service, protocol string }{
		{"git-upload-pack", ""}, {"git-upload-pack", "version=2"},
		{"git-receive-pack", ""}, {"git-receive-pack", "version=2"},
	} {
		code, body = discover("bob", "b", ask.service, ask.protocol)
		assert.Equal(t, http.StatusForbidden, code, "%s %s", ask.service, ask.protocol)
		assert.Equal(t, "permission denied\n", body, "%s %s: no ref rides the refusal", ask.service, ask.protocol)
	}
	// Without credentials the discovery asks for them, as every face does.
	code, _ = discover("", "", "git-upload-pack", "")
	assert.Equal(t, http.StatusUnauthorized, code)
	// The pack behind the discovery was already the fetcher's alone: a
	// clone's one request — the wants, then done.
	var request bytes.Buffer
	_ = WritePacket(&request, []byte("want "+string(commit)+"\n"))
	_ = WriteFlush(&request)
	_ = WritePacket(&request, []byte("done\n"))
	req, err := http.NewRequest(http.MethodPost, hs.URL+"/r/r/git-upload-pack", bytes.NewReader(request.Bytes()))
	require.NoError(t, err)
	req.SetBasicAuth("bob", "b")
	resp, err := hs.Client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	var pack bytes.Buffer
	_, _ = pack.ReadFrom(resp.Body)
	assert.Contains(t, pack.String(), "ERR upload-pack: permission denied")

	// The push's pack asks the question its discovery did before it reads a
	// byte: a client that skips the advertisement and posts here meets the
	// refusal. Carol's policy answers yes to her push itself — the session
	// is still no fetcher's — while alice's push, discovery or not, goes on
	// to the per-ref gate and lands.
	post := func(user, pass, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, hs.URL+"/r/r/git-receive-pack", strings.NewReader(body))
		require.NoError(t, err)
		req.SetBasicAuth(user, pass)
		resp, err := hs.Client().Do(req)
		require.NoError(t, err)
		defer resp.Body.Close()
		var out bytes.Buffer
		_, _ = out.ReadFrom(resp.Body)
		return resp.StatusCode, out.String()
	}
	for _, id := range []struct{ user, pass string }{{"bob", "b"}, {"carol", "c"}} {
		code, body := post(id.user, id.pass, "0000")
		assert.Equal(t, http.StatusForbidden, code, id.user)
		assert.Equal(t, "permission denied\n", body, id.user)
	}
	var push bytes.Buffer
	_ = WritePacket(&push, []byte(strings.Repeat("0", 40)+" "+string(commit)+" refs/heads/dev\x00report-status\n"))
	_ = WriteFlush(&push)
	code, body = post("alice", "a", push.String())
	require.Equal(t, http.StatusOK, code, body)
	assert.Contains(t, body, "unpack ok")
	assert.Contains(t, body, "ok refs/heads/dev")

	// The SSH session answers the same refusal, and no advertisement before
	// it: the sentence goes to the client's stderr — git prints that as it
	// is — and nothing goes on the protocol stream.
	alice := auth.Identity{User: "alice", Name: "alice"}
	bob := auth.Identity{User: "bob", Name: "bob"}
	carol := auth.Identity{User: "carol", Name: "carol"}
	session := func(id auth.Identity, service string) (code int, wire, stderr string) {
		t.Helper()
		var out, errOut bytes.Buffer
		bw := newBufWriter(&out)
		code = s.serveSessionCore(context.Background(), service, "/r/r", "",
			bufio.NewReader(strings.NewReader("0000")), bw, id, GLIdentity{}, &errOut)
		require.NoError(t, bw.Flush())
		return code, out.String(), errOut.String()
	}
	for _, id := range []auth.Identity{bob, carol} {
		for _, service := range []string{"git-upload-pack", "git-receive-pack"} {
			code, wire, stderr := session(id, service)
			assert.Equal(t, 1, code, "%s %s", id.User, service)
			assert.Equal(t, "banyand: permission denied\n", stderr, "%s %s", id.User, service)
			assert.Empty(t, wire, "%s %s: not one byte on the protocol stream", id.User, service)
		}
	}
	code, wire, stderr := session(alice, "git-receive-pack")
	assert.Equal(t, 0, code, "the push's discovery passes with the push: %q", wire)
	assert.Contains(t, wire, "refs/heads/main")
	assert.Empty(t, stderr)

	// Without a policy — the dev plane, the stream frontends behind their
	// own gate — discovery is open to the nameless identity. The session
	// then ends on the empty input it was given; what matters is that the
	// advertisement went out first and no refusal did.
	s.Auth = nil
	assert.True(t, s.mayDiscover(auth.Identity{}, vr))
	_, wire, stderr = session(auth.Identity{}, "git-upload-pack")
	assert.Contains(t, wire, "refs/heads/main")
	assert.NotContains(t, wire, "ERR")
	assert.Empty(t, stderr)
}
