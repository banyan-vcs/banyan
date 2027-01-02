package imclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// testPlatform is a client package's Platform as the tests make one; the
// refusals the tests make are APIErrors, as the client packages' are.
var testPlatform = Platform{
	Name:        "test",
	Unreachable: errors.New("test: unreachable"),
	RateLimits:  map[int]bool{45009: true},
	Gone:        map[int]bool{40014: true, 42001: true},
}

// testEnvelope reads an answer's code and message the way a client
// package's envelope does.
type testEnvelope struct {
	Code int    `json:"code"`
	Msg  string `json:"msg"`
}

func (e *testEnvelope) Refusal() (int, string) { return e.Code, e.Msg }

// TestRead is the reading of an answer both client packages share: a
// transport failure becomes the platform's sentinel, keeping the reason; a
// non-200 status or a non-zero business code is an APIError naming the
// platform; a good answer is decoded into out, when there is one.
func TestRead(t *testing.T) {
	p := testPlatform
	err := p.Read(0, nil, &unreachable{Err: errors.New("http 503")}, &testEnvelope{}, nil)
	if !errors.Is(err, p.Unreachable) || !strings.Contains(err.Error(), "http 503") || !p.Transient(err) {
		t.Errorf("an unreachable answer = %v (%T), want the sentinel with the reason", err, err)
	}
	// An error that is not the transport's comes back as it was.
	built := errors.New("malformed request")
	if p.Read(0, nil, built, &testEnvelope{}, nil) != built {
		t.Error("a request that cannot be built must come back as its error")
	}
	// A refusal is HTTP 200 with a business code, or a status alone.
	err = p.Read(200, []byte(`{"code":45009,"msg":"slow down"}`), nil, &testEnvelope{}, nil)
	if err == nil || err.Error() != "test: refused (http 200, code 45009): slow down" || !p.Transient(err) {
		t.Errorf("a rate limit = %v (%T)", err, err)
	}
	err = p.Read(401, nil, nil, &testEnvelope{}, nil)
	var ae *APIError
	if !errors.As(err, &ae) || ae.Status != 401 || ae.Code != 0 || p.Transient(err) {
		t.Errorf("a status alone = %v (%T), want APIError 401", err, err)
	}
	var r refusal
	if !errors.As(err, &r) {
		t.Fatalf("a status alone = %v (%T), want a refusal", err, err)
	}
	if status, code := r.Refused(); status != 401 || code != 0 {
		t.Errorf("the refusal as the shared reading sees it = %d/%d, want 401/0", status, code)
	}
	// A good answer decodes into out; none asked for, none decoded.
	var out struct {
		ID string `json:"id"`
	}
	if err := p.Read(200, []byte(`{"code":0,"msg":"ok","id":"m-1"}`), nil, &testEnvelope{}, &out); err != nil || out.ID != "m-1" {
		t.Errorf("a good answer = %+v, %v", out, err)
	}
	if err := p.Read(200, []byte(`not json`), nil, &testEnvelope{}, nil); err != nil {
		t.Errorf("no out, nothing to fail on: %v", err)
	}
}

func TestOffTheRecord(t *testing.T) {
	inner := errors.New("connection refused")
	err := OffTheRecord(&url.Error{Op: "Get", URL: "https://api.example.com/cgi-bin/gettoken?corpid=w&corpsecret=SECRET#frag", Err: inner})
	if got := err.Error(); strings.Contains(got, "SECRET") || strings.Contains(got, "corpid") || strings.Contains(got, "frag") {
		t.Errorf("the address travels: %v", err)
	} else if !strings.Contains(got, `Get "https://api.example.com/cgi-bin/"`) || !strings.Contains(got, "connection refused") {
		t.Errorf("what stays is the method, the host, the head of the path and the transport's words: %v", err)
	}
	// A path that carries the secret in its last segment loses that
	// segment too; the directory stays.
	err = OffTheRecord(&url.Error{Op: "Post", URL: "https://qyapi.example.com/cgi-bin/webhook/send?key=KEY", Err: inner})
	if strings.Contains(err.Error(), "KEY") || !strings.Contains(err.Error(), "/cgi-bin/webhook/") {
		t.Errorf("the webhook's key travels or the path's head is gone: %v", err)
	}
	// An error that is not a url.Error is not touched.
	plain := errors.New("plain")
	if OffTheRecord(plain) != plain {
		t.Error("a non-url error must come back as it was")
	}
}

