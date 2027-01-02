// Package wecom is a small client for the parts of WeCom's API banyan
// talks to: the app credential, the member behind a login code, the app
// message that carries a card, and the group webhook. Plain net/http on
// purpose: a handful of calls do not justify a vendor SDK. Every call here
// is outbound. The buttons on a card open a URL — nothing calls back in
// (docs/gateway/authorization.md §8h, docs/integration/wecom-integration.md).
// The transport, the credential cache and the reading of a refusal are the
// ones every chat platform's client shares (internal/imclient); what is
// here is WeCom's.
package wecom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/imclient"
)

// DefaultBase is the public API. A test double passes its own origin.
const DefaultBase = "https://qyapi.weixin.qq.com"

// The two authorize entries. Neither is configurable: the provider keeps
// them on fixed hosts.
const (
	// LoginEndpoint is the sign-in page a browser opens: a QR code, or a
	// quick login when the WeCom desktop client is signed in. It is what
	// the provider listing names as the authorize URL.
	LoginEndpoint = "https://login.work.weixin.qq.com/wwlogin/sso/login"
	// oauthEndpoint signs in inside the WeCom client, where the member is
	// already present: no QR code.
	oauthEndpoint = "https://open.weixin.qq.com/connect/oauth2/authorize"
)

// errUnreachable is a transport failure or a 5xx: the call may be retried.
// Platform carries it.
var errUnreachable = errors.New("wecom: unreachable")

// errNotMember is a login code that named somebody outside the enterprise:
// the provider answers those with an openid, not an account.
var errNotMember = errors.New("wecom: the login names nobody in the enterprise")

// ErrRejected is a send the provider accepted for nobody: the receiver is
// outside the app's visible range, gone, or without a licence.
var ErrRejected = errors.New("wecom: the receiver was refused")

// transientCodes are the refusals a later attempt may not meet: the
// provider's own busyness (-1) and its rate limit on the caller (45009).
// Sends over a member's own quota are dropped without an answer, so no code
// names them.
var transientCodes = map[int]bool{-1: true, 45009: true}

// tokenGoneCodes are what the API answers when the app credential it was
// handed no longer holds (42001 expired, 40014 invalid): the provider may
// retire one before its stated time. A cached credential answered so is
// worth nothing — the next call must fetch a fresh one.
var tokenGoneCodes = map[int]bool{40014: true, 42001: true}

// Platform is what the rest of banyan reads of this package's errors: the
// sentinel for "no answer at all", the rate limits, and the codes that say
// the app credential is gone.
var Platform = imclient.Platform{
	Name: "wecom", Unreachable: errUnreachable, RateLimits: transientCodes, Gone: tokenGoneCodes,
}

// Client is one app's view of the API. CorpID and CorpSecret are the
// enterprise's id and the app's secret; AgentID is the app.
type Client struct {
	// Base is the API origin: the public deployment, or a test double.
	Base       string
	CorpID     string
	CorpSecret string
	AgentID    int64
	// The transport, the clock and the cached app credential.
	imclient.Caller
}

// New builds the client for one app. An empty base is the public API.
func New(corpID, corpSecret string, agentID int64, base string) *Client {
	base = strings.TrimRight(base, "/")
	if base == "" {
		base = DefaultBase
	}
	return &Client{Base: base, CorpID: corpID, CorpSecret: corpSecret, AgentID: agentID}
}

// LoginURL is where a browser is sent to sign in: the provider's login
// page, with a QR code — or a quick login when the WeCom desktop client is
// signed in. The browser comes back to redirectURI with the code and the
// state in the query.
func LoginURL(corpID string, agentID int64, redirectURI, state string) string {
	q := url.Values{
		"appid": {corpID}, "agentid": {strconv.FormatInt(agentID, 10)},
		"redirect_uri": {redirectURI}, "state": {state}, "login_type": {"CorpApp"},
	}
	return LoginEndpoint + "?" + q.Encode()
}

