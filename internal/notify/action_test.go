// action_test.go — T291 (docs/operations/testing.md): a card's approve
// button — what it carries, and what the click comes to.
package notify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/banyan-vcs/banyan/internal/meta"
)

// recordingApprover stands in for the gateway: it notes the call and
// answers what the test scripts.
type recordingApprover struct {
	calls []string
	err   error
}

func (a *recordingApprover) CardApprove(_ context.Context, user, repo string, iid int64) error {
	a.calls = append(a.calls, user+" "+repo+"!"+jsonNumber(iid))
	return a.err
}

func jsonNumber(n int64) string {
	raw, _ := json.Marshal(n)
	return string(raw)
}

// wire decodes a button value the way the provider hands it over.
func wire(v map[string]any) map[string]any {
	raw, _ := json.Marshal(v)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

// TestCardActionsHandle: the click resolves the open_id to the account
// bound through this app, approves as that account, and answers a toast;
// an unknown value, an unbound person and a refused approval each answer
// an error saying which — never a panic, never a dropped link.
func TestCardActionsHandle(t *testing.T) {
	ms := meta.NewMemoryMetaStore()
	for _, id := range []meta.Identity{
		{Provider: "feishu", ExternalID: "on_b", User: "bob", OpenID: "ou_bob", Name: "Bob", Created: 1, Updated: 1},
		{Provider: "lark", ExternalID: "on_c", User: "carol", OpenID: "ou_carol", Name: "Carol", Created: 1, Updated: 1},
	} {
		if err := ms.PutIdentity(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	approver := &recordingApprover{}
	var logged []string
	actions := &CardActions{Provider: "feishu", Identities: ms, Approver: approver, Log: func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}}
	ctx := context.Background()

	// ① The button's value, as the card carries it and as it comes back.
	kind, text := actions.Handle(ctx, "ou_bob", wire(approveValue("proj", 3)))
	if kind != "success" || text != "已批准 proj!3 / approved proj!3" {
		t.Errorf("success answered (%s, %q)", kind, text)
	}
	if !slices.Equal(approver.calls, []string{"bob proj!3"}) {
		t.Errorf("approver called with %v", approver.calls)
	}

	// ② Another version, another act, a missing piece, a junk iid.
	for name, value := range map[string]map[string]any{
		"other version": wire(map[string]any{"v": 2, "a": "approve", "repo": "proj", "iid": 3}),
		"other act":     wire(map[string]any{"v": 1, "a": "merge", "repo": "proj", "iid": 3}),
		"no repo":       wire(map[string]any{"v": 1, "a": "approve", "iid": 3}),
		"no iid":        wire(map[string]any{"v": 1, "a": "approve", "repo": "proj"}),
		"zero iid":      wire(map[string]any{"v": 1, "a": "approve", "repo": "proj", "iid": 0}),
		"empty":         {},
		"nil":           nil,
	} {
		if kind, _ := actions.Handle(ctx, "ou_bob", value); kind != "error" {
			t.Errorf("%s: answered %s", name, kind)
		}
	}
	if len(approver.calls) != 1 {
		t.Errorf("a value banyan does not know reached the approver: %v", approver.calls)
	}

	// ③ Unbound through this app: carol's binding is to another provider,
	// and dave has none. The toast says how to fix it.
	for _, openID := range []string{"ou_carol", "ou_dave", ""} {
		kind, text := actions.Handle(ctx, openID, wire(approveValue("proj", 3)))
		if kind != "error" || !strings.Contains(text, "banyan user sso link feishu") {
			t.Errorf("%s: answered (%s, %q)", openID, kind, text)
		}
	}

	// ④ The approval refused: the reason is the toast's, and the log's.
	approver.err = errors.New("the merge request author cannot approve it")
	kind, text = actions.Handle(ctx, "ou_bob", wire(approveValue("proj", 3)))
	if kind != "error" || text != approver.err.Error() {
		t.Errorf("a refusal answered (%s, %q)", kind, text)
	}
	approver.err = nil
	if !slices.Contains(logged, "notify: bob's approve of proj!3 from a card was refused: the merge request author cannot approve it") {
		t.Errorf("log = %q", logged)
	}
}

// TestCardCarriesTheApproveButton: the group's new-request card carries
// the approve button only when the sink has actions on — with the value
// the handler reads — and no other card does.
func TestCardCarriesTheApproveButton(t *testing.T) {
	_, app, _ := newChat(t)
	m := meta.MergeRequestInfo{Repo: "proj", IID: 7, Title: "the fix", Source: "feat", Target: "main", Author: "alice"}
	buttons := func(payload string) []map[string]any {
		t.Helper()
		var card struct {
			Body struct {
				Elements []struct {
					Tag     string           `json:"tag"`
					Actions []map[string]any `json:"actions"`
				} `json:"elements"`
			} `json:"body"`
		}
		if err := json.Unmarshal([]byte(payload), &card); err != nil {
			t.Fatal(err)
		}
		for _, el := range card.Body.Elements {
			if el.Tag == "action" {
				return el.Actions
			}
		}
		return nil
	}
	link := mrLink("https://b.example", "proj", "/", 7)
	_, plain := app.Render(Event{Kind: Created, Actor: "alice"}, m, link)
	if got := buttons(plain); len(got) != 1 || got[0]["url"] != link {
		t.Errorf("without actions the card's buttons = %v", got)
	}

	app.Actions = true
	_, withButton := app.Render(Event{Kind: Created, Actor: "alice"}, m, link)
	got := buttons(withButton)
	if len(got) != 2 {
		t.Fatalf("with actions the card's buttons = %v", got)
	}
	approve := got[1]
	if approve["type"] != "primary" || approve["text"].(map[string]any)["content"] != "批准 / approve" {
		t.Errorf("the approve button = %v", approve)
	}
	value, _ := json.Marshal(approve["value"])
	if string(value) != `{"a":"approve","iid":7,"repo":"proj","v":1}` {
		t.Errorf("the approve button's value = %s", value)
	}
	// The handler reads exactly that value back.
	if repo, iid, ok := approveTarget(wire(approve["value"].(map[string]any))); !ok || repo != "proj" || iid != 7 {
		t.Errorf("the handler reads (%s, %d, %v) off the button's value", repo, iid, ok)
	}
	for _, kind := range []string{Approved, Reviewed, Commented, Merged, Closed} {
		if _, payload := app.Render(Event{Kind: kind, Actor: "bob"}, m, link); len(buttons(payload)) != 1 {
			t.Errorf("a %s card carries the approve button", kind)
		}
	}
	if !strings.Contains(withButton, `"url":"`+link+`"`) {
		t.Errorf("the view button is gone: %s", withButton)
	}
}
