package storage

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
)

func TestSpoolVerifiedCopy(t *testing.T) {
	body := make([]byte, 300_000)
	for i := range body {
		body[i] = byte(i * 7)
	}
	mk := func(sum []byte) []byte { return append(append([]byte{}, body...), sum...) }

	sum1 := sha1.Sum(body)
	sum256 := sha256.Sum256(body)

	// sha1, good trailer
	var dst bytes.Buffer
	n, got, ok, err := SpoolVerifiedCopy(&dst, bytes.NewReader(mk(sum1[:])), model.SHA1)
	if err != nil || !ok || n != int64(len(body)+20) || got != hex.EncodeToString(sum1[:]) {
		t.Fatalf("sha1 ok path: n=%d ok=%v err=%v got=%s", n, ok, err, got)
	}
	if !bytes.Equal(dst.Bytes(), mk(sum1[:])) {
		t.Fatal("roundtrip bytes differ")
	}

	// sha256, good trailer
	_, got, ok, err = SpoolVerifiedCopy(&bytes.Buffer{}, bytes.NewReader(mk(sum256[:])), model.SHA256)
	if err != nil || !ok || got != hex.EncodeToString(sum256[:]) {
		t.Fatalf("sha256 ok path: ok=%v err=%v", ok, err)
	}

	// corrupt trailer: checksum reported, trailerOK false, no error
	bad := mk(sum1[:])
	bad[len(bad)-1] ^= 0xff
	_, _, ok, err = SpoolVerifiedCopy(&bytes.Buffer{}, bytes.NewReader(bad), model.SHA1)
	if err != nil || ok {
		t.Fatalf("bad trailer: ok=%v err=%v", ok, err)
	}

	// too short
	if _, _, _, err := SpoolVerifiedCopy(&bytes.Buffer{}, bytes.NewReader([]byte("short")), model.SHA1); err == nil ||
		!strings.Contains(err.Error(), "too short") {
		t.Fatalf("short input: err=%v", err)
	}
}

func TestReceivePackRoundtrip(t *testing.T) {
	store := NewLocalShardStore(t.TempDir())
	_, _, _, pack := buildTestPack(t)
	oid := PackChecksum(pack)
	r := func() *bytes.Reader { return bytes.NewReader(pack) }

	if err := store.ReceivePack("r", oid, int64(len(pack)), r(), nil); err != nil {
		t.Fatalf("receive: %v", err)
	}
	f, size, err := store.OpenPack("r", oid)
	if err != nil || size != int64(len(pack)) {
		t.Fatalf("open: err=%v size=%d", err, size)
	}
	got := make([]byte, size)
	if _, err := f.Read(got); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if !bytes.Equal(got, pack) {
		t.Fatal("streamed bytes differ from input")
	}
	if sz, err := store.PackFileSize("r", oid); err != nil || sz != int64(len(pack)) {
		t.Fatalf("PackFileSize: %d %v", sz, err)
	}

	// wrong OID → identity check fails, nothing lands
	if err := store.ReceivePack("r", model.OID(strings.Repeat("f", len(string(oid)))), int64(len(pack)), r(), nil); err == nil ||
		!strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("oid mismatch: err=%v", err)
	}
	// corrupt body → trailer check fails
	corrupt := append([]byte{}, pack...)
	corrupt[len(corrupt)-3] ^= 0xff
	if err := store.ReceivePack("r", oid, int64(len(corrupt)), bytes.NewReader(corrupt), nil); err == nil {
		t.Fatal("corrupt pack accepted")
	}
	// size mismatch (declared Content-Length)
	if err := store.ReceivePack("r", oid, int64(len(pack))-1, r(), nil); err == nil ||
		!strings.Contains(err.Error(), "short copy") {
		t.Fatalf("size mismatch: err=%v", err)
	}
	// leftover temp files must not accumulate
	ents, _ := os.ReadDir(filepath.Join(store.Root, "r", "packs", string(oid)[:2]))
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".recv-") {
			t.Fatalf("temp file leaked: %s", e.Name())
		}
	}
}