func TestDo(t *testing.T) {
	var got http.Header
	var gotBody, gotContentType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		raw := make([]byte, 64)
		n, _ := r.Body.Read(raw)
		gotBody = string(raw[:n])
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte(`{"errcode":0}`))
		case "/huge":
			_, _ = w.Write([]byte(strings.Repeat("x", 2<<20)))
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	t.Cleanup(srv.Close)

	c := &Caller{}
	status, raw, err := c.Do(context.Background(), http.MethodPost, srv.URL+"/ok", "application/json", []byte(`{"a":1}`), map[string]string{"Authorization": "Bearer t"})
	if err != nil || status != http.StatusOK || string(raw) != `{"errcode":0}` {
		t.Fatalf("ok = %d %s %v", status, raw, err)
	}
	if got.Get("Content-Type") != "application/json" || got.Get("Accept") != "application/json" || got.Get("Authorization") != "Bearer t" || gotBody != `{"a":1}` {
		t.Errorf("the request went out as %v with body %q", got, gotBody)
	}
	_, _, _ = c.Do(context.Background(), http.MethodGet, srv.URL+"/ok", "", nil, nil)
	if gotContentType = got.Get("Content-Type"); gotContentType != "" || got.Get("Accept") != "application/json" {
		t.Errorf("a GET names no content type; went out with %q", gotContentType)
	}

	// A 5xx is unreachable, and so is a body past the bound.
	_, _, err = c.Do(context.Background(), http.MethodGet, srv.URL+"/down", "", nil, nil)
	var un *unreachable
	if !errors.As(err, &un) || err.Error() != "http 502" {
		t.Errorf("a 5xx = %v (%T), want unreachable http 502", err, err)
	}
	status, raw, err = c.Do(context.Background(), http.MethodGet, srv.URL+"/huge", "", nil, nil)
	if err != nil || status != http.StatusOK || len(raw) != 1<<20 {
		t.Errorf("the body is bounded at 1 MiB: %d bytes, status %d, %v", len(raw), status, err)
	}

	// A dead provider is unreachable, and the address — which carries the
	// secret — stays out of the error.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			_ = conn.Close()
		}
	}))
	dead.Close()
	_, _, err = c.Do(context.Background(), http.MethodGet, dead.URL+"/cgi-bin/gettoken?corpsecret=SECRET", "", nil, nil)
	if !errors.As(err, &un) || strings.Contains(err.Error(), "SECRET") {
		t.Errorf("a dead provider = %v (%T), want unreachable without the secret", err, err)
	}

	// A request that cannot be built is that error, not an unreachable one.
	_, _, err = c.Do(context.Background(), "bad method", "http://x/", "", nil, nil)
	if _, isUn := err.(*unreachable); isUn || err == nil {
		t.Errorf("an unbuilt request = %v (%T), want the constructor's error", err, err)
	}
}

func TestToken(t *testing.T) {
	c := &Caller{}
	now := time.Unix(1_700_000_000, 0)
	c.Now = func() time.Time { return now }
	var calls atomic.Int32
	fetch := func(context.Context) (string, time.Duration, error) {
		n := calls.Add(1)
		return fmt.Sprintf("t-%d", n), 2 * time.Hour, nil
	}

	// A cold start is one round trip however many askers arrive at once,
	// and the answer is reused until inside the lead.
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if tok, err := c.Token(context.Background(), fetch); err != nil || tok != "t-1" {
				t.Errorf("token = %q, %v; want t-1", tok, err)
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("a cold start of eight askers fetched %d times, want once", calls.Load())
	}
	now = now.Add(2*time.Hour - 6*time.Minute)
	if tok, err := c.Token(context.Background(), fetch); err != nil || tok != "t-1" || calls.Load() != 1 {
		t.Fatalf("six minutes of life left: no refetch yet (%q, %v, %d fetches)", tok, err, calls.Load())
	}
	now = now.Add(2 * time.Minute)
	if tok, err := c.Token(context.Background(), fetch); err != nil || tok != "t-2" || calls.Load() != 2 {
		t.Fatalf("inside the lead: refetch (%q, %v, %d fetches)", tok, err, calls.Load())
	}

	// A refused fetch is its error, and the cache keeps nothing of it.
	refused := errors.New("refused")
	c.ForgetToken("t-2")
	if _, err := c.Token(context.Background(), func(context.Context) (string, time.Duration, error) { return "", 0, refused }); !errors.Is(err, refused) {
		t.Errorf("a refused fetch = %v", err)
	}
	if tok, err := c.Token(context.Background(), fetch); err != nil || tok != "t-3" || calls.Load() != 3 {
		t.Errorf("a refused fetch left something in the cache: %q %v %d fetches, want t-3 after 3", tok, err, calls.Load())
	}

	// Forgetting names one credential: another one — a fetch that raced
	// ahead — stays.
	c.ForgetToken("t-2")
	if tok, _ := c.Token(context.Background(), fetch); tok != "t-3" || calls.Load() != 3 {
		t.Errorf("forgetting another token dropped the cache: %q after %d fetches", tok, calls.Load())
	}
	c.ForgetToken("t-3")
	if tok, err := c.Token(context.Background(), fetch); err != nil || tok != "t-4" || calls.Load() != 4 {
		t.Errorf("after forgetting: %q %v %d fetches, want t-4 after 4", tok, err, calls.Load())
	}
}

