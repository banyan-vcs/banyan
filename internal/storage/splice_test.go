package storage

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// gitIndexPackStrict runs git's indexer with its object checks on — the
// client that sets transfer.fsckObjects. It refuses a pack that lists an
// object twice, which is the shape a splice would have if the copies were
// left in.
func gitIndexPackStrict(t *testing.T, raw []byte) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on this host")
	}
	dir := t.TempDir()
	name := "spliced.pack"
	require.NoError(t, os.WriteFile(filepath.Join(dir, name), raw, 0o644))
	cmd := exec.Command("git", "-C", dir, "-c", "core.autocrlf=false", "index-pack", "--strict", name)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git index-pack --strict: %v\n%s", err, out)
	}
}

// spliced is the closure of everything the repository holds — typed and
// placed as the streaming serve hands it over — with every object placed at
// a chunk of the first group.
func spliced(t *testing.T, svc *ObjectService, want map[model.OID][]byte, at model.OID) ([]byte, bool, error) {
	t.Helper()
	typed := make(map[model.OID]model.ObjectType, len(want))
	placed := make(map[model.OID]model.OID, len(want))
	for oid := range want {
		typed[oid] = model.BlobType
		placed[oid] = at
	}
	var out bytes.Buffer
	ok, err := svc.SpliceClosure(t.Context(), &out, "r", typed, placed)
	return out.Bytes(), ok, err
}

// TestASpliceIsThePackItWasCutFrom (T242): a closure that wants everything
// of a cut pack is served that pack, byte for byte — header, entries,
// trailer. The deltas of every chunk past the first sit on copies of their
// base; the splice leaves the copies out and points each delta back at the
// base's own entry, at the distance the source pack gave it.
func TestASpliceIsThePackItWasCutFrom(t *testing.T) {
	for _, c := range []struct {
		name string
		ref  bool
	}{{"ofs deltas", false}, {"ref deltas", true}} {
		t.Run(c.name, func(t *testing.T) {
			svc, ms, _ := cuttingService(t)
			base := bytes.Repeat([]byte("a base blob of some substance. "), 40)
			raw := handPack(t, base, 90, c.ref)
			path, size := spool(t, raw)
			_, err := svc.IngestPackFile(t.Context(), "r", path, size)
			require.NoError(t, err)
			group, lone := groupOf(t, ms)
			require.GreaterOrEqual(t, len(group), 3)
			require.Zero(t, lone)
			var copied int
			for _, p := range group {
				chunks, err := ms.PackGroup(t.Context(), "r", p.GroupOID)
				require.NoError(t, err)
				require.Len(t, chunks, len(group))
				copied += len(chunks[p.GroupSeq].Copies)
			}
			require.Positive(t, copied, "the fixture crosses chunk boundaries")

			out, ok, err := spliced(t, svc, objectsOf(t, raw), group[0].PackOID)
			require.NoError(t, err)
			require.True(t, ok, "the closure is served by the splice")
			assert.Equal(t, raw, out, "the spliced pack is the source pack, trailer included")
			gitIndexPackStrict(t, raw) // the fixture is a pack git takes
		})
	}
}

// TestASpliceAppendsTheRestOfTheClosure (T242): objects the closure wants
// from packs beside the group follow the spliced pack as whole entries,
// each once. git's strict indexer takes the result: no object is in it
// twice.
func TestASpliceAppendsTheRestOfTheClosure(t *testing.T) {
	svc, ms, _ := cuttingService(t)
	raw, _ := cutReady(t)
	path, size := spool(t, raw)
	_, err := svc.IngestPackFile(t.Context(), "r", path, size)
	require.NoError(t, err)
	svc.ChunkThreshold = -1
	want := objectsOf(t, raw)
	for _, tag := range []string{"one", "two"} {
		small := smallPack(t, tag)
		_, err := svc.IngestPack(t.Context(), "r", small)
		require.NoError(t, err)
		for oid, data := range objectsOf(t, small) {
			want[oid] = data
		}
	}
	group, _ := groupOf(t, ms)

	// Placements as the serve sees them: the group's objects at chunks,
	// the rest at their own packs.
	typed := make(map[model.OID]model.ObjectType, len(want))
	placed := make(map[model.OID]model.OID, len(want))
	i := 0
	for oid := range want {
		typed[oid] = model.BlobType
		placed[oid] = ""
		if i%2 == 0 {
			placed[oid] = group[i%len(group)].PackOID // any placement inside the group touches it
		}
		i++
	}
	var out bytes.Buffer
	ok, err := svc.SpliceClosure(t.Context(), &out, "r", typed, placed)
	require.NoError(t, err)
	require.True(t, ok)
	got := objectsOf(t, out.Bytes())
	assert.Len(t, got, len(want), "every wanted object, each once")
	for oid, data := range want {
		assert.Equal(t, data, got[oid], "object %s", oid)
	}
	gitIndexPackStrict(t, out.Bytes())
}

