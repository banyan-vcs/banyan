// Package feishu is a small client for the parts of Feishu's open API
// banyan talks to: the authorization-code exchange behind the
// external-identity login (docs/gateway/authorization.md §8g), the user
// behind a user token, the app credential that sends messages as the app's
// bot, the message send itself and the group webhook. Plain net/http on
// purpose: a handful of calls do not justify a vendor SDK. (The one place
// banyan does take the SDK is the long connection the cards' buttons
// answer over, docs/gateway/service-api.md §3.5.) The transport, the
// credential cache and the reading of a refusal are the ones every chat
// platform's client shares (internal/imclient); what is here is Feishu's.
package feishu

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/imclient"
)

// The two public deployments. Each keeps the OAuth token endpoint on an
// accounts.* host of its own.
const (
	DefaultBase = "https://open.feishu.cn"
	LarkBase    = "https://open.larksuite.com"
)

// errUnreachable is a transport failure or a 5xx: the call may be retried.
// Platform carries it.
var errUnreachable = errors.New("feishu: unreachable")

// transientCodes are the refusals a later attempt may not meet: the
// provider's rate limits on one send (230020 a receiver's, 230049 a send
// still in flight, 11232 and 11233 the message service's own) and on the
// app as a whole (99991400).
var transientCodes = map[int]bool{230020: true, 230049: true, 11232: true, 11233: true, 99991400: true}

// tokenGoneCodes are what the API answers when the app credential it was
// handed no longer holds: expired before its time, or dropped when the
// app's secret was reset. A cached credential answered so is worth nothing
// — the next call must fetch a fresh one, not reuse it until its stated
// expiry.
var tokenGoneCodes = map[int]bool{99991663: true, 99991665: true}

// Platform is what the rest of banyan reads of this package's errors: the
// sentinel for "no answer at all", the rate limits, and the codes that say
// the app credential is gone.
var Platform = imclient.Platform{
	Name: "feishu", Unreachable: errUnreachable, RateLimits: transientCodes, Gone: tokenGoneCodes,
}

// tokenGone reports an APIError among tokenGoneCodes.
func tokenGone(err error) bool { return Platform.TokenGone(err) }

// Client is one app's view of the API.
type Client struct {
	// Base is the API origin: https://open.feishu.cn, the Lark host, or a
	// test double.
	Base string
	// Accounts is where /oauth/v3/token lives.
	Accounts  string
	AppID     string
	AppSecret string
	// The transport, the clock and the cached app credential.
	imclient.Caller
}

// New builds the client for one app. An empty base is the public Feishu
// deployment; Lark tenants pass LarkBase.
func New(appID, appSecret, base string) *Client {
	base = strings.TrimRight(base, "/")
	if base == "" {
		base = DefaultBase
	}
	return &Client{Base: base, Accounts: accountsBase(base), AppID: appID, AppSecret: appSecret}
}

// accountsBase maps an API base onto the host that serves the OAuth token
// endpoint: the two public deployments keep it on an accounts.* host, any
// other base (a proxy, a test double) serves it from the same origin.
func accountsBase(base string) string {
	switch strings.TrimRight(base, "/") {
	case DefaultBase:
		return "https://accounts.feishu.cn"
	case LarkBase:
		return "https://accounts.larksuite.com"
	}
	return strings.TrimRight(base, "/")
}

// AuthorizeURL is where a browser is sent to approve a sign-in: the host
// of the token endpoint, with the authorize path.
func (c *Client) AuthorizeURL() string {
	return c.Accounts + "/open-apis/authen/v1/authorize"
}

// envelope is the shape every answer shares; the token endpoint spells its
// message error_description instead of msg.
type envelope struct {
	Code             int    `json:"code"`
	Msg              string `json:"msg"`
	ErrorDescription string `json:"error_description"`
}

// Refusal is the answer's business code and message, as the shared reading
// of an answer takes them (imclient.Platform.Read).
func (e *envelope) Refusal() (code int, msg string) {
	if e.Msg != "" {
		return e.Code, e.Msg
	}
	return e.Code, e.ErrorDescription
}

// call performs one request and reads the answer into out. A transport
// error and a 5xx answer errUnreachable; any other non-200 or non-zero
// code is an APIError.
func (c *Client) call(ctx context.Context, method, endpoint, contentType string, body []byte, headers map[string]string, out any) error {
	status, raw, err := c.Do(ctx, method, endpoint, contentType, body, headers)
	return Platform.Read(status, raw, err, &envelope{}, out)
}

// Token is the authorization-code exchange's answer. The token lives about
// two hours and is one to two kilobytes long — banyan never stores it, it
// reads the user once and mints a credential of its own.
type Token struct {
	AccessToken string `json:"access_token"`
	ExpiresIn   int    `json:"expires_in"`
	Scope       string `json:"scope"`
}

