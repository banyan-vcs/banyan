package gitwire

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
)

// P1 (docs/gateway/git-compat.md §9b): an empty fetch argument ("want ",
// "have ", "shallow " with no OID) must be answered with the protocol's
// ERR pkt like any other malformed v2 request — never a panic. HTTP has a
// recovery wrapper, but the SSH v2 loop has none: a panic there tears the
// connection down instead of failing the session.
func TestParseFetchV2EmptyArgIsError(t *testing.T) {
	for _, arg := range []string{"want ", "have ", "shallow "} {
		fa, err := parseFetchV2([]string{arg})
		require.Error(t, err, "argument %q must be rejected, not parsed", arg)
		require.Nil(t, fa)
	}
}

// The wire answer on the fetch command: ERR pkt + flush, session alive.
func TestFetchV2EmptyArgErrPkt(t *testing.T) {
	var buf bytes.Buffer
	out := newBufWriter(&buf)
	s := &Server{}
	s.fetchV2(context.Background(), out, VirtualRepo{}, []string{"want ", "have ", "shallow "}, auth.Identity{})
	require.NoError(t, out.Flush())
	require.Contains(t, buf.String(), "ERR malformed want", "the answer must be the protocol's ERR, not a closed stream")
}
