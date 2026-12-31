package cli

// The progress line's contract (docs/client/cli.md §5): stderr only, quiet
// while quick, one line per phase with a heartbeat where the line cannot be
// rewritten, a live line where it can, and a note when a shown phase fails.
// The clock is injected, so every line here is exact.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/cliproto"
)

// line is a buffer the ticker goroutine may write to: reads lock too.
type line struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *line) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *line) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// clock is a frozen clock the test advances by hand.
type clock struct {
	now time.Time
}

func (c *clock) at() time.Time { return c.now }

func (c *clock) after(d time.Duration) { c.now = c.now.Add(d) }

// noTicker keeps the goroutine out of the exact-output tests.
func noTicker(t *testing.T) {
	t.Helper()
	old := progressTick
	progressTick = 0
	t.Cleanup(func() { progressTick = old })
}

func newTestReporter(mode progressMode, live bool, w *line) (*reporter, *clock) {
	r := newReporter(w)
	r.mode = mode
	r.live = live
	c := &clock{now: time.Unix(1_700_000_000, 0)}
	r.now = c.at
	return r, c
}

func TestProgressModeResolution(t *testing.T) {
	type mode struct {
		flag, env string
		want      progressMode
		bad       bool
	}
	for _, m := range []mode{
		{want: progressAuto},
		{env: "auto", want: progressAuto},
		{env: "ALWAYS", want: progressAlways},
		{env: " never ", want: progressNever},
		{flag: "always", env: "never", want: progressAlways}, // the flag wins
		{env: "sometimes", bad: true},
		{flag: "on", env: "never", bad: true},
	} {
		got, err := resolveProgressMode(m.flag, m.env)
		if m.bad {
			require.Error(t, err, "flag %q env %q", m.flag, m.env)
			continue
		}
		require.NoError(t, err)
		assert.Equal(t, m.want, got, "flag %q env %q", m.flag, m.env)
	}
}

func TestProgressFlagThroughRun(t *testing.T) {
	// A bad mode is a usage error before anything runs.
	var out, errb strings.Builder
	code := Run([]string{"--progress", "sometimes", "status"}, &out, &errb)
	assert.Equal(t, 2, code)
	assert.True(t, strings.HasPrefix(errb.String(), "error: --progress: "), "stderr=%q", errb.String())

	// The three modes parse anywhere on the line, single-dash legacy included:
	// the status load that follows is the proof the flag itself passed.
	for _, args := range [][]string{
		{"--progress", "never", "status"},
		{"--progress=always", "status"},
		{"-progress", "auto", "status"},
	} {
		var out, errb strings.Builder
		code := Run(args, &out, &errb)
		assert.Equal(t, 2, code, "%v", args)
		assert.NotContains(t, errb.String(), "unknown flag", "%v", args)
		assert.NotContains(t, errb.String(), "progress", "%v: the mode itself is accepted", args)
	}
}

func TestProgressWrittenLines(t *testing.T) {
	noTicker(t)
	w := &line{}
	r, c := newTestReporter(progressAlways, false, w)
	r.commandIs("banyan clone")

	// A count with its total, and the bytes behind it.
	p := r.startCount("receiving objects", "received", "objects", 1234)
	require.Equal(t, "clone: receiving objects 0 of 1,234 objects (0%) · 0s\n", w.text())
	p.add(456)
	p.addBytes(4<<20 + 1<<19) // 4.5 MiB
	c.after(5 * time.Second)
	r.onTick()
	assert.Equal(t, "clone: receiving objects 0 of 1,234 objects (0%) · 0s\n"+
		"clone: receiving objects 456 of 1,234 objects (36%) · 4.5 MB · 921.6 KB/s · 5s\n", w.text())
	p.done()
	assert.Equal(t, "clone: received 456 objects · 4.5 MB in 5s\n", lastLines(w, 1),
		"the closing line carries the figures")

	// Bytes whose total arrives later: each chunk's frame is measured before it is sent.
	w = &line{}
	r, c = newTestReporter(progressAlways, false, w)
	r.commandIs("banyan commit")
	p = r.startBytes("uploading", "uploaded", -1)
	p.add(1 << 20)
	c.after(heartbeatEvery)
	r.onTick()
	p.setTotal(4 << 20)
	c.after(heartbeatEvery)
	r.onTick()
	assert.Equal(t, "commit: uploading 0 B · 0s\n"+
		"commit: uploading 1.0 MB · 204.8 KB/s · 5s\n"+
		"commit: uploading 1.0 MB of 4.0 MB (25%) · 102.4 KB/s · 10s\n", w.text())
	p.done()
	assert.Equal(t, "commit: uploaded 1.0 MB in 10s\n", lastLines(w, 1))

	// A count with no total announced.
	w = &line{}
	r, _ = newTestReporter(progressAlways, false, w)
	r.commandIs("banyan fetch-objects")
	p = r.startCount("fetching large blobs", "fetched large blobs", "objects", -1)
	p.add(17)
	p.done()
	assert.Equal(t, "fetch-objects: fetching large blobs 0 objects · 0s\n"+
		"fetch-objects: fetched large blobs 17 objects in 0s\n", w.text(),
		"a phase without a total counts what it got")
}