// ExchangeCode trades the one-time authorization code for a user token.
// redirectURI and verifier repeat what the authorize request carried.
func (c *Client) ExchangeCode(ctx context.Context, code, redirectURI, verifier string) (Token, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {c.AppID},
		"client_secret": {c.AppSecret},
		"code":          {code},
	}
	if redirectURI != "" {
		form.Set("redirect_uri", redirectURI)
	}
	if verifier != "" {
		form.Set("code_verifier", verifier)
	}
	var tok Token
	err := c.call(ctx, http.MethodPost, c.Accounts+"/oauth/v3/token",
		"application/x-www-form-urlencoded", []byte(form.Encode()), nil, &tok)
	if err != nil {
		return Token{}, err
	}
	if tok.AccessToken == "" {
		return Token{}, errors.New("feishu: the token exchange answered no access token")
	}
	return tok, nil
}

// User is what the provider knows about the holder of a user token.
// OpenID is unique inside the app, UnionID across one developer's apps,
// UserID across a tenant's apps; Email and EnterpriseEmail are
// administrator-imported contacts the provider does not verify — they name
// things, they never prove identity.
type User struct {
	Name            string `json:"name"`
	EnName          string `json:"en_name"`
	AvatarURL       string `json:"avatar_url"`
	OpenID          string `json:"open_id"`
	UnionID         string `json:"union_id"`
	UserID          string `json:"user_id"`
	Email           string `json:"email"`
	EnterpriseEmail string `json:"enterprise_email"`
	TenantKey       string `json:"tenant_key"`
	EmployeeNo      string `json:"employee_no"`
}

// UserInfo answers the holder of a user token.
func (c *Client) UserInfo(ctx context.Context, userToken string) (User, error) {
	var out struct {
		Data User `json:"data"`
	}
	err := c.call(ctx, http.MethodGet, c.Base+"/open-apis/authen/v1/user_info", "", nil,
		map[string]string{"Authorization": "Bearer " + userToken}, &out)
	return out.Data, err
}

// fetchTenant asks the provider for the app credential.
func (c *Client) fetchTenant(ctx context.Context) (string, time.Duration, error) {
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {c.AppID},
		"client_secret": {c.AppSecret},
	}
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := c.call(ctx, http.MethodPost, c.Accounts+"/oauth/v3/token",
		"application/x-www-form-urlencoded", []byte(form.Encode()), nil, &out); err != nil {
		return "", 0, err
	}
	if out.AccessToken == "" {
		return "", 0, errors.New("feishu: no tenant token in the answer")
	}
	return out.AccessToken, time.Duration(out.ExpiresIn) * time.Second, nil
}

// Message is one message to one receiver. Content is the JSON structure of
// the message type, serialized; Text builds the common one.
type Message struct {
	// ReceiveIDType is one of open_id, union_id, user_id, email, chat_id.
	ReceiveIDType string
	ReceiveID     string
	// MsgType is text, post, interactive (a card), image, file, ...
	MsgType string
	Content string
	// UUID deduplicates: the same value succeeds at most once in an hour.
	UUID string
}

// Text is the content of a plain-text message.
func Text(text string) json.RawMessage {
	raw, _ := json.Marshal(map[string]string{"text": text})
	return raw
}

// SendMessage posts a message as the app's bot and answers its id. The
// receiver must be inside the bot's availability range. A credential the
// API calls gone costs one refetch and one resend — and then the answer
// stands.
func (c *Client) SendMessage(ctx context.Context, m Message) (string, error) {
	var id string
	err := c.WithToken(ctx, c.fetchTenant, tokenGone, func(token string) (err error) {
		id, err = c.sendMessage(ctx, token, m)
		return err
	})
	return id, err
}

func (c *Client) sendMessage(ctx context.Context, token string, m Message) (string, error) {
	body := map[string]string{"receive_id": m.ReceiveID, "msg_type": m.MsgType, "content": m.Content}
	if m.UUID != "" {
		body["uuid"] = m.UUID
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return "", err
	}
	q := url.Values{"receive_id_type": {m.ReceiveIDType}}
	var out struct {
		Data struct {
			MessageID string `json:"message_id"`
		} `json:"data"`
	}
	err = c.call(ctx, http.MethodPost, c.Base+"/open-apis/im/v1/messages?"+q.Encode(),
		"application/json", raw, map[string]string{"Authorization": "Bearer " + token}, &out)
	return out.Data.MessageID, err
}

// WebhookMessage is a group custom bot's body: the message type and its
// content.
type WebhookMessage struct {
	MsgType string          `json:"msg_type"`
	Content json.RawMessage `json:"content"`
}

// PostWebhook sends to a group custom bot. With a secret the body carries
// the timestamp and the signature the bot is configured to demand.
func (c *Client) PostWebhook(ctx context.Context, webhookURL, secret string, m WebhookMessage) error {
	body := struct {
		Timestamp int64           `json:"timestamp,omitempty"`
		Sign      string          `json:"sign,omitempty"`
		MsgType   string          `json:"msg_type"`
		Content   json.RawMessage `json:"content"`
	}{MsgType: m.MsgType, Content: m.Content}
	if secret != "" {
		body.Timestamp = c.Clock().Unix()
		body.Sign = Sign(secret, body.Timestamp)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return c.call(ctx, http.MethodPost, webhookURL, "application/json", raw, nil, nil)
}

// Sign is the webhook signature the provider verifies: HMAC-SHA256 keyed
// by "timestamp\nsecret" over nothing, Base64.
func Sign(secret string, timestamp int64) string {
	mac := hmac.New(sha256.New, []byte(fmt.Sprintf("%d\n%s", timestamp, secret)))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}
