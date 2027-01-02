package main

// The long link (docs/gateway/service-api.md §3.5): one connection per app
// whose cards carry buttons, dialed out by this process — the deployment
// listens for nothing. The provider pushes each click down it, and the
// answer is a toast on the card. Reconnection is the SDK's; the log sees
// the link come up, drop, come back and close.
import (
	"context"
	"fmt"
	"log"
	"time"

	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"

	"github.com/banyan-vcs/banyan/internal/config"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/notify"
)

// publicBase is the provider's public deployment, when a provider's
// base_url names none.
const publicBase = "https://open.feishu.cn"

// cardLinks are the running connections.
type cardLinks struct{ clients []*larkws.Client }

// startCardLinks dials a long link for every app sink when card actions
// are on. A click resolves the person through the identity table and
// approves through the gateway's own gate (approver is the API server).
// Nil when there is nothing to run.
func startCardLinks(ctx context.Context, cfg *config.Config, ms meta.MetaStore, approver notify.Approver) *cardLinks {
	if !cfg.Notify.CardActions {
		return nil
	}
	identities, ok := ms.(meta.IdentityStore)
	if !ok {
		log.Printf("notify: card actions off: the metadata plane has no identity table")
		return nil
	}
	apps := map[string]config.SSOProvider{}
	for _, p := range cfg.Auth.SSO {
		apps[p.ID] = p
	}
	links := &cardLinks{}
	seen := map[string]bool{}
	for _, s := range cfg.Notify.Sinks {
		// The app's bot is the sign-in's own application: its link is
		// dialed once, however many sinks post as it. A webhook takes no
		// link — nothing comes back from a group.
		if s.Kind != config.SinkFeishuApp || seen[s.Provider] {
			continue
		}
		seen[s.Provider] = true
		provider, ok := apps[s.Provider]
		if !ok {
			continue // the config's validation refuses this before here
		}
		actions := &notify.CardActions{Provider: provider.ID, Identities: identities, Approver: approver, Log: log.Printf}
		links.clients = append(links.clients, newLink(ctx, provider, actions))
	}
	return links
}

// newLink builds one app's connection and starts it in the background. It
// ends with the context; a failure before that is logged, once.
func newLink(ctx context.Context, provider config.SSOProvider, actions *notify.CardActions) *larkws.Client {
	domain := provider.BaseURL
	if domain == "" {
		domain = publicBase
	}
	// The dispatcher comes with the SDK's own logger; from here on its
	// complaints go where banyand's do.
	d := dispatcher.NewEventDispatcher("", "")
	d.Config.Logger = sdkLog{}
	d.OnP2CardActionTrigger(cardHandler(actions))
	client := larkws.NewClient(provider.AppID, provider.AppSecret,
		larkws.WithEventHandler(d),
		larkws.WithDomain(domain),
		larkws.WithLogLevel(larkcore.LogLevelWarn),
		larkws.WithLogger(sdkLog{}),
		larkws.WithOnReady(func() { log.Printf("notify: %s's long link is up (card actions come back over it)", provider.ID) }),
		larkws.WithOnReconnecting(func() { log.Printf("notify: %s's long link dropped; reconnecting", provider.ID) }),
		larkws.WithOnReconnected(func() { log.Printf("notify: %s's long link is back", provider.ID) }),
		larkws.WithOnDisconnected(func() { log.Printf("notify: %s's long link closed", provider.ID) }),
		larkws.WithOnError(func(err error) { log.Printf("notify: %s's long link: %v", provider.ID, err) }),
	)
	go func() {
		if err := client.Start(ctx); err != nil && ctx.Err() == nil {
			log.Printf("notify: %s's long link stopped: %v", provider.ID, err)
		}
	}()
	return client
}

// cardHandler is what the provider's click reaches. Whatever happened, the
// answer is a toast: an error would be the provider's to show, and a panic
// left to the SDK would only be logged — the click would go unanswered.
func cardHandler(actions *notify.CardActions) func(context.Context, *callback.CardActionTriggerEvent) (*callback.CardActionTriggerResponse, error) {
	return func(ctx context.Context, event *callback.CardActionTriggerEvent) (resp *callback.CardActionTriggerResponse, err error) {
		defer func() {
			if p := recover(); p != nil {
				log.Printf("notify: a card action panicked: %v", p)
				resp, err = toast("error", "banyan 没做成 / banyan failed to do it"), nil
			}
		}()
		// A click without an operator or an action is one by nobody with a
		// value banyan does not know: the handler's own refusal answers it.
		var openID string
		var value map[string]any
		if e := event.Event; e != nil {
			if e.Operator != nil {
				openID = e.Operator.OpenID
			}
			if e.Action != nil {
				value = e.Action.Value
			}
		}
		kind, text := actions.Handle(ctx, openID, value)
		return toast(kind, text), nil
	}
}

func toast(kind, text string) *callback.CardActionTriggerResponse {
	return &callback.CardActionTriggerResponse{Toast: &callback.Toast{Type: kind, Content: text}}
}

// close ends every link and waits for their workers, for a while.
func (l *cardLinks) close() {
	if l == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, client := range l.clients {
		_ = client.CloseAndWait(ctx)
	}
}

// sdkLog carries the SDK's warnings and errors into banyand's log; its
// chatter below that stays out.
type sdkLog struct{}

func (sdkLog) Debug(context.Context, ...interface{}) {}
func (sdkLog) Info(context.Context, ...interface{})  {}
func (sdkLog) Warn(_ context.Context, args ...interface{}) {
	log.Printf("notify: long link: %s", fmt.Sprint(args...))
}

func (sdkLog) Error(_ context.Context, args ...interface{}) {
	log.Printf("notify: long link: %s", fmt.Sprint(args...))
}