func TestProgressWaits(t *testing.T) {
	noTicker(t)
	w := &line{}
	r, c := newTestReporter(progressAlways, false, w)
	r.commandIs("banyan merge-request merge")

	// A bounded wait names its limit.
	p := r.request(http.MethodPost, "/api/v1/merge-requests/3/merge", 60*time.Second)
	c.after(heartbeatEvery)
	r.onTick()
	// An unbounded one says so; an approval window counts down from its start.
	p.done()
	p = r.startWait("waiting for the server", "GET /api/v1/fetch-trees", 0)
	p.done()
	p = r.startWindow("waiting for approval", 5*time.Minute)
	c.after(28 * time.Second)
	r.onTick()
	p.done()
	assert.Equal(t, "merge-request merge: waiting for the server · POST /api/v1/merge-requests/3/merge · 0s of 1:00\n"+
		"merge-request merge: waiting for the server · POST /api/v1/merge-requests/3/merge · 5s of 1:00\n"+
		"merge-request merge: waiting for the server · GET /api/v1/fetch-trees · 0s · no timeout\n"+
		"merge-request merge: waiting for approval · 5:00 left of 5:00\n"+
		"merge-request merge: waiting for approval · 4:32 left of 5:00\n", w.text(),
		"a wait never writes a closing line")
}

func TestProgressQuietWhileQuick(t *testing.T) {
	noTicker(t)
	w := &line{}
	r, c := newTestReporter(progressAuto, false, w)
	r.commandIs("banyan clone")

	// Inside the grace period nothing shows, closing line included.
	p := r.startCount("receiving objects", "received", "objects", 3)
	p.add(3)
	c.after(phaseGrace - time.Millisecond)
	r.onTick()
	p.done()
	assert.Empty(t, w.text())

	// Past it the line shows, repeats as a heartbeat, and closes.
	p = r.startBytes("receiving objects", "received", 100)
	c.after(phaseGrace)
	r.onTick()
	c.after(heartbeatEvery - time.Second)
	r.onTick()
	c.after(time.Second)
	r.onTick()
	p.add(100)
	p.done()
	assert.Equal(t, "clone: receiving objects 0 B of 100 B (0%) · 0s\n"+
		"clone: receiving objects 0 B of 100 B (0%) · 5s\n"+
		"clone: received 100 B in 5s\n", w.text())

	// A request waits longer than a data phase before it shows.
	p = r.request(http.MethodGet, "/api/v1/repos", 60*time.Second)
	c.after(phaseGrace)
	r.onTick()
	assert.Equal(t, 3, strings.Count(w.text(), "\n"), "still inside the request grace")
	c.after(requestGrace - phaseGrace)
	r.onTick()
	assert.Equal(t, 4, strings.Count(w.text(), "\n"))
	p.done()

	// Never is silence whatever the clock says.
	r.setMode(progressNever)
	p = r.startWait("waiting for approval", "", 0)
	c.after(time.Hour)
	r.onTick()
	assert.Same(t, noPhase, p)
	p.done()
	assert.Equal(t, 4, strings.Count(w.text(), "\n"))
}

