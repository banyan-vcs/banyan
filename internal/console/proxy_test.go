// proxy_test.go: the streaming proxy's failure honesty — an upstream body
// that dies mid-stream must reach the client as a hard transport error,
// never as a well-formed short response (the laundering shape behind git's
// "N bytes of body are still expected", pitfall 79).
package console

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestProxyAbortsOnUpstreamBreak: the gateway flushes part of a pack and
// then dies (a handler panic makes net/http close the connection without a
// terminator). The proxy must kill the client connection — a cleanly ended
// short body would hand git a truncated pack inside a valid response.
func TestProxyAbortsOnUpstreamBreak(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		w.WriteHeader(http.StatusOK)
		// Past the proxy's 64 KiB pump buffer, so the break is mid-body
		// for sure, with bytes already relayed.
		_, _ = w.Write(bytes.Repeat([]byte{0x1f}, 96<<10))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic("simulated gateway death mid-pack")
	}))
	defer gw.Close()

	s := &Server{Gateway: gw.URL, Secret: []byte("t-secret")}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.proxyToGateway(w, r, "/r/p_test01.git/git-upload-pack", "", "alice")
	}))
	defer front.Close()

	resp, err := http.Get(front.URL)
	require.NoError(t, err)
	defer resp.Body.Close()
	_, rerr := io.Copy(io.Discard, resp.Body)
	require.Error(t, rerr, "a truncated upstream must surface as a transport error, not a clean short body")
}

// TestProxyRelaysCompleteBody: the healthy twin — a complete upstream body
// relays whole; the abort path must not fire on ordinary EOF.
func TestProxyRelaysCompleteBody(t *testing.T) {
	body := bytes.Repeat([]byte{0x2e}, 200<<10) // several pump buffers
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}))
	defer gw.Close()

	s := &Server{Gateway: gw.URL, Secret: []byte("t-secret")}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.proxyToGateway(w, r, "/r/p_test01.git/git-upload-pack", "", "alice")
	}))
	defer front.Close()

	resp, err := http.Get(front.URL)
	require.NoError(t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Len(t, got, len(body))
}

// wideningBody holds the transport in the window TestProxyResponseOutlivesTheRequestBody
// is about: after the request's last byte is on the wire and before the
// read that follows it. raw is the server's own body, polled for its close.
type wideningBody struct {
	io.ReadCloser
	raw   io.ReadCloser
	stage int // 0: before the end, 1: every byte is out, 2: let through
}

func (b *wideningBody) Read(p []byte) (int, error) {
	if b.stage == 2 {
		return b.ReadCloser.Read(p)
	}
	if b.stage == 0 {
		n, err := b.ReadCloser.Read(p)
		if err != io.EOF {
			return n, err
		}
		b.stage = 1
		if n > 0 {
			return n, nil // the end waits one read, so these bytes are written first
		}
	}
	// Every byte is on the wire by now. Hold until the server has closed
	// the client's request body — it does so when the handler writes the
	// first bytes of the response — and answer the read as the body would
	// have.
	b.stage = 2
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := b.raw.Read(p); err == http.ErrBodyReadAfterClose {
			break
		}
		if time.Now().After(deadline) {
			return 0, errors.New("the server never closed the request body")
		}
		time.Sleep(time.Millisecond)
	}
	return b.ReadCloser.Read(p)
}

