// Package imclient is the skeleton the chat-platform clients share
// (internal/feishu, internal/wecom): one caller over each platform's
// envelope, the app credential cached ahead of its expiry, and the reading
// of a refusal — whether a retry may fare better, and which code says the
// credential is gone. What differs between platforms — the endpoints, the
// envelope's field names, the refusal codes — stays in their packages.
package imclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"sync"
	"time"
)

// unreachable is a transport failure or a 5xx answer: the call did not
// complete, and a later attempt may. A client package wraps it in its own
// sentinel.
type unreachable struct{ Err error }

func (e *unreachable) Error() string { return e.Err.Error() }
func (e *unreachable) Unwrap() error { return e.Err }

// OffTheRecord takes a failed request's address out of its error: a
// platform's secret rides in the query (an app secret in the credential
// call's, an access token in every other call's) or in the path (a
// webhook's key) — and the error's text travels: into the API's answer to
// the caller, the worker's log and the queue's last_error. What stays is
// the method, the host, the head of the path and the transport's own words.
func OffTheRecord(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	u, perr := url.Parse(ue.URL)
	if perr != nil {
		return ue.Err
	}
	u.RawQuery, u.Fragment = "", ""
	u.Path, _ = path.Split(u.Path)
	return &url.Error{Op: ue.Op, URL: u.String(), Err: ue.Err}
}

// refreshLead is how long before expiry the app credential is fetched
// again.
const refreshLead = 5 * time.Minute

// defaultClient is the transport when a Caller names none: it gives up
// after ten seconds.
var defaultClient = &http.Client{Timeout: 10 * time.Second}

// Caller is one app's way of talking to its platform: the transport, the
// clock, and the app credential cached ahead of its expiry. The zero value
// is ready; a client embeds one.
type Caller struct {
	// HTTP dials; the default client gives up after ten seconds.
	HTTP *http.Client
	// Now overrides the clock (tests).
	Now func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

// Clock answers the time now, by the clock the Caller was given.
func (c *Caller) Clock() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Do performs one request and answers the status with the body, bounded
// at one mebibyte. A request that cannot be built is that error, as is; a
// transport failure, a body that cannot be read, and a 5xx answer are
// *unreachable. A failed request's address never travels in the error
// (OffTheRecord).
func (c *Caller) Do(ctx context.Context, method, endpoint, contentType string, body []byte, headers map[string]string) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, nil, OffTheRecord(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := c.HTTP
	if client == nil {
		client = defaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, &unreachable{Err: OffTheRecord(err)}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return 0, nil, &unreachable{Err: err}
	}
	if resp.StatusCode >= 500 {
		return 0, nil, &unreachable{Err: fmt.Errorf("http %d", resp.StatusCode)}
	}
	return resp.StatusCode, raw, nil
}

// Fetch is the platform's credential call: the app credential and how long
// it is good for.
type Fetch func(ctx context.Context) (token string, ttl time.Duration, err error)

// Token answers the app credential, cached: the provider keeps it valid
// for two hours, and asking again well before expiry only makes a second
// token. The lock makes a cold start one round trip however many senders
// ask at once.
func (c *Caller) Token(ctx context.Context, fetch Fetch) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.Clock()
	if c.token != "" && now.Add(refreshLead).Before(c.expires) {
		return c.token, nil
	}
	token, ttl, err := fetch(ctx)
	if err != nil {
		return "", err
	}
	c.token, c.expires = token, now.Add(ttl)
	return token, nil
}

// ForgetToken drops the cached app credential — only the one the caller
// names, so a fetch that raced ahead keeps its fresher answer.
func (c *Caller) ForgetToken(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.token == token {
		c.token, c.expires = "", time.Time{}
	}
}

// WithToken runs call under the app credential, and runs it once more
// under a fresh one when gone says the API called the first one gone —
// then the answer stands.
func (c *Caller) WithToken(ctx context.Context, fetch Fetch, gone func(error) bool, call func(token string) error) error {
	token, err := c.Token(ctx, fetch)
	if err != nil {
		return err
	}
	err = call(token)
	if err != nil && gone(err) {
		c.ForgetToken(token)
		if token, err = c.Token(ctx, fetch); err != nil {
			return err
		}
		err = call(token)
	}
	return err
}

// APIError is a refused call: the platform answered, and said no. Both
// platforms answer HTTP 200 with a non-zero business code for most
// refusals, so Code is what tells them apart; Status carries the HTTP
// status for the cases where it differs.
type APIError struct {
	// Name is the platform, as the error's text names it.
	Name   string
	Status int
	Code   int
	Msg    string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s: refused (http %d, code %d): %s", e.Name, e.Status, e.Code, e.Msg)
}

// Refused is the refusal as the shared reading of a platform's errors
// reads it.
func (e *APIError) Refused() (status, code int) { return e.Status, e.Code }

// refusal is a platform's refusal as the shared reading sees it; APIError
// implements it.
type refusal interface {
	error
	// Refused is the HTTP status and the business code of the refusal.
	Refused() (status, code int)
}

// Envelope is how a client package reads the business code and the message
// off its own answers: the field names differ per platform, the reading
// does not.
type Envelope interface {
	// Refusal is the answer's business code — 0 for a success — and the
	// words that come with a refusal.
	Refusal() (code int, msg string)
}

// Platform is what a client package says about its own errors: the sentinel
// for "no answer at all", the refusal codes a retry may not meet, and the
// codes that say the app credential it was handed no longer holds —
// expired before its time, or dropped when the secret was reset. Each
// client package exports one as Platform.
type Platform struct {
	// Name is the platform, as its errors' text names it.
	Name string
	// Unreachable is the package's sentinel for "no answer at all": a
	// transport failure or a 5xx, wrapped as the package words it. Whether
	// an error is one is errors.Is against it.
	Unreachable error
	RateLimits  map[int]bool
	Gone        map[int]bool
}

// Transient says whether another attempt may succeed: the platform did not
// answer (its Unreachable sentinel), the service answered 5xx or 429, or
// the refusal is a rate limit. Everything else — an unknown receiver, a
// resigned user, a missing permission — would fail the same way again.
func (p Platform) Transient(err error) bool {
	if errors.Is(err, p.Unreachable) {
		return true
	}
	var r refusal
	if errors.As(err, &r) {
		status, code := r.Refused()
		return status >= 500 || status == http.StatusTooManyRequests || p.RateLimits[code]
	}
	return false
}

// TokenGone says whether the API answered that the app credential it was
// handed no longer holds: a cached one answered so is worth nothing, the
// next call must fetch a fresh one.
func (p Platform) TokenGone(err error) bool {
	var r refusal
	if !errors.As(err, &r) {
		return false
	}
	_, code := r.Refused()
	return p.Gone[code]
}

// Read is what a client package does with an answer of its own: the status
// and the body Caller.Do answered with, read through the package's own
// envelope — passed blank, filled here. A transport failure or a 5xx
// becomes the platform's sentinel for "no answer"; any other non-200 status
// or non-zero business code is an APIError; otherwise the body is decoded
// into out, when there is one.
func (p Platform) Read(status int, raw []byte, err error, env Envelope, out any) error {
	var un *unreachable
	if errors.As(err, &un) {
		return fmt.Errorf("%w: %v", p.Unreachable, un)
	}
	if err != nil {
		return err
	}
	_ = json.Unmarshal(raw, env)
	code, msg := env.Refusal()
	if status != http.StatusOK || code != 0 {
		return &APIError{Name: p.Name, Status: status, Code: code, Msg: msg}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}