func TestProgressRequestYieldsToAPhase(t *testing.T) {
	noTicker(t)
	w := &line{}
	r, _ := newTestReporter(progressAlways, false, w)
	r.commandIs("banyan x")
	p := r.startBytes("uploading", "uploaded", 10)
	// The upload reports its own bytes: the request under it keeps quiet.
	assert.Same(t, noPhase, r.request(http.MethodPost, "/api/v1/objects/content", 60*time.Second))
	p.done()
	assert.Equal(t, "x: uploading 0 B of 10 B (0%) · 0s\nx: uploaded 0 B in 0s\n", w.text())
}

func TestProgressLiveLine(t *testing.T) {
	noTicker(t)
	w := &line{}
	r, c := newTestReporter(progressAlways, true, w)
	r.width = 30
	r.commandIs("banyan clone")

	p := r.startCount("writing files", "wrote", "files", 1200)
	// One line, cut to the terminal, held between carriage returns.
	assert.Equal(t, "\rclone: writing files 0 of 1,2…", w.text())
	p.add(300)
	c.after(time.Second)
	p.add(1) // past the refresh: repainted in place, the same width
	assert.Equal(t, "\rclone: writing files 0 of 1,2…\rclone: writing files 301 of 1…", w.text())
	after := w.text()
	p.done()
	// Cleared to the last column, and no closing line on a terminal.
	assert.Equal(t, after+"\r"+strings.Repeat(" ", 30)+"\r", w.text())
}

func TestProgressStoppedNote(t *testing.T) {
	noTicker(t)
	w := &line{}
	r, c := newTestReporter(progressAlways, false, w)
	r.commandIs("banyan commit")
	old := prog
	prog = r // cmdErr reads the invocation's reporter
	t.Cleanup(func() { prog = old })
	p := r.startBytes("uploading", "uploaded", 4<<20)
	p.add(1 << 20)
	c.after(3 * time.Second)
	err := errors.New("connection reset")
	p.end(&err)
	assert.Equal(t, "commit: uploading 0 B of 4.0 MB (0%) · 0s\n", w.text(),
		"a failed phase writes no closing line")

	// cmdErr says where it stopped, once, and keeps the exit code.
	var out strings.Builder
	code := cmdErr(&out, &netError{err})
	assert.Equal(t, 3, code)
	assert.Equal(t, "note: stopped while uploading (1.0 MB of 4.0 MB (25%) · 341.3 KB/s · 3s)\nnetwork error: connection reset\n", out.String())
	code = cmdErr(&out, &netError{err})
	assert.Equal(t, "note: stopped while uploading (1.0 MB of 4.0 MB (25%) · 341.3 KB/s · 3s)\nnetwork error: connection reset\nnetwork error: connection reset\n", out.String(),
		"the note is not repeated")

	// A phase that never showed earns no note.
	w = &line{}
	r, _ = newTestReporter(progressAuto, false, w)
	p = r.startWait("waiting for the server", "", 0)
	e2 := errors.New("refused")
	p.end(&e2)
	out.Reset()
	cmdErr(&out, &netError{e2})
	assert.Equal(t, "network error: refused\n", out.String())
}

func TestProgressNilSafe(t *testing.T) {
	var absent *reporter
	assert.Same(t, noPhase, absent.startWait("x", "", 0))
	assert.Same(t, noPhase, absent.request(http.MethodGet, "/", 0))
	absent.setMode(progressNever)
	absent.commandIs("banyan x")
	absent.stopped(nil)

	var p *phase
	p.add(1)
	p.set(1)
	p.addBytes(1)
	p.setTotal(1)
	p.say("x")
	p.until(time.Now())
	p.done()
	e := errors.New("x")
	p.end(&e)
}

