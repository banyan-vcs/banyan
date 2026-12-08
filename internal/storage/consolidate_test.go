package storage

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

// Consolidate exists for the [small-synth-pack, big-push-pack] pair the
// geometric rule leaves alone: a woven repo's clone closure spans both packs
// and whole-pack direct serve dies (docs/operations/performance.md §3b
// 合笼). The regression: two packs whose union IS the repository must merge
// into one, every object must stay readable, and ExactPackHit must fire for
// the full set — that is the clone fast path coming back.
func TestConsolidateRestoresExactPackHit(t *testing.T) {
	ctx := context.Background()
	big := map[model.OID][]byte{}   // the "push pack": 200 objects
	small := map[model.OID][]byte{} // the "synth pack": 3 objects
	for i := 0; i < 200; i++ {
		oid := model.ObjectOID(model.BlobType, []byte(string(rune('a'+i%26))+string(rune('0'+i%10))+repeatN("push", 64)), model.SHA1)
		big[oid] = []byte(string(rune('a'+i%26)) + string(rune('0'+i%10)) + repeatN("push", 64))
	}
	for i := 0; i < 3; i++ {
		oid := model.ObjectOID(model.BlobType, []byte(repeatN("synth", 32)+string(rune('0'+i))), model.SHA1)
		small[oid] = []byte(repeatN("synth", 32) + string(rune('0'+i)))
	}
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(ctx, "r", model.SHA1))
	svc := NewObjectService(ms, NewLocalShardStore(t.TempDir()), []Node{{ID: "n1", Local: true}}, model.SHA1)
	var buf testBuffer
	require.NoError(t, EncodePack(&buf, big, nil, nil, nil))
	_, err := svc.IngestPack(ctx, "r", buf.Bytes())
	require.NoError(t, err)
	buf = testBuffer{}
	require.NoError(t, EncodePack(&buf, small, nil, nil, nil))
	_, err = svc.IngestPack(ctx, "r", buf.Bytes())
	require.NoError(t, err)

	all := map[model.OID]model.ObjectType{}
	for oid := range big {
		all[oid] = model.BlobType
	}
	for oid := range small {
		all[oid] = model.BlobType
	}
	_, hit := svc.ExactPackHit("r", all)
	require.False(t, hit, "two-pack state must not hit (the premise)")

	res, err := svc.Consolidate(ctx, "r")
	require.NoError(t, err)
	assert.Equal(t, 2, res.PacksBefore)
	assert.Equal(t, 1, res.PacksAfter, "the pair the geometric rule spares merges here")

	packOID, hit := svc.ExactPackHit("r", all)
	assert.True(t, hit, "full-set clone serves verbatim again")
	assert.NotEmpty(t, packOID)
	for oid, want := range all {
		typ, raw, rerr := svc.Raw(ctx, "r", oid)
		require.NoError(t, rerr, "object survives the merge: %s", oid)
		assert.Equal(t, want, typ)
		assert.Equal(t, true, len(raw) > 0)
	}
}

// The dominant-group exception (docs/operations/performance.md §3b 发现⑤
// fix): a [small-synth, big-push] pair whose inputs exceed the group byte
// cap must still merge when the big pack dominates — tryAppendMerge's
// working set is the dominant pack itself, and the split is what kept
// git.git's clone closure spanning two packs with the superset ladder dead.
// cap=1 forces every group over the line; dominance is purely pack size.
func TestConsolidateDominantGroupOverCap(t *testing.T) {
	ctx := context.Background()
	small := map[model.OID][]byte{}
	for i := 0; i < 3; i++ {
		b := []byte(repeatN("synth", 64) + string(rune('0'+i)))
		small[model.ObjectOID(model.BlobType, b, model.SHA1)] = b
	}
	big := map[model.OID][]byte{}
	for i := 0; i < 60; i++ {
		b := []byte(string(rune('a'+i%26)) + repeatN("push", 96) + string(rune('0'+i%10)))
		big[model.ObjectOID(model.BlobType, b, model.SHA1)] = b
	}
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(ctx, "r", model.SHA1))
	svc := NewObjectService(ms, NewLocalShardStore(t.TempDir()), []Node{{ID: "n1", Local: true}}, model.SHA1)
	for _, m := range []map[model.OID][]byte{small, big} {
		var buf testBuffer
		require.NoError(t, EncodePack(&buf, m, nil, nil, nil))
		_, err := svc.IngestPack(ctx, "r", buf.Bytes())
		require.NoError(t, err)
	}
	svc.ConsolidateMaxBytes = 1 // every addition exceeds; only dominance decides
	res, err := svc.Consolidate(ctx, "r")
	require.NoError(t, err)
	assert.Equal(t, 1, res.PacksAfter, "the dominant [synth, push] pair merges past the byte cap")
	for oid := range big {
		_, _, rerr := svc.Raw(ctx, "r", oid)
		require.NoError(t, rerr, "object readable after the capped merge: %s", oid)
	}
}

