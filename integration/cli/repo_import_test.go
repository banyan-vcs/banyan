// T272 (docs/operations/testing.md): `repo create --import <url>` — the
// server fetches the remote and builds the repository; the header for the
// remote rides the fetch and the credential in the URL stays off stdout.
package cli

import (
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestCLIRepoImport(t *testing.T) {
	support.NeedGit(t)
	src, _, _ := support.NewServerPlane(t)
	seed := support.SeedRepo(t, src, "origin")
	support.Git(t, seed, "tag", "v1")
	support.Git(t, seed, "push", "-q", src.RepoURL("origin"), "v1")
	s := support.NewServer(t)
	dir := t.TempDir()
	t.Setenv("BANYAN_CONFIG", filepath.Join(dir, "config.yaml"))
	t.Setenv("BANYAN_HOME", filepath.Join(dir, "home"))
	t.Setenv("BANYAN_SERVER", s.URL)
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")

	// The remote as the server sees it: a proxy in front of the source
	// that counts fetches (one info/refs each) and remembers every
	// request's Authorization header.
	var mu sync.Mutex
	fetches, headers := 0, []string{}
	target, _ := url.Parse(src.URL)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if strings.HasSuffix(r.URL.Path, "/info/refs") {
			fetches++
		}
		headers = append(headers, r.Header.Get("Authorization"))
		mu.Unlock()
		httputil.NewSingleHostReverseProxy(target).ServeHTTP(w, r)
	}))
	defer proxy.Close()
	// mark returns the fetch count and the request count as they stand.
	mark := func() (int, int) {
		mu.Lock()
		defer mu.Unlock()
		return fetches, len(headers)
	}
	// headersSince is every Authorization header after the n-th request,
	// and whether there was at least one.
	headersSince := func(n int) ([]string, bool) {
		mu.Lock()
		defer mu.Unlock()
		if len(headers) <= n {
			return nil, false
		}
		for _, h := range headers[n:] {
			if h != headers[n] {
				return nil, false
			}
		}
		return headers[n:], true
	}
	eachIs := func(n int, want string) bool {
		got, any := headersSince(n)
		return any && got[0] == want
	}
	remote := func(path string) string { return proxy.URL + "/r/" + path }

	// Left out, the name is the URL's last segment; the remote is asked
	// without a header.
	fetches0, r0 := mark()
	stdout, stderr, code := runCLI(t, "repo", "create", "--import", remote("origin.git"))
	require.Zero(t, code, stderr)
	assert.Regexp(t, `^imported origin from `+proxy.URL+`/r/origin\.git · 2 refs · default branch main\n$`, stdout)
	f, _ := mark()
	assert.Equal(t, fetches0+1, f, "one fetch through the proxy")
	assert.True(t, eachIs(r0, ""), "asked without a header")

	// --authorization is the header the remote gets; - reads it from stdin.
	r, w, err := os.Pipe()
	require.NoError(t, err)
	_, err = w.WriteString("Basic dG9rZW46Cg==\n") // a trailing newline, as a shell leaves it
	require.NoError(t, err)
	require.NoError(t, w.Close())
	oldStdin := os.Stdin
	os.Stdin = r
	_, reqs1 := mark()
	stdout, stderr, code = runCLI(t, "repo", "create", "copy", "--import", remote("origin.git"), "--authorization", "-")
	os.Stdin = oldStdin
	require.Zero(t, code, stderr)
	assert.Regexp(t, `^imported copy from .+ · 2 refs · default branch main\n$`, stdout)
	f, _ = mark()
	assert.Equal(t, fetches0+2, f)
	assert.True(t, eachIs(reqs1, "Basic dG9rZW46Cg=="), "every request of the fetch carried it")

	// The import is a repository: it clones back.
	out := support.CloneRepo(t, s, s.RepoURL("copy"))
	assert.Equal(t, "readme-v1\n", support.ReadFile(t, out+"/README.md"))

	// A name that exists is a conflict; nothing is fetched again.
	f, _ = mark()
	_, stderr, code = runCLI(t, "repo", "create", "copy", "--import", remote("origin.git"))
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, "CONFLICT_REF_CAS")
	fAfter, _ := mark()
	assert.Equal(t, f, fAfter, "an existing name is refused before the fetch")

	// The credential in the URL is not echoed.
	stdout, stderr, code = runCLI(t, "repo", "create", "withcreds", "--import", strings.Replace(remote("origin.git"), "http://", "http://alice:not-on-stdout@", 1))
	require.Zero(t, code, stderr)
	assert.NotContains(t, stdout, "not-on-stdout")
	assert.Contains(t, stdout, "imported withcreds from http://"+proxy.Listener.Addr().String()+"/r/origin.git")

	// What is judged here, before anything is sent.
	f, _ = mark()
	_, stderr, code = runCLI(t, "repo", "create", "--import", "git@github.com:example/repo.git")
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "http(s) URL")
	_, stderr, code = runCLI(t, "repo", "create", "y", "--import", remote("origin.git"), "-d", "described")
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "repo edit after the import")
	_, stderr, code = runCLI(t, "repo", "create", "z", "--authorization", "Basic x")
	assert.Equal(t, 2, code)
	assert.Contains(t, stderr, "--authorization goes with --import")
	fAfter, _ = mark()
	assert.Equal(t, f, fAfter, "the refused ones fetched nothing")

	// --json is the server's answer.
	stdout, stderr, code = runCLI(t, "repo", "create", "asjson", "--import", remote("origin.git"), "--json")
	require.Zero(t, code, stderr)
	assert.JSONEq(t, `{"repo":"asjson","refs":2,"defaultBranch":"main","url":"`+remote("origin.git")+`"}`, stdout)
}