func TestProgressHeartbeatRunsOnItsOwn(t *testing.T) {
	// The real clock and the real ticker, shrunk: a wait repeats its line
	// while it lasts and stops the moment it ends.
	oldTick, oldGrace, oldEvery := progressTick, phaseGrace, heartbeatEvery
	progressTick, phaseGrace, heartbeatEvery = 2*time.Millisecond, 2*time.Millisecond, 4*time.Millisecond
	t.Cleanup(func() { progressTick, phaseGrace, heartbeatEvery = oldTick, oldGrace, oldEvery })

	w := &line{}
	r := newReporter(w)
	r.setMode(progressAlways)
	r.commandIs("banyan login")
	p := r.startWait("waiting for approval", "", 0)
	deadline := time.Now().Add(2 * time.Second)
	for strings.Count(w.text(), "\n") < 3 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	assert.GreaterOrEqual(t, strings.Count(w.text(), "\n"), 3, "the heartbeat repeats: %q", w.text())
	assert.True(t, strings.HasPrefix(w.text(), "login: waiting for approval · 0s · no timeout\n"), "%q", w.text())
	r.mu.Lock()
	ticking := r.ticking
	r.mu.Unlock()
	require.True(t, ticking)
	p.done()
	r.mu.Lock()
	ticking = r.ticking
	r.mu.Unlock()
	assert.False(t, ticking, "the clock stops with the phase")
	settled := strings.Count(w.text(), "\n")
	time.Sleep(30 * time.Millisecond)
	assert.Equal(t, settled, strings.Count(w.text(), "\n"), "nothing after the phase ends")
}

// A request in flight is a wait that names its method, path and the
// client's limit; the raw client, which streams, has no limit to name.
// The server holds each request until released, so the line is read while
// the request is still out.
func TestProgressRequestInFlight(t *testing.T) {
	noTicker(t)
	entered, release := make(chan struct{}, 1), make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	}))
	defer srv.Close()
	old := prog
	t.Cleanup(func() { prog = old })
	c := newClient(srv.URL)
	done := make(chan error, 1)
	get := func() {
		go func() {
			resp, err := c.do(http.MethodGet, "/api/v1/repos", nil, "")
			if err == nil {
				resp.Body.Close()
			}
			done <- err
		}()
	}

	// Auto: quiet inside the request grace, a line once it has outlasted it.
	w := &line{}
	r, clk := newTestReporter(progressAuto, false, w)
	prog = r
	r.commandIs("banyan pull")
	get()
	<-entered
	clk.after(requestGrace - time.Millisecond)
	r.onTick()
	assert.Empty(t, w.text())
	clk.after(time.Millisecond)
	r.onTick()
	assert.Equal(t, "pull: waiting for the server · GET /api/v1/repos · 2s of 1:00\n", w.text())
	release <- struct{}{}
	require.NoError(t, <-done)
	assert.Equal(t, 1, strings.Count(w.text(), "\n"), "a wait has no closing line")

	// Always: the line opens with the request, whatever the clock.
	w = &line{}
	r, _ = newTestReporter(progressAlways, false, w)
	prog = r
	r.commandIs("banyan pull")
	go func() {
		resp, err := c.postRawOn(c.raw, "/api/v1/commit", map[string]any{"a": 1})
		if err == nil {
			resp.Body.Close()
		}
		done <- err
	}()
	<-entered
	assert.Equal(t, "pull: waiting for the server · POST /api/v1/commit · 0s · no timeout\n", w.text())
	release <- struct{}{}
	require.NoError(t, <-done)
	assert.Equal(t, 1, strings.Count(w.text(), "\n"))
}

// The retry after a 401 is silent by design; the line says the session is
// being renewed, and over what.
func TestProgressReauthSaysSo(t *testing.T) {
	noTicker(t)
	isolateConfig(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	}))
	defer srv.Close()
	// A stored SSH session for a port nothing answers on: the mint fails
	// at once and the 401 stands.
	putCred(srv.URL, credential{User: "alice", Token: "banyan_old", Method: "ssh", SSHAddr: "127.0.0.1:1", Expires: time.Now().Add(time.Hour).Unix()})
	c := newClient(srv.URL)
	w := &line{}
	r, _ := newTestReporter(progressAlways, false, w)
	old := prog
	prog = r
	t.Cleanup(func() { prog = old })
	r.commandIs("banyan pull")

	resp, err := c.do(http.MethodGet, "/api/v1/repos", nil, "")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, int32(1), calls.Load(), "nothing to mint with: no retry")
	// The SSH phase of the mint may follow when the machine has a key or
	// an agent for it to try with; without either the mint gives up first.
	lines := strings.Split(strings.TrimSuffix(w.text(), "\n"), "\n")
	require.GreaterOrEqual(t, len(lines), 2)
	assert.Equal(t, []string{
		"pull: waiting for the server · GET /api/v1/repos · 0s of 1:00",
		"pull: renewing the session · over SSH · 0s · no timeout",
	}, lines[:2])
	for _, l := range lines[2:] {
		assert.Equal(t, "pull: connecting over SSH · 127.0.0.1:1 · 0s of 15s", l)
	}
	assert.LessOrEqual(t, len(lines), 3)
}