// SinglePackCover: the zero-enumeration clone rung's probe — one pack
// holding every want answers that pack; a second pack or an outside want
// answers false and the ladder proceeds (发现⑤ fix).
func TestSinglePackCover(t *testing.T) {
	ctx := context.Background()
	full := map[model.OID][]byte{}
	var want model.OID
	for i := 0; i < 20; i++ {
		b := []byte(repeatN("cover", 64) + string(rune('0'+i)))
		oid := model.ObjectOID(model.BlobType, b, model.SHA1)
		full[oid] = b
		if i == 0 {
			want = oid
		}
	}
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(ctx, "r", model.SHA1))
	svc := NewObjectService(ms, NewLocalShardStore(t.TempDir()), []Node{{ID: "n1", Local: true}}, model.SHA1)
	var buf testBuffer
	require.NoError(t, EncodePack(&buf, full, nil, nil, nil))
	_, err := svc.IngestPack(ctx, "r", buf.Bytes())
	require.NoError(t, err)

	pack, ok := svc.SinglePackCover(ctx, "r", []model.OID{want})
	assert.True(t, ok, "single pack covering the want answers")
	assert.NotEmpty(t, pack)

	missing := model.OID("0123456789012345678901234567890123456789")
	_, ok = svc.SinglePackCover(ctx, "r", []model.OID{want, missing})
	assert.False(t, ok, "a want outside the pack misses")

	buf = testBuffer{}
	extra := map[model.OID][]byte{model.ObjectOID(model.BlobType, []byte("second pack"), model.SHA1): []byte("second pack")}
	require.NoError(t, EncodePack(&buf, extra, nil, nil, nil))
	_, err = svc.IngestPack(ctx, "r", buf.Bytes())
	require.NoError(t, err)
	_, ok = svc.SinglePackCover(ctx, "r", []model.OID{want})
	assert.False(t, ok, "two-pack state misses (the union is not one stream)")
}

// state reads the scheduler's two marks for a repository; only the tests
// look, the scheduler itself never needs to.
func (c *consolidator) state(repo string) (scheduled, rerun bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.scheduled[repo], c.rerun[repo]
}

// Consolidate quiescence: a flush arriving under a live serve hold defers
// the merge instead of contending the meta lock under the walk; the last
// serve out re-arms it (发现⑤'s diag dump caught the self-inflicted
// registerAndSwap→PutPack lock).
func TestConsolidateQuiescence(t *testing.T) {
	ctx := context.Background()
	msQ := meta.NewMemoryMetaStore()
	require.NoError(t, msQ.CreateRepo(ctx, "r", model.SHA1))
	svcQ := NewObjectService(msQ, NewLocalShardStore(t.TempDir()), []Node{{ID: "n1", Local: true}}, model.SHA1)
	mk := func(tag string, n int) {
		m := map[model.OID][]byte{}
		for i := 0; i < n; i++ {
			b := []byte(repeatN(tag, 64) + string(rune('0'+i)))
			m[model.ObjectOID(model.BlobType, b, model.SHA1)] = b
		}
		var buf testBuffer
		require.NoError(t, EncodePack(&buf, m, nil, nil, nil))
		_, err := svcQ.IngestPack(ctx, "r", buf.Bytes())
		require.NoError(t, err)
	}
	mk("aaa", 5)
	mk("bbb", 5)

	svcQ.ServeHold("r")
	svcQ.scheduleConsolidate("r")
	sched, again := svcQ.consol.state("r")
	assert.False(t, sched, "no merge spawns under the serve hold")
	assert.True(t, again, "the trigger is remembered")

	svcQ.ServeRelease("r")
	require.Eventually(t, func() bool {
		packs, perr := msQ.ListPacks(ctx, "r")
		return perr == nil && len(packs) == 1
	}, 10*time.Second, 50*time.Millisecond, "the deferred merge runs when the last serve exits")
}