// ClientLoginURL is where the WeCom client itself is sent to sign in: the
// member is present already, and the OAuth page signs them in without a QR
// code. The way back is the same.
func ClientLoginURL(corpID string, agentID int64, redirectURI, state string) string {
	q := url.Values{
		"appid": {corpID}, "agentid": {strconv.FormatInt(agentID, 10)},
		"redirect_uri": {redirectURI}, "state": {state},
		"response_type": {"code"}, "scope": {"snsapi_base"},
	}
	return oauthEndpoint + "?" + q.Encode() + "#wechat_redirect"
}

// envelope is the shape every answer shares.
type envelope struct {
	Code int    `json:"errcode"`
	Msg  string `json:"errmsg"`
}

// Refusal is the answer's business code and message, as the shared reading
// of an answer takes them (imclient.Platform.Read).
func (e *envelope) Refusal() (code int, msg string) { return e.Code, e.Msg }

// call performs one request and reads the answer into out. A transport
// error and a 5xx answer errUnreachable; any other non-200 or non-zero
// errcode is an APIError. A body goes out as JSON; a GET names no type.
func (c *Client) call(ctx context.Context, method, endpoint string, body []byte, out any) error {
	contentType := ""
	if body != nil {
		contentType = "application/json"
	}
	status, raw, err := c.Do(ctx, method, endpoint, contentType, body, nil)
	return Platform.Read(status, raw, err, &envelope{}, out)
}

// fetchToken asks the provider for the app credential.
func (c *Client) fetchToken(ctx context.Context) (string, time.Duration, error) {
	q := url.Values{"corpid": {c.CorpID}, "corpsecret": {c.CorpSecret}}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := c.call(ctx, http.MethodGet, c.Base+"/cgi-bin/gettoken?"+q.Encode(), nil, &out); err != nil {
		return "", 0, err
	}
	if out.AccessToken == "" {
		return "", 0, errors.New("wecom: no access token in the answer")
	}
	return out.AccessToken, time.Duration(out.ExpiresIn) * time.Second, nil
}

// withToken runs one call under the app credential, and runs it once more
// under a fresh one when the API calls the first gone — then the answer
// stands.
func (c *Client) withToken(ctx context.Context, call func(token string) error) error {
	return c.WithToken(ctx, c.fetchToken, Platform.TokenGone, call)
}

// Member is who a login code names. UserID is the account name inside the
// enterprise — unique, one to sixty-four bytes, case-insensitive — and is
// both what a login is bound by and the address an app message reaches
// them at. Name is what the contacts show for them, and is the userid
// itself when the app may not read the member. Alias is the member's own
// handle, often ASCII.
type Member struct {
	UserID string
	Name   string
	Alias  string
}

// Identity trades the one-time login code for the member behind it. A
// code that names somebody outside the enterprise is errNotMember.
func (c *Client) Identity(ctx context.Context, code string) (Member, error) {
	var raw string
	err := c.withToken(ctx, func(token string) error {
		q := url.Values{"access_token": {token}, "code": {code}}
		var out struct {
			UserID string `json:"userid"`
			OpenID string `json:"openid"`
		}
		if err := c.call(ctx, http.MethodGet, c.Base+"/cgi-bin/auth/getuserinfo?"+q.Encode(), nil, &out); err != nil {
			return err
		}
		raw = out.UserID
		return nil
	})
	if err != nil {
		return Member{}, err
	}
	if raw == "" {
		return Member{}, errNotMember
	}
	m := Member{UserID: strings.ToLower(raw), Name: raw}
	c.displayName(ctx, raw, &m)
	return m, nil
}

// displayName fills in what the contacts show for the member the provider
// named as userid — a courtesy on top of the sign-in, never a condition of
// it: an app that may not read the member leaves the account's name in place.
func (c *Client) displayName(ctx context.Context, userid string, m *Member) {
	_ = c.withToken(ctx, func(token string) error {
		q := url.Values{"access_token": {token}, "userid": {userid}}
		var out struct {
			Name  string `json:"name"`
			Alias string `json:"alias"`
		}
		if err := c.call(ctx, http.MethodGet, c.Base+"/cgi-bin/user/get?"+q.Encode(), nil, &out); err != nil {
			return err
		}
		if out.Name != "" {
			m.Name = out.Name
		}
		m.Alias = out.Alias
		return nil
	})
}

