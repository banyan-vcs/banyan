package cli

// The waits of `banyan login` on the line (docs/client/cli.md §5c): the
// approval window counts down, a poll that fails says so while the loop
// goes on, the timeout names how long it waited, and the SSH dial names
// the address and the limit it really has.

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/ssh"
)

// loginOnTheLine installs an always-mode reporter named after login, the
// clock frozen and the detail repaint unthrottled, so a poll's word is on
// the page the moment it is said.
func loginOnTheLine(t *testing.T) *line {
	t.Helper()
	noTicker(t)
	oldProg, oldRefresh := prog, detailRefresh
	detailRefresh = 0
	t.Cleanup(func() { prog, detailRefresh = oldProg, oldRefresh })
	w := &line{}
	r, _ := newTestReporter(progressAlways, false, w)
	prog = r
	r.commandIs("banyan login")
	return w
}

func shrinkLoginWaits(t *testing.T, window, every time.Duration) {
	t.Helper()
	oldWindow, oldEvery := webLoginWindow, webLoginInterval
	webLoginWindow, webLoginInterval = window, every
	t.Cleanup(func() { webLoginWindow, webLoginInterval = oldWindow, oldEvery })
}

func TestWebLoginWaitsOnTheLine(t *testing.T) {
	t.Setenv("BANYAN_NO_BROWSER", "1") // the URL is printed, no browser is started
	w := loginOnTheLine(t)
	shrinkLoginWaits(t, 30*time.Second, time.Millisecond)
	var polls atomic.Int32
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch polls.Add(1) {
		case 1: // the connection is cut under the client
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			w.WriteHeader(http.StatusBadGateway)
		default:
			_, _ = fmt.Fprint(w, `{"status":"granted","token":"banyan_x","user":"alice","expires":1900000000}`)
		}
	}))
	defer web.Close()

	var out strings.Builder
	got, err := webLogin(web.URL, &out)
	require.NoError(t, err)
	assert.Equal(t, "alice", got.User)
	assert.Equal(t, "banyan_x", got.Token)
	assert.Contains(t, out.String(), web.URL+"/cli-auth#id=")
	assert.Equal(t, "login: waiting for approval · 30s left of 30s\n"+
		"login: waiting for approval · server unreachable — retrying · 30s left of 30s\n"+
		"login: waiting for approval · server answered 502 Bad Gateway — retrying · 30s left of 30s\n", w.text(),
		"each failure is said once; a wait writes no closing line")
}

func TestWebLoginTimeoutNamesTheWindow(t *testing.T) {
	t.Setenv("BANYAN_NO_BROWSER", "1")
	w := loginOnTheLine(t)
	shrinkLoginWaits(t, 20*time.Millisecond, time.Millisecond)
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"status":"pending"}`)
	}))
	defer web.Close()

	var out strings.Builder
	_, err := webLogin(web.URL, &out)
	require.Error(t, err)
	assert.Equal(t, "login: approval window timed out after 20ms", err.Error())
	assert.Equal(t, "login: waiting for approval · 0s left of 0s\n", w.text(),
		"a poll that answers pending adds nothing")
}

// The SSH dial is a wait with the address and the dial's own limit on the
// line. The listener takes the connection and says nothing, so the dial
// runs to its limit; a generated key gets the code past its key check
// whatever the machine has in ~/.ssh.
func TestSSHMintNamesTheDial(t *testing.T) {
	w := loginOnTheLine(t)
	oldTimeout := sshDialTimeout
	sshDialTimeout = 1100 * time.Millisecond
	t.Cleanup(func() { sshDialTimeout = oldTimeout })
	isolateConfig(t) // host key pinning reads and writes the config
	_, plain, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	keyPEM, err := ssh.MarshalPrivateKey(plain, "t")
	require.NoError(t, err)
	key := filepath.Join(t.TempDir(), "id_ed25519")
	require.NoError(t, os.WriteFile(key, pem.EncodeToMemory(keyPEM), 0o600))
	t.Setenv("BANYAN_SSH_KEY", key)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	var mu sync.Mutex
	var held []net.Conn
	t.Cleanup(func() {
		for _, c := range held {
			c.Close()
		}
	})
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
		}
	}()

	_, err = sshMint(ln.Addr().String(), "alice")
	require.Error(t, err)
	assert.Equal(t, fmt.Sprintf("login: connecting over SSH · %s · 0s of 1s\n", ln.Addr().String()), w.text(),
		"the line names the address and the limit, and a wait writes no closing line")
}
