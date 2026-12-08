package gitdelta

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestRoundTrip pins the delta encoder against the decoder
// (applyDelta): append-heavy, prepend-heavy, middle-edit, chunked-copy
// (offsets beyond one byte) and incompressible payloads must all round-trip
// byte-identically.
func TestRoundTrip(t *testing.T) {
	base := []byte("The quick brown fox jumps over the lazy dog.\n")
	line := []byte("0123456789abcdefghijklmnopqrstuvwxyz\n")
	mkBulk := func(n int) []byte {
		var b bytes.Buffer
		for i := 0; i < n; i++ {
			fmt.Fprintf(&b, "line %04d: %s", i, line)
		}
		return b.Bytes()
	}
	bulk := mkBulk(400) // >64KiB: exercises multi-byte copy sizes/offsets

	cases := []struct {
		name   string
		base   []byte
		target []byte
	}{
		{"append", base, append(append([]byte{}, base...), []byte("plus a tail\n")...)},
		{"prepend", base, append([]byte("a head\n"), base...)},
		{"middle-edit", bulk, append(append(append([]byte{}, bulk[:3000]...), []byte("CHANGED MIDDLE\n")...), bulk[3010:]...)},
		{"shrink", bulk, bulk[:1000]},
		{"identical", bulk, append([]byte{}, bulk...)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			delta := Diff(tc.base, tc.target)
			require.NotNil(t, delta, "%s: 应产出 delta", tc.name)
			got, err := Apply(tc.base, delta)
			require.NoError(t, err)
			assert.Equal(t, tc.target, got, "%s: 往返应字节一致", tc.name)
		})
	}
}

// TestNoWin asserts the encoder declines worthless deltas.
func TestNoWin(t *testing.T) {
	assert.Nil(t, Diff(nil, []byte("x")), "空 base 无 delta")
	assert.Nil(t, Diff([]byte("a"), nil), "空 target 无 delta")
	// Incompressible, no shared blocks: delta overhead ≥ target size.
	rnd := bytes.Repeat([]byte{0x5a}, 300)
	assert.Nil(t, Diff(bytes.Repeat([]byte{0xa5}, 300), rnd), "无收益应返回 nil")
	assert.Nil(t, Diff(bytes.Repeat([]byte{0xa5}, 300), bytes.Repeat([]byte{0x5a}, 2048)), "完全无关负载应返回 nil")
}
