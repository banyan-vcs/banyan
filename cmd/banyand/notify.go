package main

// The notification queue's wiring (docs/gateway/service-api.md §3.4): one
// emitter for the merge-request handlers, one worker delivering to the
// configured sinks. An app bot is the same application the people bound
// their identity through, so the sinks share the sign-in's clients
// (providers.go).
import (
	"log"
	"strings"
	"time"

	"github.com/banyan-vcs/banyan/internal/config"
	"github.com/banyan-vcs/banyan/internal/feishu"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/notify"
	"github.com/banyan-vcs/banyan/internal/wecom"
)

// wireNotify builds the emitter and the worker over the metadata plane's
// outbox, its app sinks on the providers' clients. The log line names the
// sinks and nothing of the webhooks' urls — those carry the bots' tokens.
func wireNotify(cfg *config.Config, ms meta.MetaStore, clients *providerClients) (*notify.Emitter, *notify.Worker) {
	outbox, _ := ms.(meta.OutboxStore)
	requests, _ := ms.(meta.MergeRequestStore)
	if outbox == nil || requests == nil {
		// Name the table that is missing, for the administrator who ran one
		// schema step too few.
		missing := "outbox"
		if outbox != nil {
			missing = "merge request"
		}
		log.Printf("notify: not wired: the metadata plane has no %s table", missing)
		return nil, nil
	}
	identities, _ := ms.(meta.IdentityStore)
	var sinks []notify.Sink
	var names []string
	for _, s := range cfg.Notify.Sinks {
		name := config.SinkName(s.Kind, s.Provider, s.URL)
		switch s.Kind {
		case config.SinkFeishuApp:
			sinks = append(sinks, &notify.AppSink{Provider: s.Provider, ChatID: s.ChatID, Client: clients.feishu[s.Provider], Actions: cfg.Notify.CardActions})
		case config.SinkFeishuWebhook:
			// A webhook's client carries no credential: nothing to share.
			sinks = append(sinks, &notify.WebhookSink{ID: name, URL: s.URL, Secret: s.Secret, Client: feishu.New("", "", "")})
		case config.SinkWeComApp:
			sinks = append(sinks, &notify.WecomAppSink{Provider: s.Provider, Client: clients.wecom[s.Provider]})
		case config.SinkWeComWebhook:
			sinks = append(sinks, &notify.WecomWebhookSink{ID: name, URL: s.URL, Client: wecom.New("", "", 0, "")})
		}
		names = append(names, name)
	}
	log.Printf("notify: sinks %s (merge-request events → the chat)", strings.Join(names, ", "))
	return &notify.Emitter{
		Outbox: outbox, MergeRequests: requests, Identities: identities,
		Sinks: sinks, WebURL: cfg.WebURL,
	}, &notify.Worker{
		Outbox: outbox, Sinks: sinks,
		Interval: time.Duration(cfg.Notify.PollIntervalSec) * time.Second,
	}
}
