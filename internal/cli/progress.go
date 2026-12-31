package cli

// progress.go — what a slow command shows while it works (docs/client/cli.md §5).
//
// Everything here lands on stderr. stdout keeps only results, so --json,
// --jq and every script reading the output see exactly what they saw before.
//
// A phase that ends inside the grace period prints nothing: a quick clone
// stays as quiet as it always was. Past the grace period a terminal gets one
// live line, rewritten in place and cleared at the end; a pipe, a CI log or
// an agent gets the phase line and then a heartbeat every few seconds — a log
// always says the command is alive and how far it got. When a phase that
// showed ends in an error, cmdErr says which one, with its last figures.
//
// --progress (or BANYAN_PROGRESS) picks the mode: auto is the above, always
// shows every phase at once wherever stderr goes, never is silence.

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"
)

type progressMode int

const (
	progressAuto   progressMode = iota // live on a terminal, phase lines and a heartbeat elsewhere
	progressAlways                     // every phase line at once, wherever stderr goes
	progressNever                      // silence
)

func parseProgressMode(s string) (progressMode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "auto":
		return progressAuto, nil
	case "always":
		return progressAlways, nil
	case "never":
		return progressNever, nil
	}
	return progressAuto, fmt.Errorf("want auto, always or never")
}

// resolveProgressMode: the flag wins over BANYAN_PROGRESS; neither is auto.
func resolveProgressMode(flag, env string) (progressMode, error) {
	if strings.TrimSpace(flag) != "" {
		return parseProgressMode(flag)
	}
	return parseProgressMode(env)
}

// The clock behind the display. Vars so the tests can shrink them.
var (
	phaseGrace     = 500 * time.Millisecond // a phase shows once it has run this long
	requestGrace   = 2 * time.Second        // ...an in-flight request: most calls answer at once
	heartbeatEvery = 5 * time.Second        // the line repeats this often when it cannot be rewritten
	progressTick   = 250 * time.Millisecond // the ticker behind grace, heartbeat and the live seconds
	liveRefresh    = 100 * time.Millisecond // the live line's minimum spacing
	detailRefresh  = time.Second            // a changed detail repaints a written line no sooner
)

// prog is this invocation's reporter; Run resets it. Nil between invocations
// and in tests that build clients directly — every method is nil-safe.
var prog *reporter

type unit int

const (
	unitCount unit = iota // n of total nouns, optionally with the bytes behind them
	unitBytes             // n of total bytes, at a rate
	unitWait              // an indeterminate wait, with its limit when it has one
	unitStep              // a step with no measure but time, closed by a line of its own
)

// phase is one named step of a command. A nil *phase, and one made by a nil
// or silenced reporter, does nothing.
type phase struct {
	r        *reporter
	name     string
	past     string // the closing line's verb; empty: no closing line
	unit     unit
	noun     string
	total    int64 // < 0: not announced
	count    int64
	bytes    int64 // a count phase's second figure
	detail   string
	limit    time.Duration
	deadline time.Time
	grace    time.Duration
	began    time.Time
	shown    bool
	ended    bool
}

// reporter owns the one progress line of an invocation.
type reporter struct {
	w     io.Writer
	mode  progressMode
	live  bool // the line is rewritten in place (a terminal)
	width int  // terminal columns; 0: unknown
	now   func() time.Time

	mu      sync.Mutex
	command string // the running command's name: "clone", "stack commit"
	cur     *phase
	shown   int // columns of the live line on the terminal
	last    time.Time
	ticking bool
	halt    chan struct{}
	failed  *phase // the phase an error ended, for cmdErr's note
	moved   int64  // bytes the phases carried: a result line ends with it
	began   time.Time
}

// newReporter reads the terminal behind w: only a terminal gets the live
// line, and only as wide as it is.
func newReporter(w io.Writer) *reporter {
	r := &reporter{w: w, mode: progressAuto, now: time.Now, began: time.Now()}
	if f, ok := w.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		r.live = true
		if cols, _, err := term.GetSize(int(f.Fd())); err == nil && cols > 1 {
			r.width = cols - 1
		}
	}
	return r
}

func (r *reporter) setMode(mode progressMode) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.mode = mode
	r.mu.Unlock()
}

// commandIs names the lines after the command that is running (the path
// cobra reports, without the root: "clone", "stack commit").
func (r *reporter) commandIs(path string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.command = strings.TrimPrefix(path, "banyan ")
	r.mu.Unlock()
}

var noPhase = &phase{}

// startCount begins "n of total nouns" (total < 0 when not announced).
func (r *reporter) startCount(name, past, noun string, total int64) *phase {
	p := &phase{unit: unitCount, noun: noun, total: total}
	return r.begin(name, past, p)
}