// TestASpliceDeclinesWhatItShouldNotServe (T242): the splice is off, and
// the closure is left as it was, when less than half of the group is
// wanted — the re-encode sends the closure and nothing else — or when a
// chunk of the group is missing: the deltas of the others point at bases
// only the missing one holds whole.
func TestASpliceDeclinesWhatItShouldNotServe(t *testing.T) {
	svc, ms, _ := cuttingService(t)
	raw, _ := cutReady(t)
	path, size := spool(t, raw)
	_, err := svc.IngestPackFile(t.Context(), "r", path, size)
	require.NoError(t, err)
	group, _ := groupOf(t, ms)
	want := objectsOf(t, raw)

	// A small want: one object of the pack.
	var one model.OID
	for oid := range want {
		one = oid
		break
	}
	_, ok, err := spliced(t, svc, map[model.OID][]byte{one: want[one]}, group[0].PackOID)
	require.NoError(t, err)
	assert.False(t, ok, "a closure that wants almost none of the pack is not served the pack")

	// A chunk gone from the group.
	last := group[len(group)-1]
	require.NoError(t, ms.DropPack(t.Context(), "r", last.PackOID))
	delete(group, len(group)-1)
	_, ok, err = spliced(t, svc, want, group[0].PackOID)
	require.NoError(t, err)
	assert.False(t, ok, "a group a chunk is missing from is not spliced")
}

// newestHead answers the first chunk of the group an ingest just
// registered: the chunk at place 0 that none of the known heads names.
func newestHead(t *testing.T, ms *meta.MemoryMetaStore, known []model.OID) model.OID {
	t.Helper()
	packs, err := ms.ListPacks(t.Context(), "r")
	require.NoError(t, err)
	var head model.OID
	for _, p := range packs {
		if p.GroupSeq == 0 && !slices.Contains(known, p.PackOID) {
			head = p.PackOID
		}
	}
	require.NotEmpty(t, head)
	return head
}

// TestOneGroupPerResponse (T242): a closure over two cut packs is led by
// the group the closure leans on — the one more of its objects are placed
// at — with the other group's objects following whole, each once. One
// response splices one group: an object own in both packs would otherwise
// be in it twice.
func TestOneGroupPerResponse(t *testing.T) {
	svc, ms, _ := cuttingService(t)
	var packs [][]byte
	var heads []model.OID
	for _, text := range []string{"first base blob, with substance. ", "second base blob, with substance. "} {
		pack := handPack(t, bytes.Repeat([]byte(text), 40), 90, false)
		path, size := spool(t, pack)
		_, err := svc.IngestPackFile(t.Context(), "r", path, size)
		require.NoError(t, err)
		heads = append(heads, newestHead(t, ms, heads))
		packs = append(packs, pack)
	}
	want := map[model.OID][]byte{}
	for _, pack := range packs {
		for oid, data := range objectsOf(t, pack) {
			want[oid] = data
		}
	}
	width := svc.Algo.RawWidth()

	// leaning answers the response for a closure with every third object
	// placed at other's chunks and the rest at at's.
	leaning := func(at, other model.OID) []byte {
		typed := make(map[model.OID]model.ObjectType, len(want))
		placed := make(map[model.OID]model.OID, len(want))
		i := 0
		for oid := range want {
			typed[oid] = model.BlobType
			placed[oid] = at
			if i%3 == 0 {
				placed[oid] = other
			}
			i++
		}
		var out bytes.Buffer
		ok, err := svc.SpliceClosure(t.Context(), &out, "r", typed, placed)
		require.NoError(t, err)
		require.True(t, ok)
		raw := out.Bytes()
		got := objectsOf(t, raw)
		assert.Len(t, got, len(want), "every wanted object, each once")
		for oid, data := range want {
			assert.Equal(t, data, got[oid], "object %s", oid)
		}
		gitIndexPackStrict(t, raw)
		return raw
	}
	// The entries of a pack begin after its twelve-byte header and end
	// before its trailer; of the header only the object count differs.
	entries := func(raw []byte) []byte { return raw[12 : len(raw)-width] }

	second := leaning(heads[1], heads[0])
	first := leaning(heads[0], heads[1])
	assert.Equal(t, entries(packs[1]), entries(second)[:len(entries(packs[1]))], "the second group's entries lead the response")
	assert.Equal(t, entries(packs[0]), entries(first)[:len(entries(packs[0]))], "the first's do, when the closure leans that way")
}