func TestWithToken(t *testing.T) {
	c := &Caller{}
	var fetches, sends atomic.Int32
	fetch := func(context.Context) (string, time.Duration, error) {
		return fmt.Sprintf("t-%d", fetches.Add(1)), time.Hour, nil
	}
	gone := testPlatform.TokenGone

	// A credential the API calls gone costs one refetch and one resend.
	var tokens []string
	err := c.WithToken(context.Background(), fetch, gone, func(token string) error {
		tokens = append(tokens, token)
		sends.Add(1)
		if token == "t-1" {
			return &APIError{Status: 200, Code: 42001}
		}
		return nil
	})
	if err != nil || len(tokens) != 2 || tokens[0] != "t-1" || tokens[1] != "t-2" {
		t.Fatalf("tokens = %v, %v; want t-1 then t-2", tokens, err)
	}
	// Only once: a second refusal stands, and the fresh credential stays
	// cached.
	tokens = nil
	err = c.WithToken(context.Background(), fetch, gone, func(token string) error {
		tokens = append(tokens, token)
		return &APIError{Status: 200, Code: 42001}
	})
	var r refusal
	if !errors.As(err, &r) || len(tokens) != 2 || fetches.Load() != 3 {
		t.Fatalf("a second gone answer stands: tokens %v, fetches %d, err %v", tokens, fetches.Load(), err)
	}
	if tok, _ := c.Token(context.Background(), fetch); tok != "t-3" || fetches.Load() != 3 {
		t.Errorf("the resent credential is the cached one: %q after %d fetches", tok, fetches.Load())
	}
	// Any other refusal is not retried, and a refused fetch is its error.
	tokens = nil
	err = c.WithToken(context.Background(), fetch, gone, func(token string) error {
		tokens = append(tokens, token)
		return &APIError{Status: 200, Code: 81013}
	})
	if !errors.As(err, &r) || len(tokens) != 1 {
		t.Fatalf("a refusal that is not gone resent: tokens %v, err %v", tokens, err)
	}
	refused := errors.New("refused")
	err = (&Caller{}).WithToken(context.Background(), func(context.Context) (string, time.Duration, error) { return "", 0, refused }, gone, func(string) error {
		t.Error("a refused fetch must not send")
		return nil
	})
	if !errors.Is(err, refused) {
		t.Errorf("a refused fetch = %v", err)
	}
}

func TestPlatform(t *testing.T) {
	p := testPlatform
	refused := func(status, code int) error { return &APIError{Name: "test", Status: status, Code: code} }
	for err, want := range map[error]bool{
		fmt.Errorf("%w: http 503", p.Unreachable): true,
		refused(503, 0):     true,
		refused(429, 0):     true,
		refused(200, 45009): true, // a rate limit
		fmt.Errorf("wrapped: %w", refused(200, 45009)): true,
		refused(200, 42001):                            false, // a gone credential is not a reason to retry the same send
		refused(200, 81013):                            false,
		refused(400, 1):                                false,
		errors.New("plain"):                            false,
		nil:                                            false,
	} {
		if got := p.Transient(err); got != want {
			t.Errorf("Transient(%v) = %t, want %t", err, got, want)
		}
	}
	for err, want := range map[error]bool{
		refused(200, 42001):                      true,
		fmt.Errorf("x: %w", refused(200, 40014)): true,
		refused(200, 45009):                      false,
		p.Unreachable:                            false,
		nil:                                      false,
	} {
		if got := p.TokenGone(err); got != want {
			t.Errorf("TokenGone(%v) = %t, want %t", err, got, want)
		}
	}
}