// ConsolidateIfIdle: the link between quiescence and the single-pack rung —
// a clone arriving on a multi-pack repo (a push just landed; the clone's
// own hold defers the background merge) folds the packs inline when it is
// the only serve, so SinglePackCover hits instead of the un-indexed walk.
// A second in-flight serve or AutoConsolidate off must leave packs alone.
func TestConsolidateIfIdle(t *testing.T) {
	ctx := context.Background()
	newSvc := func(t *testing.T) (*ObjectService, *meta.MemoryMetaStore) {
		ms := meta.NewMemoryMetaStore()
		require.NoError(t, ms.CreateRepo(ctx, "r", model.SHA1))
		svc := NewObjectService(ms, NewLocalShardStore(t.TempDir()), []Node{{ID: "n1", Local: true}}, model.SHA1)
		for _, tag := range []string{"one", "two"} {
			m := map[model.OID][]byte{}
			for i := 0; i < 5; i++ {
				b := []byte(repeatN(tag, 64) + string(rune('0'+i)))
				m[model.ObjectOID(model.BlobType, b, model.SHA1)] = b
			}
			var buf testBuffer
			require.NoError(t, EncodePack(&buf, m, nil, nil, nil))
			_, err := svc.IngestPack(ctx, "r", buf.Bytes())
			require.NoError(t, err)
		}
		return svc, ms
	}
	packCount := func(ms *meta.MemoryMetaStore) int {
		packs, err := ms.ListPacks(ctx, "r")
		require.NoError(t, err)
		return len(packs)
	}

	// The only serve, AutoConsolidate on: merges inline.
	svc, ms := newSvc(t)
	svc.AutoConsolidate = true
	svc.ServeHold("r")
	svc.ConsolidateIfIdle(ctx, "r")
	assert.Equal(t, 1, packCount(ms), "the lone clone-shaped serve folds the packs before probing")
	svc.ServeRelease("r")

	// Another serve in flight: leave the packs alone (no swap under its walk).
	svc, ms = newSvc(t)
	svc.AutoConsolidate = true
	svc.ServeHold("r")
	svc.ServeHold("r")
	svc.ConsolidateIfIdle(ctx, "r")
	assert.Equal(t, 2, packCount(ms), "a second in-flight serve defers the inline merge")
	svc.ServeRelease("r")
	svc.ServeRelease("r")

	// AutoConsolidate off: no-op (test determinism contract).
	svc, ms = newSvc(t)
	svc.ServeHold("r")
	svc.ConsolidateIfIdle(ctx, "r")
	assert.Equal(t, 2, packCount(ms), "opt-in only")
	svc.ServeRelease("r")
}

func repeatN(s string, n int) string {
	out := make([]byte, 0, len(s)*n)
	for i := 0; i < n; i++ {
		out = append(out, s...)
	}
	return string(out)
}