// putObjects totals each chunk's frame as it is built and counts the bytes
// the transport takes, so the line and the result's suffix are the wire's
// own measure — two chunks here, shrunk to force the split. The server
// photographs the phase as each chunk arrives, body read whole: the total
// must already hold that chunk, the count every byte sent so far.
func TestProgressPutObjectsCountsTheWire(t *testing.T) {
	noTicker(t)
	w := &line{}
	r, _ := newTestReporter(progressAlways, false, w)
	oldProg, oldChunk := prog, putChunkBytes
	prog = r
	putChunkBytes = 3000
	t.Cleanup(func() { prog, putChunkBytes = oldProg, oldChunk })
	r.commandIs("banyan commit")

	type seen struct{ total, count int64 }
	var atRequest []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		r.mu.Lock()
		atRequest = append(atRequest, seen{r.cur.total, r.cur.count})
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	}))
	defer srv.Close()

	objs := []cliproto.ObjectRecord{
		{OID: strings.Repeat("a", 40), Type: "blob", Data: bytes.Repeat([]byte("alpha "), 400)},
		{OID: strings.Repeat("b", 40), Type: "blob", Data: bytes.Repeat([]byte("beta "), 300)},
	}
	var first, second bytes.Buffer
	require.NoError(t, cliproto.WriteObjectsFrame(&first, "r", "sha1", objs[:1]))
	require.NoError(t, cliproto.WriteObjectsFrame(&second, "r", "sha1", objs[1:]))
	wire := int64(first.Len() + second.Len())

	c := newClient(srv.URL)
	c.caps = &serverCaps{Features: []string{"objects-frame"}}
	require.NoError(t, c.putObjects("r", objs))
	assert.Equal(t, []seen{{int64(first.Len()), int64(first.Len())}, {wire, wire}}, atRequest)
	assert.Equal(t, fmt.Sprintf("commit: uploading 0 B · 0s\ncommit: uploaded %s in 0s\n", humanBytes(wire)), w.text())
	assert.Equal(t, fmt.Sprintf(" — %s in 0s", humanBytes(wire)), prog.suffix())
}

func TestProgressFormatting(t *testing.T) {
	assert.Equal(t, "0", group(0))
	assert.Equal(t, "999", group(999))
	assert.Equal(t, "1,000", group(1000))
	assert.Equal(t, "1,234,567", group(1234567))
	assert.Equal(t, "-1,234", group(-1234))
	assert.Equal(t, "0%", percent(0, 10))
	assert.Equal(t, "36%", percent(456, 1234))
	assert.Equal(t, "99%", percent(999, 1000))
	assert.Equal(t, "100%", percent(1000, 1000))
	assert.Equal(t, "100%", percent(1001, 1000))
	assert.Equal(t, "0s", fmtDuration(-time.Second))
	assert.Equal(t, "59s", fmtDuration(59*time.Second))
	assert.Equal(t, "1:00", fmtDuration(60*time.Second))
	assert.Equal(t, "4:32", fmtDuration(272*time.Second))
	assert.Equal(t, "1:02:03", fmtDuration(time.Hour+2*time.Minute+3*time.Second))
	assert.Equal(t, "file", nounFor(1, "files"))
	assert.Equal(t, "files", nounFor(0, "files"))
	assert.Equal(t, "objects", nounFor(2, "objects"))
}

func lastLines(l *line, n int) string {
	lines := strings.Split(strings.TrimSuffix(l.text(), "\n"), "\n")
	if len(lines) <= n {
		return l.text()
	}
	return strings.Join(lines[len(lines)-n:], "\n") + "\n"
}