// startBytes begins a transfer measured in bytes (total < 0 when not announced).
func (r *reporter) startBytes(name, past string, total int64) *phase {
	return r.begin(name, past, &phase{unit: unitBytes, total: total})
}

// startWait begins a step with no measure but time. limit is the deadline
// the code actually enforces (0: none), so the line can say whether the
// wait is bounded at all.
func (r *reporter) startWait(name, detail string, limit time.Duration) *phase {
	return r.begin(name, "", &phase{unit: unitWait, detail: detail, limit: limit})
}

// startStep begins a step that is work rather than a wait — a segment
// pushed — which closes with its past tense and how long it took.
func (r *reporter) startStep(name, past string) *phase {
	return r.begin(name, past, &phase{unit: unitStep})
}

// startWindow begins a wait that ends at a fixed moment, counted down on
// the line: an approval window rather than a request's timeout.
func (r *reporter) startWindow(name string, window time.Duration) *phase {
	if r == nil || r.silent() {
		return noPhase
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	p := &phase{unit: unitWait}
	p.deadline = r.now().Add(window)
	r.lockedBegin(name, "", p)
	return p
}

// request is the wait for one HTTP exchange. A phase already on the line
// keeps it — an upload or a frame download reports its own bytes — and the
// request wait has the longer grace: nearly every call answers at once.
func (r *reporter) request(method, path string, limit time.Duration) *phase {
	if r == nil || r.silent() {
		return noPhase
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cur != nil {
		return noPhase
	}
	p := &phase{unit: unitWait, detail: method + " " + path, limit: limit, grace: requestGrace}
	r.lockedBegin("waiting for the server", "", p)
	return p
}

func (r *reporter) silent() bool {
	if r == nil {
		return true
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.mode == progressNever || r.w == nil
}

func (r *reporter) begin(name, past string, p *phase) *phase {
	if r == nil || r.silent() {
		return noPhase
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lockedBegin(name, past, p)
	return p
}

// lockedBegin installs p as the line's phase; mu is held.
func (r *reporter) lockedBegin(name, past string, p *phase) {
	p.r, p.name, p.past = r, name, past
	if p.grace == 0 {
		p.grace = phaseGrace
	}
	if p.total == 0 && p.unit != unitWait {
		p.total = -1
	}
	p.began = r.now()
	// A phase left open by an earlier error would hold the line forever.
	if r.cur != nil {
		r.lockedClear()
	}
	r.cur = p
	// The clock is optional: the deterministic tests drive onTick by hand.
	if !r.ticking && progressTick > 0 {
		r.ticking = true
		r.halt = make(chan struct{})
		go r.tickLoop(r.halt)
	}
	if r.mode == progressAlways {
		r.lockedPaint()
	}
}

func (r *reporter) tickLoop(halt chan struct{}) {
	t := time.NewTicker(progressTick)
	defer t.Stop()
	for {
		select {
		case <-halt:
			return
		case <-t.C:
			r.onTick()
		}
	}
}

// onTick is the clock's turn: shows a phase once past its grace, keeps a
// live line's seconds moving, and repeats a written line as a heartbeat.
func (r *reporter) onTick() {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.cur
	if p == nil || r.mode == progressNever {
		return
	}
	now := r.now()
	if r.mode != progressAlways && now.Sub(p.began) < p.grace {
		return
	}
	if r.live {
		if now.Sub(r.last) >= liveRefresh {
			r.lockedPaint()
		}
		return
	}
	if !p.shown || now.Sub(r.last) >= heartbeatEvery {
		r.lockedPaint()
	}
}

// lockedPaint writes the phase's line; mu is held.
func (r *reporter) lockedPaint() {
	p := r.cur
	if p == nil {
		return
	}
	text := r.command + ": " + strings.Join(p.parts(r.now()), " · ")
	if r.live {
		line := []rune(text)
		if r.width > 0 && len(line) > r.width {
			line = append(line[:r.width-1], '…')
		}
		pad := ""
		if r.shown > len(line) {
			pad = strings.Repeat(" ", r.shown-len(line))
		}
		fmt.Fprintf(r.w, "\r%s%s", string(line), pad)
		r.shown = len(line)
	} else {
		fmt.Fprintln(r.w, text)
	}
	p.shown = true
	r.last = r.now()
}

// lockedClear wipes the live line; mu is held.
func (r *reporter) lockedClear() {
	if r.live && r.shown > 0 {
		fmt.Fprintf(r.w, "\r%s\r", strings.Repeat(" ", r.shown))
	}
	r.shown = 0
}

// parts is the line after the command's name, as of now.
func (p *phase) parts(now time.Time) []string {
	elapsed := now.Sub(p.began)
	var out []string
	switch p.unit {
	case unitCount:
		head := fmt.Sprintf("%s %s", p.name, group(p.count))
		if p.total > 0 {
			head += fmt.Sprintf(" of %s %s (%s)", group(p.total), nounFor(p.total, p.noun), percent(p.count, p.total))
		} else {
			head += " " + nounFor(p.count, p.noun)
		}
		out = append(out, head)
		if p.bytes > 0 {
			out = append(out, humanBytes(p.bytes))
		}
	case unitBytes:
		head := p.name + " " + humanBytes(p.count)
		if p.total > 0 {
			head += fmt.Sprintf(" of %s (%s)", humanBytes(p.total), percent(p.count, p.total))
		}
		out = append(out, head)
	case unitWait:
		out = append(out, p.name)
		if p.detail != "" {
			out = append(out, p.detail)
		}
		if !p.deadline.IsZero() {
			out = append(out, fmtDuration(p.deadline.Sub(now))+" left of "+fmtDuration(p.deadline.Sub(p.began)))
		} else if p.limit > 0 {
			out = append(out, fmtDuration(elapsed)+" of "+fmtDuration(p.limit))
		} else {
			out = append(out, fmtDuration(elapsed)+" · no timeout")
		}
		return out
	case unitStep:
		out = append(out, p.name)
		if p.detail != "" {
			out = append(out, p.detail)
		}
		return append(out, fmtDuration(elapsed))
	}
	// A measured phase carries a detail too when it has one: the segments
	// a planning has cut so far, behind the commits it has covered.
	if p.detail != "" {
		out = append(out, p.detail)
	}
	if p.unit == unitBytes || p.bytes > 0 {
		if rate := p.rate(elapsed); rate != "" {
			out = append(out, rate)
		}
	}
	return append(out, fmtDuration(elapsed))
}

func (p *phase) rate(elapsed time.Duration) string {
	n := p.count
	if p.unit == unitCount {
		n = p.bytes
	}
	if n <= 0 || elapsed < time.Second {
		return ""
	}
	return humanBytes(int64(float64(n)/elapsed.Seconds())) + "/s"
}

// done ends the phase: the live line goes, a written line gets its closing
// summary when the phase has a past tense.
func (p *phase) done() {
	if p == nil || p.r == nil {
		return
	}
	r := p.r
	r.mu.Lock()
	defer r.mu.Unlock()
	p.ended = true
	if r.cur != p {
		return
	}
	r.lockedClear()
	if !r.live && p.shown && p.past != "" {
		elapsed := r.now().Sub(p.began)
		summary := p.past
		switch p.unit {
		case unitCount:
			summary += " " + group(p.count) + " " + nounFor(p.count, p.noun)
			if p.bytes > 0 {
				summary += " · " + humanBytes(p.bytes)
			}
		case unitBytes:
			summary += " " + humanBytes(p.count)
		}
		fmt.Fprintf(r.w, "%s: %s in %s\n", r.command, summary, fmtDuration(elapsed))
	}
	r.cur = nil
	if r.ticking {
		close(r.halt)
		r.ticking = false
	}
}

// end is done for a function with a named error result: `defer p.end(&err)`.
// An error after the phase showed is kept for cmdErr's note, and the phase
// writes no closing line: it did not finish.
func (p *phase) end(errp *error) {
	if p == nil || p.r == nil {
		return
	}
	if errp != nil && *errp != nil {
		p.r.mu.Lock()
		p.past = ""
		if p.r.cur == p && p.shown {
			p.r.failed = p
		}
		p.r.mu.Unlock()
	}
	p.done()
}

// update changes the phase under the reporter's lock and repaints a line
// that is up. detail says the change was to the wait's second figure, which
// may repaint a written line sooner than the heartbeat would.
func (p *phase) update(detail bool, change func()) {
	if p == nil || p.r == nil {
		return
	}
	r := p.r
	r.mu.Lock()
	defer r.mu.Unlock()
	change()
	r.touch(detail)
}

func (p *phase) setTotal(n int64) { p.update(false, func() { p.total = n }) }
func (p *phase) set(n int64)      { p.move(n, true) }
func (p *phase) add(n int64)      { p.move(n, false) }

// addBytes adds to a count phase's second figure and to the invocation's
// tally, which a result line ends with.
func (p *phase) addBytes(n int64) {
	if n == 0 {
		return
	}
	p.update(false, func() {
		p.bytes += n
		p.r.moved += n
	})
}

// seeBytes adds to a count phase's second figure only: bytes read on this
// machine, which crossed no wire and stay out of the tally.
func (p *phase) seeBytes(n int64) {
	if n == 0 {
		return
	}
	p.update(false, func() { p.bytes += n })
}

// growTotal adds to a bytes phase's total: the next chunk's frame was
// built, so its wire size is known before it is sent. The total opens
// unknown, and the first chunk makes it known.
func (p *phase) growTotal(n int64) {
	if n == 0 {
		return
	}
	p.update(false, func() {
		if p.total < 0 {
			p.total = 0
		}
		p.total += n
	})
}

func (p *phase) move(n int64, absolute bool) {
	if n == 0 && !absolute {
		return
	}
	p.update(false, func() {
		if p.unit == unitBytes {
			if absolute {
				n -= p.count
			}
			p.r.moved += n
		}
		if absolute {
			p.count = n
		} else {
			p.count += n
		}
	})
}

// suffix closes a result line with what the command moved and how long the
// whole invocation took: " — 12.3 MB in 4s". Empty when nothing was counted.
func (r *reporter) suffix() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.moved <= 0 {
		return ""
	}
	return fmt.Sprintf(" — %s in %s", humanBytes(r.moved), fmtDuration(r.now().Sub(r.began)))
}

// took is the result line's suffix for a command that moved nothing the
// client measured but took time all the same — the bytes went over git's
// own wire: " — 4:32". Silent, nothing.
func (r *reporter) took() string {
	if r == nil || r.silent() {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return " — " + fmtDuration(r.now().Sub(r.began))
}

// say replaces the line's detail: what it is waiting on, why it is still
// waiting, or the last word of a tool doing the work. Empty clears it.
// A written line repeats only when the detail really changed, so a poll
// that keeps failing the same way is said once and the heartbeat carries
// the rest.
func (p *phase) say(text string) {
	if p == nil || p.r == nil {
		return
	}
	r := p.r
	r.mu.Lock()
	defer r.mu.Unlock()
	changed := p.detail != text
	p.detail = text
	r.touch(changed)
}

// until bounds a wait at an absolute moment (the approval window).
func (p *phase) until(t time.Time) {
	p.update(true, func() { p.deadline = t })
}

// touch repaints a line that is already up: a live one as soon as the
// refresh allows; a written one when its detail changed, no sooner than
// detailRefresh — the heartbeat carries the rest. mu is held.
func (r *reporter) touch(detailChanged bool) {
	p := r.cur
	if p == nil || !p.shown || r.mode == progressNever {
		return
	}
	now := r.now()
	if r.live {
		if now.Sub(r.last) >= liveRefresh {
			r.lockedPaint()
		}
		return
	}
	if detailChanged && now.Sub(r.last) >= detailRefresh {
		r.lockedPaint()
	}
}

// stopped prints cmdErr's note once: which phase the command was in when it
// failed, with its last figures. Only a phase that had shown earns the line.
func (r *reporter) stopped(stderr io.Writer) {
	if r == nil {
		return
	}
	r.mu.Lock()
	p := r.failed
	r.failed = nil
	if p != nil && r.cur == p {
		r.lockedClear()
		r.cur = nil
		if r.ticking {
			close(r.halt)
			r.ticking = false
		}
	}
	r.mu.Unlock()
	if p == nil {
		return
	}
	// The line's first part opens with the phase's name; the note already
	// says it, so only the figures after it ride along.
	parts := p.parts(r.now())
	parts[0] = strings.TrimPrefix(strings.TrimPrefix(parts[0], p.name), " ")
	var figures []string
	for _, part := range parts {
		if part != "" {
			figures = append(figures, part)
		}
	}
	note := "note: stopped while " + p.name
	if len(figures) > 0 {
		note += " (" + strings.Join(figures, " · ") + ")"
	}
	fmt.Fprintln(stderr, note)
}

func group(n int64) string {
	if n < 0 {
		return "-" + group(-n)
	}
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

func percent(n, total int64) string {
	if n >= total {
		return "100%"
	}
	if n <= 0 {
		return "0%"
	}
	return fmt.Sprintf("%d%%", n*100/total)
}

// nounFor is the count's noun in its number: one file, two files. Every
// noun the phases use is a regular one ending in s.
func nounFor(n int64, noun string) string {
	if n == 1 && strings.HasSuffix(noun, "s") {
		return noun[:len(noun)-1]
	}
	return noun
}

// fmtDuration is a wall-clock span at second resolution: 5s, 4:32, 1:02:03.
func fmtDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	s := int(d / time.Second)
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	if s < 3600 {
		return fmt.Sprintf("%d:%02d", s/60, s%60)
	}
	return fmt.Sprintf("%d:%02d:%02d", s/3600, s%3600/60, s%60)
}