// PackChecksum returns the pack's trailer checksum as its OID.
func PackChecksum(pack []byte) model.OID {
	sum := sha1.Sum(pack[:len(pack)-20])
	return model.OID(hex.EncodeToString(sum[:]))
}

func TestDiskCacheStreaming(t *testing.T) {
	c, err := NewDiskPackCache(t.TempDir(), 1<<30)
	if err != nil {
		t.Fatal(err)
	}
	put, err := c.BeginPut("r", model.OID(strings.Repeat("a", 40)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := put.Write([]byte("hello ")); err != nil {
		t.Fatal(err)
	}
	// mid-stream abort leaves nothing behind
	put.Abort()
	if _, ok := c.SizeHit("r", model.OID(strings.Repeat("a", 40))); ok {
		t.Fatal("aborted put is registered")
	}

	oid := model.OID(strings.Repeat("b", 40))
	put, err = c.BeginPut("r", oid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := put.Write([]byte("pack-bytes")); err != nil {
		t.Fatal(err)
	}
	if err := put.Complete(); err != nil {
		t.Fatal(err)
	}
	if size, ok := c.SizeHit("r", oid); !ok || size != 10 {
		t.Fatalf("SizeHit: %d %v", size, ok)
	}
	if raw, ok := c.GetCapped("r", oid, 32<<20); !ok || string(raw) != "pack-bytes" {
		t.Fatalf("GetCapped under cap: %q %v", raw, ok)
	}
	if _, ok := c.GetCapped("r", oid, 4); ok {
		t.Fatal("GetCapped over cap must miss")
	}
	f, size, ok := c.Open("r", oid)
	if !ok || size != 10 {
		t.Fatalf("Open: %d %v", size, ok)
	}
	f.Close()
}

// TestPackTrailerVerifiedAgainstPackOID verifies every pack-read verification
// path checks that the verified trailer equals the requested packOID — not
// just that the received bytes have a self-consistent trailer of some other
// pack.
func TestPackTrailerVerifiedAgainstPackOID(t *testing.T) {
	packA := encodeTestPack(t, "pack-A-content")
	packB := encodeTestPack(t, "pack-B-different-content")
	oidA := PackChecksum(packA)
	oidB := PackChecksum(packB)
	if oidA == oidB {
		t.Fatalf("test packs unexpectedly share OID %s", oidA)
	}

	t.Run("verifyPackBytes", func(t *testing.T) {
		if err := verifyPackBytes(oidA, packB); err == nil {
			t.Fatalf("verifyPackBytes accepted pack %s when asked for %s", oidB, oidA)
		}
	})

	t.Run("verifiedTempPack", func(t *testing.T) {
		if rc, _, err := verifiedTempPack(bytes.NewReader(packB), oidA); err == nil {
			rc.Close()
			t.Fatalf("verifiedTempPack accepted pack %s when asked for %s", oidB, oidA)
		}
	})

	// ScatteredStore.OpenPack with DiskCache and GetPack must reject a
	// holder serving a different valid pack and fall through to the good holder.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(packB)
	}))
	defer badSrv.Close()
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(packA)
	}))
	defer goodSrv.Close()

	badAddr := strings.TrimPrefix(badSrv.URL, "http://")
	goodAddr := strings.TrimPrefix(goodSrv.URL, "http://")

	newScattered := func(t *testing.T, withCache bool) *ScatteredStore {
		t.Helper()
		ss := NewScatteredStore(nil, 2, "quorum")
		ss.healthy = []meta.NodeInfo{
			{ID: "bad", Addr: badAddr},
			{ID: "good", Addr: goodAddr},
		}
		ss.healthyAt = time.Now()
		ss.healthyTTL = time.Hour
		if withCache {
			dc, err := NewDiskPackCache(t.TempDir(), 1<<20)
			if err != nil {
				t.Fatal(err)
			}
			ss.DiskCache = dc
		}
		return ss
	}

	t.Run("OpenPackWithDiskCache", func(t *testing.T) {
		ssCached := newScattered(t, true)
		rc, _, err := ssCached.OpenPack(context.Background(), "r", oidA, []string{"bad", "good"})
		if err != nil {
			t.Fatalf("OpenPack fallback failed: %v", err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, packA) {
			t.Fatalf("OpenPack served wrong pack (got %s want %s)", PackChecksum(got), oidA)
		}
		cached, ok := ssCached.DiskCache.Get("r", oidA)
		if !ok || !bytes.Equal(cached, packA) {
			t.Fatalf("DiskCache holds wrong pack under %s", oidA)
		}
	})

	t.Run("GetPack", func(t *testing.T) {
		ssRaw := newScattered(t, false)
		got, err := ssRaw.GetPack(context.Background(), "r", oidA, []string{"bad", "good"})
		if err != nil {
			t.Fatalf("GetPack fallback failed: %v", err)
		}
		if !bytes.Equal(got, packA) {
			t.Fatalf("GetPack served wrong pack (got %s want %s)", PackChecksum(got), oidA)
		}
	})
}

