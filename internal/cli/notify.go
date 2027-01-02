// notify.go — the notification queue's commands over the JSON API
// (docs/client/cli.md §5c, docs/gateway/service-api.md §3.4): a test
// message to prove the channel end to end, and what became of the recent
// ones. The queue is the administrators' to read; the test message is
// everybody's to send — to themselves.
package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/banyan-vcs/banyan/internal/apitypes"
)

func newNotifyCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	parent := &cobra.Command{
		Use:   "notify",
		Short: "merge-request notifications: a test message to yourself, the queue's recent rows",
		RunE: familyRun(stderr,
			"notify: want test | ls",
			"notify: unknown subcommand %q (want test, ls)"),
	}
	parent.AddCommand(
		newNotifyTestCmd(wsRoot, stdout, stderr),
		newNotifyLsCmd(wsRoot, stdout, stderr),
	)
	return parent
}

// newNotifyTestCmd is `notify test`: queues the test card to the caller
// through every app their account has bound. The answer counts the
// messages — delivery is the server's worker, and `notify ls` says how it
// went. Zero means nothing was queued — the account is bound to none of
// the configured apps, or no app sink is configured — not a fault of the
// channel.
func newNotifyTestCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	return &cobra.Command{
		Use:   "test",
		Short: "queue a test message to yourself, through the apps your account has bound",
		Args:  cobra.NoArgs,
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, _ []string) error {
			var res apitypes.SendTestNotificationResponse
			return r.callJSON(out, http.MethodPost, "/api/v1/notify/test", map[string]any{}, &res, func() {
				if res.Queued == 0 {
					fmt.Fprintln(out.stdout, "queued 0: your account is bound to none of the configured apps (or none is configured) — `banyan user sso link <provider>` first")
					return
				}
				fmt.Fprintf(out.stdout, "queued %d — the worker delivers it; `banyan notify ls` says how it went\n", res.Queued)
			})
		}),
	}
}

// newNotifyLsCmd is `notify ls`: the queue's recent rows, newest first —
// what the event was, which sink and receiver took it, how it stands and
// why it failed when it did. Administrators only.
func newNotifyLsCmd(wsRoot *string, stdout, stderr io.Writer) *cobra.Command {
	var limit int
	cmd := &cobra.Command{
		Use:   "ls",
		Short: "the queue's recent rows, newest first (administrators)",
		Args:  cobra.NoArgs,
		RunE: apiRun(wsRoot, false, stdout, stderr, func(r *remote, out output, _ []string) error {
			q := url.Values{}
			if limit != 50 {
				q.Set("limit", strconv.Itoa(limit))
			}
			var list apitypes.ListNotificationsResponse
			return r.callJSON(out, http.MethodGet, withQuery("/api/v1/notify", q), nil, &list, func() {
				if len(list.Notifications) == 0 {
					fmt.Fprintln(out.stdout, "the queue is empty")
					return
				}
				for _, n := range list.Notifications {
					what := n.Event
					if n.Repo != "" {
						what = fmt.Sprintf("%s %s!%d", n.Event, n.Repo, n.Iid)
					}
					standing := n.Status
					switch {
					case n.Status == "pending" && n.Attempts > 0:
						standing += fmt.Sprintf(" (retry %s)", time.Unix(n.NextAttempt, 0).Format(time.RFC3339))
					case n.Status == "sent":
						standing += " " + time.Unix(n.SentAt, 0).Format(time.RFC3339)
					}
					fmt.Fprintf(out.stdout, "%s\t%s\t%s\t%s\t%s", n.Id, what, n.Sink, n.ReceiveId, standing)
					if n.LastError != "" {
						fmt.Fprintf(out.stdout, "\t%s", n.LastError)
					}
					fmt.Fprintln(out.stdout)
				}
			})
		}),
	}
	cmd.Flags().IntVar(&limit, "limit", 50, "the most rows to list, 1 to 500")
	return cmd
}