// TestProxyResponseOutlivesTheRequestBody — T171. The transport writes the
// upstream request from its own goroutine: the body goes straight to the
// connection, and once its last byte is out the transport reads the body
// once more to learn where it ends. Between those two reads this server
// may already be answering — the handler has the upstream's first bytes
// and writes them, and net/http closes the request body of a request it
// considers read. The read of a closed body is http.ErrBodyReadAfterClose,
// which the transport takes for a failed request write and answers by
// closing the upstream connection: under a response that was streaming
// fine. The client's clone ends with "transfer closed with outstanding
// read data remaining". The window is a few instructions wide; only a
// loaded machine loses it (CI lost roughly one clone in three, a quiet
// one never). The test widens it to a certainty: the request's end must
// not reach the upstream's connection as a failure.
func TestProxyResponseOutlivesTheRequestBody(t *testing.T) {
	const responseSize = 256 << 10
	payload := bytes.Repeat([]byte{0x5a}, 64<<10)
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, err := io.Copy(io.Discard, r.Body)
		require.NoError(t, err)
		require.Equal(t, int64(len(payload)), got, "the upstream must get the whole request")
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		w.WriteHeader(http.StatusOK)
		chunk := bytes.Repeat([]byte{0x2e}, 16<<10)
		for sent := 0; sent < responseSize; sent += len(chunk) {
			_, _ = w.Write(chunk)
			if f, ok := w.(http.Flusher); ok {
				f.Flush() // the handler relays while the request's end is still unsettled
			}
		}
	}))
	defer gw.Close()

	s := &Server{Gateway: gw.URL, Secret: []byte("t-secret")}
	orig := upstreamBody
	upstreamBody = func(r *http.Request) io.ReadCloser {
		return &wideningBody{ReadCloser: orig(r), raw: r.Body}
	}
	t.Cleanup(func() { upstreamBody = orig })
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.proxyToGateway(w, r, "/r/p_test01.git/git-upload-pack", "", "alice")
	}))
	defer front.Close()

	resp, err := http.Post(front.URL, "application/x-git-upload-pack-request", bytes.NewReader(payload))
	require.NoError(t, err)
	defer resp.Body.Close()
	got, err := io.ReadAll(resp.Body)
	require.NoError(t, err, "a request whose body the server closed early is not a failed write: the response must arrive whole")
	require.Len(t, got, responseSize)
}

// TestProxyAbortsOnImmediateUpstreamDeath: headers arrive, then the gateway
// connection dies before a single body byte (hijack + close — no panic
// involved). The client must see a transport error: a cleanly ended empty
// body would be a well-formed response promising nothing.
func TestProxyAbortsOnImmediateUpstreamDeath(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if hj, ok := w.(http.Hijacker); ok {
			conn, _, _ := hj.Hijack()
			conn.Close()
		}
	}))
	defer gw.Close()

	s := &Server{Gateway: gw.URL, Secret: []byte("t-secret")}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.proxyToGateway(w, r, "/r/p_test01.git/git-upload-pack", "", "alice")
	}))
	defer front.Close()

	resp, err := http.Get(front.URL)
	if err != nil {
		// The abort fired before the response head was flushed: the client
		// does not even get headers — an even earlier hard failure, the
		// same contract.
		return
	}
	defer resp.Body.Close()
	_, rerr := io.Copy(io.Discard, resp.Body)
	require.Error(t, rerr, "headers-then-death must surface as a transport error, not a clean empty body")
}

// TestProxyAPIAbortsOnUpstreamBreak: the management passthrough shares
// streamCopy — an upstream API body that dies mid-stream must not reach the
// SPA as a truncated-but-cleanly-ended JSON payload (the frontend would try
// to parse it). Path carries no repo argument, so the nil DB is never
// touched.
func TestProxyAPIAbortsOnUpstreamBreak(t *testing.T) {
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"partial":`))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		panic("upstream API death mid-body")
	}))
	defer gw.Close()

	s := &Server{Gateway: gw.URL, Secret: []byte("t-secret")}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.proxyAPI(w, r, User{})
	}))
	defer front.Close()

	resp, err := http.Get(front.URL + "/api/v1/status")
	if err != nil {
		// Killed before the head was flushed — same abort contract, earlier.
		return
	}
	defer resp.Body.Close()
	_, rerr := io.Copy(io.Discard, resp.Body)
	require.Error(t, rerr, "a truncated API body must surface as a transport error, not clean JSON-looking output")
}

func TestProxyAPILargeBodyNotTruncated(t *testing.T) {
	const size = (1 << 20) + 4096
	payload := make([]byte, size)
	for i := range payload {
		payload[i] = byte(i)
	}
	var got int
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		got = len(b)
		w.WriteHeader(http.StatusOK)
	}))
	defer gw.Close()

	s := &Server{Gateway: gw.URL, Secret: []byte("t-secret")}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.proxyAPI(w, r, User{})
	}))
	defer front.Close()

	resp, err := http.Post(front.URL+"/api/v1/objects/content", "application/octet-stream", bytes.NewReader(payload))
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, size, got, "passthrough must not truncate bodies larger than 1 MiB")
}
