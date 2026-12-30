package cliproto

import (
	"bytes"
	"encoding/binary"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/gitdelta"
	"github.com/banyan-vcs/banyan/internal/model"
)

func sampleResult() *FetchResult {
	big := []byte(strings.Repeat("the quick brown fox jumps over the lazy dog\n", 2048)) // ~88KiB
	small := []byte("hello\n")
	return &FetchResult{
		Branch: "main", Head: "aa" + strings.Repeat("0", 38), Tree: "bb" + strings.Repeat("1", 38),
		Trees: map[string][]byte{"cc" + strings.Repeat("2", 38): []byte("100644 file\x00" + strings.Repeat("3", 40))},
		Blobs: map[string][]byte{
			"dd" + strings.Repeat("4", 38): big,
			"ee" + strings.Repeat("5", 38): small,
		},
		Pending: []string{},
	}
}

// The framing round-trips both ways; the parser sniffs the magic, so the
// client accepts whatever version the server negotiated (the multi-version
// contract: newer client + older server → v1 parses identically).
func TestFrameRoundTripBothVersions(t *testing.T) {
	for _, tc := range []struct {
		name  string
		write func(w *bytes.Buffer, res *FetchResult) error
	}{
		{"v1", func(w *bytes.Buffer, res *FetchResult) error { return WriteV1(w, res, model.SHA1) }},
		{"v2", func(w *bytes.Buffer, res *FetchResult) error { return WriteV2(w, res, model.SHA1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := sampleResult()
			var buf bytes.Buffer
			require.NoError(t, tc.write(&buf, src))
			got, err := Parse(&buf)
			require.NoError(t, err)
			require.Equal(t, src.Branch, got.Branch)
			require.Equal(t, src.Head, got.Head)
			require.Equal(t, src.Tree, got.Tree)
			require.Equal(t, src.Trees, got.Trees)
			require.Equal(t, src.Blobs, got.Blobs)
		})
	}
}

// v2's per-record zlib must actually shrink a compressible payload — the
// whole point of A1 (docs/operations/performance.md §9).
func TestV2Compresses(t *testing.T) {
	src := sampleResult()
	var v1, v2 bytes.Buffer
	require.NoError(t, WriteV1(&v1, src, model.SHA1))
	require.NoError(t, WriteV2(&v2, src, model.SHA1))
	require.Less(t, v2.Len(), v1.Len()/4, "v2 zlib frame should crush the repetitive payload: %d vs %d", v2.Len(), v1.Len())
	// And it is byte-stable: same input, same output (record order sorted).
	var again bytes.Buffer
	require.NoError(t, WriteV2(&again, src, model.SHA1))
	require.Equal(t, v2.Bytes(), again.Bytes())
}

// Delta records round-trip: the frame carries base oid + result size +
// the delta program, and gitdelta.Apply(base, delta) reproduces the
// new blob exactly (the client-side contract of §9 C).
func TestDeltaRecordRoundTrip(t *testing.T) {
	base := []byte(strings.Repeat("line of base content for delta testing\n", 4096)) // ~148KiB
	edited := append(append(append([]byte{}, base[:60000]...), []byte("SMALL EDIT\n")...), base[60000:]...)
	newOID := string(model.ObjectOID(model.BlobType, edited, model.SHA1))
	baseOID := string(model.ObjectOID(model.BlobType, base, model.SHA1))
	delta := gitdelta.Diff(base, edited)
	require.NotNil(t, delta)
	require.Less(t, len(delta), 1024, "a small edit in a big file deltas small")

	src := &FetchResult{
		Branch: "main", Trees: map[string][]byte{}, Blobs: map[string][]byte{baseOID: base},
		Deltas: map[string]Delta{newOID: {Base: baseOID, Size: len(edited), Delta: delta}},
	}
	var buf bytes.Buffer
	require.NoError(t, WriteV2(&buf, src, model.SHA1))
	got, err := Parse(&buf)
	require.NoError(t, err)
	d, ok := got.Deltas[newOID]
	require.True(t, ok)
	require.Equal(t, baseOID, d.Base)
	require.Equal(t, len(edited), d.Size)
	applied, err := gitdelta.Apply(base, d.Delta)
	require.NoError(t, err)
	require.Equal(t, edited, applied, "delta reproduces the new blob byte-for-byte")
}

// A corrupt magic fails loudly — the version sniff is the guard against
// feeding the parser a body that isn't ours.
func TestParseRejectsBadMagic(t *testing.T) {
	_, err := Parse(bytes.NewReader([]byte("not-banyan\nrest")))
	require.Error(t, err)
}

// The header announces what the frame carries — the records per kind and
// the bytes after inflation — and the parser reports it: the totals once,
// then every record as it arrives. A v1 frame carries no deltas, so its
// count is zero whatever the result held.
func TestFrameAnnouncesTotals(t *testing.T) {
	base := []byte(strings.Repeat("line of base content for delta testing\n", 4096))
	edited := append(append(append([]byte{}, base[:60000]...), []byte("SMALL EDIT\n")...), base[60000:]...)
	newOID := string(model.ObjectOID(model.BlobType, edited, model.SHA1))
	baseOID := string(model.ObjectOID(model.BlobType, base, model.SHA1))
	tree := []byte("100644 file\x00" + strings.Repeat("3", 40))
	src := &FetchResult{
		Branch: "main", Pending: []string{"aa" + strings.Repeat("0", 38)},
		Trees:  map[string][]byte{"cc" + strings.Repeat("2", 38): tree},
		Blobs:  map[string][]byte{baseOID: base, "ee" + strings.Repeat("5", 38): []byte("hello\n")},
		Deltas: map[string]Delta{newOID: {Base: baseOID, Size: len(edited), Delta: gitdelta.Diff(base, edited)}},
	}
	wantBytes := int64(len(tree) + len(base) + len("hello\n"))
	var sizes []int
	for _, v2 := range []bool{false, true} {
		var buf bytes.Buffer
		if v2 {
			require.NoError(t, WriteV2(&buf, src, model.SHA1))
		} else {
			require.NoError(t, WriteV1(&buf, src, model.SHA1))
		}
		srcDeltas := 0
		if v2 {
			srcDeltas = 1
			wantBytes += int64(model.SHA1.RawWidth()) + int64(len(binary.AppendUvarint(nil, uint64(len(edited))))) + int64(len(src.Deltas[newOID].Delta))
		}
		var gotHeader [5]int64
		sizes = nil
		got, err := ParseProgress(&buf, &Progress{
			Header: func(trees, blobs, deltas, pending int, bytes int64) {
				gotHeader = [5]int64{int64(trees), int64(blobs), int64(deltas), int64(pending), bytes}
			},
			Record: func(kind byte, size int) { sizes = append(sizes, size) },
		})
		require.NoError(t, err, "v2=%v", v2)
		require.Equal(t, [5]int64{1, 2, int64(srcDeltas), 1, wantBytes}, gotHeader, "v2=%v: the header's totals", v2)
		require.Len(t, sizes, len(src.Trees)+len(src.Blobs)+srcDeltas)
		require.Equal(t, wantBytes, int64(sum(sizes)), "v2=%v: the records add up to the announced bytes", v2)
		require.Len(t, got.Deltas, srcDeltas)
	}

	// An older server wrote neither field: its header spliced onto a real
	// frame's records still parses, the totals come back zero — which the
	// client reads as unknown — and the records report as they arrive.
	var real bytes.Buffer
	require.NoError(t, WriteV2(&real, &FetchResult{Branch: "main", Blobs: map[string][]byte{"ee" + strings.Repeat("5", 38): []byte("hello\n")}}, model.SHA1))
	parts := bytes.SplitN(real.Bytes(), []byte("\n"), 3)
	require.Len(t, parts, 3)
	old := append([]byte{}, parts[0]...)
	old = append(append(old, '\n'), `{"branch":"main","head":"h","tree":"t","algo":"sha1","z":2}`...)
	old = append(append(old, '\n'), parts[2]...)
	var zeroed bool
	sizes = nil
	_, err := ParseProgress(bytes.NewReader(old), &Progress{
		Header: func(trees, blobs, deltas, pending int, bytes int64) {
			zeroed = trees == 0 && blobs == 0 && deltas == 0 && pending == 0 && bytes == 0
		},
		Record: func(kind byte, size int) { sizes = append(sizes, size) },
	})
	require.NoError(t, err)
	require.True(t, zeroed)
	require.Equal(t, []int{len("hello\n")}, sizes)
}

func sum(ns []int) int {
	var n int
	for _, v := range ns {
		n += v
	}
	return n
}