// The consolidated repo's steady state: one pack ⊇ every clone's wants —
// PackSupersetHit must find it so the serve streams verbatim instead of
// re-encoding (the extra-objects trade git clients tolerate).
func TestPackSupersetHit(t *testing.T) {
	ctx := context.Background()
	full := map[model.OID][]byte{}
	for i := 0; i < 50; i++ {
		b := []byte(repeatN("sup", 48) + string(rune('0'+i%10)))
		full[model.ObjectOID(model.BlobType, b, model.SHA1)] = b
	}
	subset := map[model.OID]model.ObjectType{}
	i := 0
	for oid := range full {
		if i%3 == 0 { // a strict subset — a clone of some refs, not all
			subset[oid] = model.BlobType
		}
		i++
	}
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(ctx, "r", model.SHA1))
	svc := NewObjectService(ms, NewLocalShardStore(t.TempDir()), []Node{{ID: "n1", Local: true}}, model.SHA1)
	var buf testBuffer
	require.NoError(t, EncodePack(&buf, full, nil, nil, nil))
	_, err := svc.IngestPack(ctx, "r", buf.Bytes())
	require.NoError(t, err)

	packOID, ok := svc.PackSupersetHit("r", subset)
	assert.True(t, ok, "subset wants hit the superset pack")
	assert.NotEmpty(t, packOID)
	_, ok = svc.ExactPackHit("r", subset)
	assert.False(t, ok, "exact equality does not (subset ≠ pack)")

	missing := map[model.OID]model.ObjectType{model.OID("0123456789012345678901234567890123456789"): model.BlobType}
	_, ok = svc.PackSupersetHit("r", missing)
	assert.False(t, ok, "an object outside the pack misses")
}

// The strongest oracle for the append-merged pack: git itself. The writer
// claims the base entry region survives a verbatim prefix copy (OFS_DELTA
// relative offsets) and the fresh header counts base + extras exactly —
// `git index-pack --strict` validates every entry, the trailer hash, and
// the declared count against the file's actual bytes.
func TestAppendMergePackValidToGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git CLI not available")
	}
	ctx := context.Background()
	big := map[model.OID][]byte{}
	for i := 0; i < 60; i++ {
		b := []byte(repeatN("body", 97) + string(rune('0'+i%10)) + repeatN("tail", 31))
		big[model.ObjectOID(model.BlobType, b, model.SHA1)] = b
	}
	root := t.TempDir()
	ms := meta.NewMemoryMetaStore()
	require.NoError(t, ms.CreateRepo(ctx, "r", model.SHA1))
	local := NewLocalShardStore(root)
	svc := NewObjectService(ms, local, []Node{{ID: "n1", Local: true}}, model.SHA1)
	var buf testBuffer
	require.NoError(t, EncodePack(&buf, big, nil, nil, nil))
	_, err := svc.IngestPack(ctx, "r", buf.Bytes())
	require.NoError(t, err)

	// A synth batch: three projected commits persist as their own pack
	// (real OIDs — PutSynthetic content-verifies).
	svc.BeginSynthBatch("r")
	for i := 0; i < 3; i++ {
		when := time.Unix(int64(1700000000+i), 0).UTC()
		pc := &model.AnchoredCommit{
			TreeOID:   model.EmptyTreeOID(model.SHA1),
			Author:    model.Identity{Name: "s", Email: "s@x", When: when},
			Committer: model.Identity{Name: "s", Email: "s@x", When: when},
			Message:   fmt.Sprintf("synth %d\n", i),
		}
		svc.PutSynthetic("r", pc.OID(model.SHA1), model.CommitType, pc.Encode())
	}
	svc.EndSynthBatch("r")
	require.NoError(t, svc.FlushSynthBatch("r"))
	packs, perr := ms.ListPacks(ctx, "r")
	require.NoError(t, perr)
	require.Len(t, packs, 2, "push pack + synth pack before the merge")

	// Consolidate: the dominant push pack copies verbatim, synthetics append.
	res, err := svc.Consolidate(ctx, "r")
	require.NoError(t, err)
	require.Equal(t, 1, res.PacksAfter)

	// Find the merged pack file and let git validate it end to end.
	var packPath string
	require.NoError(t, filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err == nil && strings.HasSuffix(p, ".pack") {
			packPath = p
		}
		return nil
	}))
	require.NotEmpty(t, packPath, "merged pack file on disk")
	out, err := exec.Command("git", "index-pack", "--strict", packPath).CombinedOutput()
	require.NoError(t, err, "git index-pack: %s", out)
}

