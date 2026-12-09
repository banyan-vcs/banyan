package console

// A project is not there for a caller with no place in it — on the
// console's own faces as on the passthrough (docs/web/console.md §1). The
// answer is the one an unknown project gets, before the role a face asks
// for is named: a 403 would say the project exists. A role at one anchor
// makes the project known and no more; what that role may do is the next
// question, and it still answers 403.

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAStrangerReadsOneAnswer(t *testing.T) {
	w := newPassthroughWorld(t)
	const project = "/api/v1/repos/acme/private"
	type call struct{ method, path, body string }
	holds := []call{
		{http.MethodPatch, project, `{"visibility":"public"}`},
		{http.MethodDelete, project, ""},
		{http.MethodPost, project + "/docs", ""},
		{http.MethodPut, project + "/members/dave", `{"role":"owner"}`},
		{http.MethodPut, project + "/services/auth/members/dave", `{"role":"owner"}`},
		{http.MethodDelete, project + "/members/owner", ""},
	}
	reads := []call{
		{http.MethodGet, project, ""},
		{http.MethodGet, project + "/members", ""},
		{http.MethodGet, project + "/services/auth/members", ""},
	}

	// A caller with no role in the project gets the unknown project's answer.
	for _, c := range append(append([]call{}, holds...), reads...) {
		code, out, _ := w.send(t, c.method, c.path, w.tokens["dave"], c.body, nil)
		assert.Equal(t, http.StatusNotFound, code, "%s %s: %v", c.method, c.path, out)
		assert.Equal(t, "NOT_FOUND", out["error"].(map[string]any)["code"], "%s %s", c.method, c.path)
	}
	// Without credentials the faces ask for them.
	for _, c := range holds {
		code, _, head := w.send(t, c.method, c.path, "", c.body, nil)
		assert.Equal(t, http.StatusUnauthorized, code, "%s %s", c.method, c.path)
		assert.Equal(t, `Basic realm="banyan"`, head.Get("WWW-Authenticate"), "%s %s", c.method, c.path)
	}

	// A member knows the project; the role a face asks for is the next
	// question, and the answer names what it takes.
	alice := w.tokens["alice"]
	for _, c := range []struct {
		call
		takes string
	}{
		{call{http.MethodPatch, project, `{}`}, "maintainer+ required"},
		{call{http.MethodPost, project + "/docs", ""}, "maintainer+ required"},
		{call{http.MethodPut, project + "/members/owner", `{"role":"developer"}`}, "owner on the chain required"},
		{call{http.MethodPut, project + "/services/auth/members/dave", `{"role":"developer"}`}, "owner on the chain required"},
		{call{http.MethodDelete, project, ""}, "owner required"},
	} {
		code, out, _ := w.send(t, c.method, c.path, alice, c.body, nil)
		require.Equal(t, http.StatusForbidden, code, "%s %s: %v", c.method, c.path, out)
		assert.Equal(t, c.takes, out["error"].(map[string]any)["message"], "%s %s", c.method, c.path)
	}
	code, out, _ := w.send(t, http.MethodGet, project, alice, "", nil)
	require.Equal(t, http.StatusOK, code, "%v", out)
	assert.Equal(t, "private", out["visibility"], "none of the holds took")

	// A role at one anchor makes the project known there and not above it:
	// at her anchor the role a face asks for is the next question, and the
	// root is not there for her — the project detail, its members, its
	// settings and its registrations are the root's.
	carol := w.tokens["carol"]
	code, out, _ = w.send(t, http.MethodGet, project+"/services/auth/members", carol, "", nil)
	require.Equal(t, http.StatusOK, code, "%v", out)
	assert.Equal(t, []any{map[string]any{"user": "carol", "role": "maintainer"}}, out["members"])
	code, out, _ = w.send(t, http.MethodPut, project+"/services/auth/members/dave", carol, `{"role":"developer"}`, nil)
	assert.Equal(t, http.StatusForbidden, code, "a maintainer does not manage members: %v", out)
	assert.Equal(t, "owner on the chain required", out["error"].(map[string]any)["message"])
	for _, c := range []call{
		{http.MethodGet, project, ""},
		{http.MethodPatch, project, `{}`},
		{http.MethodPost, project + "/docs", ""},
		{http.MethodPost, project + "/services/auth/deeper", ""},
	} {
		code, out, _ = w.send(t, c.method, c.path, carol, c.body, nil)
		assert.Equal(t, http.StatusNotFound, code, "carol at the root: %s %s: %v", c.method, c.path, out)
	}

	// The owner and the administrator are answered as before, and an
	// archived project is the unknown one again.
	for _, token := range []string{w.tokens["owner"], w.tokens["root"]} {
		code, out, _ := w.send(t, http.MethodPatch, project, token, `{"visibility":"public"}`, nil)
		require.Equal(t, http.StatusOK, code, "%v", out)
		code, out, _ = w.send(t, http.MethodPut, project+"/members/dave", token, `{"role":"developer"}`, nil)
		require.Equal(t, http.StatusOK, code, "%v", out)
	}
	code, out, _ = w.send(t, http.MethodDelete, project, w.tokens["owner"], "", nil)
	require.Equal(t, http.StatusOK, code, "%v", out)
	assert.Equal(t, "acme/private", out["archived"])
	code, out, _ = w.send(t, http.MethodGet, project, w.tokens["owner"], "", nil)
	assert.Equal(t, http.StatusNotFound, code, "%v", out)
}