// Card is one app message: a template card to one receiver. TaskID names
// the card for the provider — digits, letters and _-@, at most 128 bytes,
// unique per app — and rides inside the card.
type Card struct {
	// To is the receiver's userid, inside the app's visible range.
	To string
	// Payload is the template_card object.
	Payload json.RawMessage
	TaskID  string
}

// SendResult is what a send answers once it is accepted.
type SendResult struct {
	// MsgID names the message.
	MsgID string
	// ResponseCode updates the card once, within seventy-two hours.
	ResponseCode string
}

// duplicateWindow is how long the provider remembers a request: a send
// with the same body inside it is dropped quietly. A retry of one queued
// row carries the same body and task id, so it posts at most once; two
// different rows never share a task id.
const duplicateWindow = 1800

// SendCard posts a card as the app. A receiver the provider refuses —
// outside the app's visible range, gone, or without a licence — is
// ErrRejected: the message went to nobody, and would go to nobody again.
func (c *Client) SendCard(ctx context.Context, card Card) (SendResult, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(card.Payload, &fields); err != nil {
		return SendResult{}, err
	}
	if card.TaskID != "" {
		fields["task_id"], _ = json.Marshal(card.TaskID)
	}
	body, err := json.Marshal(map[string]any{
		"touser":                   card.To,
		"msgtype":                  "template_card",
		"agentid":                  c.AgentID,
		"template_card":            fields,
		"enable_duplicate_check":   1,
		"duplicate_check_interval": duplicateWindow,
	})
	if err != nil {
		return SendResult{}, err
	}
	var res SendResult
	err = c.withToken(ctx, func(token string) error {
		var out struct {
			InvalidUser    string `json:"invaliduser"`
			UnlicensedUser string `json:"unlicenseduser"`
			ResponseCode   string `json:"response_code"`
			MsgID          string `json:"msgid"`
		}
		err := c.call(ctx, http.MethodPost, c.Base+"/cgi-bin/message/send?access_token="+url.QueryEscape(token), body, &out)
		if err != nil {
			return err
		}
		// A member without a licence is named the same way: the answer is
		// errcode 0, and the message reached nobody.
		if refused(out.InvalidUser+"|"+out.UnlicensedUser, card.To) {
			return fmt.Errorf("%w: %s is outside the app's visible range or has no licence", ErrRejected, card.To)
		}
		res = SendResult{MsgID: out.MsgID, ResponseCode: out.ResponseCode}
		return nil
	})
	return res, err
}

// refused says whether the receiver is among the invalid ones the answer
// names, `|`-separated. The provider spells them in lower case; either
// spelling counts.
func refused(invalid, to string) bool {
	for _, one := range strings.Split(invalid, "|") {
		if one != "" && strings.EqualFold(one, to) {
			return true
		}
	}
	return false
}

// WebhookMessage is a group bot's body: the message type and its content.
type WebhookMessage struct {
	MsgType string
	Content json.RawMessage
}

// Markdown is the content of a markdown message.
func Markdown(text string) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{"content": text})
	return raw
}

// PostWebhook sends to a group's bot. The body names the message type
// twice — as msgtype and as the key of the content. The bot asks for
// nothing but its url, which is why the url is the secret that stays out
// of the queue.
func (c *Client) PostWebhook(ctx context.Context, webhookURL string, m WebhookMessage) error {
	raw, err := json.Marshal(map[string]json.RawMessage{
		"msgtype": json.RawMessage(strconv.Quote(m.MsgType)), m.MsgType: m.Content,
	})
	if err != nil {
		return err
	}
	return c.call(ctx, http.MethodPost, webhookURL, raw, nil)
}