// TestLocalShardStoreCleanTmpRemovesRecv verifies CleanTmp reclaims aged
// .recv-* files left by ReceivePack in addition to .put-* leftovers, while
// leaving young in-flight temp files and committed packs untouched.
func TestLocalShardStoreCleanTmpRemovesRecv(t *testing.T) {
	store := NewLocalShardStore(t.TempDir())
	shardDir := filepath.Join(store.Root, "r", "packs", "aa")
	if err := os.MkdirAll(shardDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile := func(name string, size int, age time.Duration) string {
		p := filepath.Join(shardDir, name)
		if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
			t.Fatal(err)
		}
		if age > 0 {
			past := time.Now().Add(-age)
			if err := os.Chtimes(p, past, past); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	oldPut := writeFile(".put-stale", 10, 5*time.Minute)
	oldRecv := writeFile(".recv-stale", 25, 5*time.Minute)
	youngRecv := writeFile(".recv-inflight", 40, 0)
	livePack := writeFile("pack-aa11111111111111111111111111111111111111.pack", 50, 5*time.Minute)

	removed, reclaimed, err := store.CleanTmp("r", time.Minute)
	if err != nil {
		t.Fatalf("CleanTmp: %v", err)
	}
	if removed != 2 || reclaimed != 35 {
		t.Fatalf("CleanTmp = (%d, %d), want (2, 35)", removed, reclaimed)
	}
	for _, gone := range []string{oldPut, oldRecv} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("expected %s to be removed", gone)
		}
	}
	for _, kept := range []string{youngRecv, livePack} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected %s to remain: %v", kept, err)
		}
	}
}

// TestSpoolDirHoldsUnregisteredBytes pins the one directory the receiving
// pipeline parks unregistered pack bytes in (docs/storage/distribution.md
// §4.3): files and directories the pipeline creates land under the
// configured directory, and an empty setting returns to the system default.
func TestSpoolDirHoldsUnregisteredBytes(t *testing.T) {
	SetSpoolDir("")
	defer SetSpoolDir("")
	dir := filepath.Join(t.TempDir(), "spool")
	SetSpoolDir(dir)

	f, err := CreateSpool("banyan-push-*.pack")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(f.Name()) != dir {
		f.Close()
		t.Fatalf("spool file landed in %s, want %s", filepath.Dir(f.Name()), dir)
	}
	f.Close()
	sub, err := SpoolTempDir("banyan-import-*")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(sub) != dir {
		t.Fatalf("spool directory landed in %s, want %s", filepath.Dir(sub), dir)
	}

	// The cache-less gateway's whole-pack read spools there too.
	pack := encodeTestPack(t, "spooled-on-read")
	rc, _, err := verifiedTempPack(bytes.NewReader(pack), PackChecksum(pack))
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := rc.(*tempPackFile); !ok || filepath.Dir(c.name) != dir {
		t.Fatalf("verified read landed in %v, want %s", rc, dir)
	}
	rc.Close()

	SetSpoolDir("")
	f, err = CreateSpool("banyan-push-*.pack")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if dirOf := filepath.Dir(f.Name()); dirOf != dir && !strings.Contains(dirOf, os.TempDir()) && dirOf != os.TempDir() {
		t.Fatalf("cleared setting: spool file landed in %s, want the system temporary directory", dirOf)
	}
}
