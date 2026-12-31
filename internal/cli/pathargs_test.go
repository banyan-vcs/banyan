package cli

// A Git Bash terminal hands a /leading argument to a native program as a
// Windows path under its own root (docs/client/cli.md §5b). The rewrite
// is refused with its reason before anything is sent.

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMsysRewrittenPathsAreRefused(t *testing.T) {
	t.Setenv("BANYAN_CONFIG", filepath.Join(t.TempDir(), "banyan.yaml"))
	t.Setenv("BANYAN_HOME", t.TempDir())
	t.Setenv("BANYAN_SERVER", "http://127.0.0.1:1") // never reached: the refusal comes first
	t.Setenv("BANYAN_PROGRESS", "never")
	t.Setenv("BANYAN_TOKEN", "")
	t.Setenv("BANYAN_USER", "")
	const mangled = "C:/Program Files/Git/src" // one argument, spaces inside
	for _, argv := range [][]string{
		{"access", "set", "demo", mangled, "alice"},
		{"access", "delete", "demo", mangled},
		{"hook", "set", "demo", "ci", "--url", "https://example.com/hook", "--dir", mangled},
		{"--subtree", mangled, "log"},
	} {
		line := strings.Join(argv, " ")
		var out, errb bytes.Buffer
		code := Run(argv, &out, &errb)
		assert.Equal(t, 2, code, line)
		assert.Contains(t, errb.String(), "MSYS_NO_PATHCONV=1", line)
		assert.Contains(t, errb.String(), mangled, line)
		assert.Empty(t, out.String(), line)
	}

	// Only a drive letter at the start is the rewrite.
	assert.False(t, msysRewrote("/lib"))
	assert.False(t, msysRewrote("src"))
	assert.False(t, msysRewrote("/lib/c:drive"))
	assert.True(t, msysRewrote(`c:\msys64\src`))
}