// TestAppendMergeSQLSharedObjectStaysGitClean pins the ownership-vs-content
// trap: SQLMetaStore.PutPack UPSERTS object rows keyed (repo, oid), so a
// later pack carrying an object a base pack already
// holds RE-POINTS that row: PackObjects(base) then under-reports the base
// file. tryAppendMerge used to dedup against those rows while copying the
// base's entry region verbatim — the shared object rode along AND got
// re-appended as an "extra", so the merged pack's header undercounted its
// real entries. git index-pack rejects that stream ("pack is corrupted
// (SHA1 mismatch)") — a clone-shaped hard failure the demo stack hit for
// real. The memory store keeps per-pack lists, which is why only the SQL
// store reproduces. Oracle: git index-pack --strict over the merged file.
func TestAppendMergeSQLSharedObjectStaysGitClean(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git CLI not available")
	}
	ctx := context.Background()
	root := t.TempDir()
	ms, err := meta.NewSQLiteMetaStore(filepath.Join(root, "meta.db"))
	require.NoError(t, err)
	defer ms.Close()
	require.NoError(t, ms.CreateRepo(ctx, "r", model.SHA1))
	local := NewLocalShardStore(root)
	svc := NewObjectService(ms, local, []Node{{ID: "n1", Local: true}}, model.SHA1)

	// The dominant push pack holds blobs A, B, C.
	mkBlob := func(s string) (model.OID, []byte) {
		b := []byte("shared-shape " + s)
		return model.ObjectOID(model.BlobType, b, model.SHA1), b
	}
	oidA, bA := mkBlob("A")
	oidB, bB := mkBlob("B")
	oidC, bC := mkBlob("C")
	var buf testBuffer
	require.NoError(t, EncodePack(&buf, map[model.OID][]byte{oidA: bA, oidB: bB, oidC: bC}, nil, nil, nil))
	_, err = svc.IngestPack(ctx, "r", buf.Bytes())
	require.NoError(t, err)

	// A synth batch whose object set shares C with the push pack — exactly
	// what a woven rewrite re-rendering an identical tree does. Registering
	// this pack re-points C's row in SQL meta.
	svc.BeginSynthBatch("r")
	svc.PutSynthetic("r", oidC, model.BlobType, bC)
	oidD, bD := mkBlob("D")
	svc.PutSynthetic("r", oidD, model.BlobType, bD)
	svc.EndSynthBatch("r")
	require.NoError(t, svc.FlushSynthBatch("r"))

	// Precondition — the bug's fuel: registering the synth pack re-pointed
	// C's row, so the push pack's meta rows list only A and B while its FILE
	// still carries all three entries.
	packs, err := ms.ListPacks(ctx, "r")
	require.NoError(t, err)
	require.Len(t, packs, 2, "push pack + synth pack")
	var pushRows []model.OID
	for _, p := range packs {
		objs, perr := ms.PackObjects(ctx, "r", p.PackOID)
		require.NoError(t, perr)
		for _, o := range objs {
			if o == oidA {
				pushRows = objs
			}
		}
	}
	require.Len(t, pushRows, 2, "the push pack's meta rows list only A and B")
	require.NotContains(t, pushRows, oidC, "C re-pointed to the synth pack")

	res, err := svc.Consolidate(ctx, "r")
	require.NoError(t, err)
	require.Equal(t, 1, res.PacksAfter)

	var packPath string
	require.NoError(t, filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err == nil && strings.HasSuffix(p, ".pack") {
			packPath = p
		}
		return nil
	}))
	require.NotEmpty(t, packPath, "merged pack file on disk")
	out, err := exec.Command("git", "index-pack", "--strict", packPath).CombinedOutput()
	require.NoError(t, err, "git index-pack: %s", out)

	// Every object must still resolve from storage through the merged pack.
	for oid, content := range map[model.OID][]byte{oidA: bA, oidB: bB, oidC: bC, oidD: bD} {
		_, got, rerr := svc.Raw(ctx, "r", oid)
		require.NoError(t, rerr, "read %s", oid)
		require.Equal(t, content, got, "object %s", oid)
	}
}
