package gitwire

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/auth"
	"github.com/banyan-vcs/banyan/internal/meta"
	"github.com/banyan-vcs/banyan/internal/model"
	"github.com/banyan-vcs/banyan/internal/storage"
	"github.com/banyan-vcs/banyan/internal/view"
)

// The negotiate phase tells two empty sessions apart. A client that hangs
// up before commanding anything is the no-op session receive-pack(1) exits
// cleanly on: nothing is written back and the push never reaches the policy
// gate — a registered pre-receive hook is not called. A client that sends
// the flush and nothing else ended its command list on purpose, and gets a
// receipt for the zero updates it asked for.
func TestFinishPushEmptySession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		session string // what the client sends after the advertisement
		receipt bool
	}{
		{name: "hung up before any command", session: "", receipt: false},
		{name: "flush with no command", session: "0000", receipt: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			hookSrv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { calls.Add(1) }))
			defer hookSrv.Close()

			ctx := context.Background()
			ms := meta.NewMemoryMetaStore()
			require.NoError(t, ms.CreateRepo(ctx, "demo", model.SHA1))
			require.NoError(t, ms.SetHook(ctx, "demo", meta.HookInfo{ID: "pre", Events: []string{"pre-receive"}, URL: hookSrv.URL}))
			objects := storage.NewObjectService(ms, storage.NewLocalShardStore(t.TempDir()), []storage.Node{{ID: "n1", Local: true}}, model.SHA1)
			s := &Server{Meta: ms, Objects: objects, Views: view.New(ms, objects, model.SHA1), Algo: model.SHA1}

			var raw bytes.Buffer
			out := newBufWriter(&raw)
			err := s.finishPush(ctx, auth.Identity{}, bufio.NewReader(strings.NewReader(tc.session)), out, VirtualRepo{Repo: "demo"})
			require.NoError(t, err)
			require.NoError(t, out.Flush())

			if !tc.receipt {
				if raw.Len() != 0 {
					t.Fatalf("the no-op session wrote a receipt: %q", raw.String())
				}
				if n := calls.Load(); n != 0 {
					t.Fatalf("pre-receive hook called %d times for a session with no ref command", n)
				}
				return
			}
			if got := raw.String(); !strings.Contains(got, "unpack ok\n") {
				t.Fatalf("a flushed empty command list gets its receipt, got %q", got)
			}
		})
	}
}
