// revision_test.go — T142 (docs/operations/testing.md): the revision a
// read names is a branch, a tag or a commit's id. The contract says "a
// branch name or revision" for resolve, raw, tree and log, but the server
// only knew branches: a file could not be read as of a release tag or an
// older commit, and a tag's name was answered with "repo is empty". Every
// answer here is checked against what git shows for the same revision.
package ops

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/integration/support"
)

func TestReadsTakeATagOrACommit(t *testing.T) {
	support.NeedGit(t)
	s := support.NewServer(t)
	g := support.SeedRepo(t, s, "t142")
	c1 := support.HeadOf(t, g)
	support.Write(t, filepath.Join(g, "README.md"), "readme-v2\n")
	support.Write(t, filepath.Join(g, "notes.txt"), "at two\n")
	support.Git(t, g, "add", "-A")
	support.Git(t, g, "commit", "-qm", "second")
	c2 := support.HeadOf(t, g)
	support.Git(t, g, "tag", "v1", c1) // lightweight, at the seed commit
	support.Git(t, g, "tag", "-a", "v2", "-m", "release two")
	support.Git(t, g, "push", "-q", s.RepoURL("t142"), "main", "v1", "v2")

	get := func(path string, q url.Values) (int, []byte) {
		t.Helper()
		resp, err := http.Get(s.URL + path + "?" + q.Encode())
		require.NoError(t, err)
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		return resp.StatusCode, body
	}
	raw := func(file, rev string) (int, string) {
		t.Helper()
		q := url.Values{}
		if rev != "" {
			q.Set("rev", rev)
		}
		code, body := get("/api/v1/repos/t142/raw/"+file, q)
		return code, string(body)
	}
	tree := func(rev string) []string {
		t.Helper()
		_, body := get("/api/v1/tree", url.Values{"repo": {"t142"}, "rev": {rev}})
		var listing struct {
			Entries []struct {
				Name string `json:"name"`
			} `json:"entries"`
		}
		require.NoError(t, json.Unmarshal(body, &listing))
		names := []string{}
		for _, e := range listing.Entries {
			names = append(names, e.Name)
		}
		return names
	}
	subjects := func(rev, path, from string) []string {
		t.Helper()
		q := url.Values{"repo": {"t142"}, "limit": {"50"}}
		if rev != "" {
			q.Set("rev", rev)
		}
		if path != "" {
			q.Set("path", path)
		}
		if from != "" {
			q.Set("from", from)
		}
		_, body := get("/api/v1/log", q)
		var page struct {
			Entries []struct {
				Subject string `json:"subject"`
			} `json:"entries"`
		}
		require.NoError(t, json.Unmarshal(body, &page))
		out := []string{}
		for _, e := range page.Entries {
			out = append(out, e.Subject)
		}
		return out
	}
	blobAt := func(rev, file string) string {
		t.Helper()
		return strings.TrimSpace(support.Git(t, g, "rev-parse", rev+":"+file))
	}
	resolve := func(rev, file string) string {
		t.Helper()
		body, err := json.Marshal(map[string]string{"repo": "t142", "rev": rev, "path": file})
		require.NoError(t, err)
		resp, err := http.Post(s.URL+"/api/v1/resolve", "application/json", strings.NewReader(string(body)))
		require.NoError(t, err)
		defer resp.Body.Close()
		require.Equal(t, http.StatusOK, resp.StatusCode)
		var out struct {
			OID string `json:"oid"`
		}
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out.OID
	}
	seed := "seed: initial t142"

	// --- a file as of a tag: lightweight, annotated, spelled in full; and
	// as of a commit by its id ---
	for rev, want := range map[string]string{
		"v1":           "readme-v1\n",
		"v2":           "readme-v2\n",
		"refs/tags/v2": "readme-v2\n",
		c1:             "readme-v1\n",
		c2:             "readme-v2\n",
		"main":         "readme-v2\n",
	} {
		code, body := raw("README.md", rev)
		assert.Equal(t, http.StatusOK, code, "raw README.md at %s: %s", rev, body)
		assert.Equal(t, want, body, "raw README.md at %s", rev)
	}
	code, body := raw("notes.txt", "v1")
	assert.Equal(t, http.StatusNotFound, code, "a file the tag's commit never held: %q", body)
	code, body = raw("notes.txt", "v2")
	require.Equal(t, http.StatusOK, code, body)
	assert.Equal(t, "at two\n", body)

	// --- the tree and the resolve, as git sees them ---
	assert.NotContains(t, tree("v1"), "notes.txt")
	assert.Contains(t, tree("v1"), "README.md")
	assert.Contains(t, tree("v2"), "notes.txt")
	assert.NotContains(t, tree(c1), "notes.txt")
	assert.Equal(t, blobAt("v2", "README.md"), resolve("v2", "README.md"), "an annotated tag resolves to its commit's blob")
	assert.Equal(t, blobAt("v1", "README.md"), resolve("v1", "README.md"))
	assert.Equal(t, blobAt("HEAD~1", "README.md"), resolve(c1, "README.md"))
	assert.Equal(t, blobAt("HEAD", "README.md"), resolve("", "README.md"), "no revision is the default branch, as before")

	// --- the log, from a tag or a commit ---
	assert.Equal(t, []string{"second", seed}, subjects("v2", "", ""))
	assert.Equal(t, []string{seed}, subjects("v1", "", ""), "a lightweight tag")
	assert.Equal(t, []string{seed}, subjects("refs/tags/v1", "", ""))
	assert.Equal(t, []string{seed}, subjects(c1, "", ""), "a commit's id")
	assert.Equal(t, []string{"second", seed}, subjects("main", "", ""))
	assert.Equal(t, []string{seed}, subjects("", "", c1), "from is unchanged")
	// With the path filter, the default branch's tip stays the oracle.
	assert.Equal(t, []string{"second", seed}, subjects("v2", "/README.md", ""))
	assert.Equal(t, []string{"second"}, subjects("v2", "/notes.txt", ""))
	assert.Empty(t, subjects("v1", "/notes.txt", ""))

	// --- blame: a tag is peeled to its commit, and a name that is no
	// commit is a 404, where the tag object's id and a blob's were a panic
	// (the connection dropped) ---
	blame := func(rev string) (int, string) {
		t.Helper()
		c, b := get("/api/v1/blame", url.Values{"repo": {"t142"}, "rev": {rev}, "path": {"/README.md"}})
		return c, string(b)
	}
	code, text := blame("v2")
	require.Equal(t, http.StatusOK, code, "%s", text)
	assert.Contains(t, text, "\treadme-v2\n")
	code, text = blame(c1)
	require.Equal(t, http.StatusOK, code, "%s", text)
	assert.Contains(t, text, "\treadme-v1\n")
	for _, rev := range []string{"no-such-thing", blobAt("HEAD", "README.md")} {
		code, text = blame(rev)
		assert.Equal(t, http.StatusNotFound, code, "blame at %q: %s", rev, text)
	}

	// --- what names nothing answers as it did ---
	code, body = raw("README.md", "no-such-thing")
	assert.Equal(t, http.StatusNotFound, code, "%q", body)
	assert.Empty(t, subjects("no-such-thing", "", ""))
}
