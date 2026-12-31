package cli

// The long lane (docs/client/cli.md §5b): a call that outlasts the ordinary
// client's limit still comes back, where the ordinary lane gives up.

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/banyan-vcs/banyan/internal/apitypes"
)

func TestLongCallRidesTheClientWithoutATimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	}))
	defer srv.Close()
	c := newClient(srv.URL)
	c.http.Timeout = 50 * time.Millisecond // the ordinary lane's limit, shrunk
	r := &remote{server: srv.URL, client: c}

	var res apitypes.OkResponse
	require.NoError(t, r.callJSONLong(output{}, http.MethodPost, "/api/v1/meta/backup", nil, &res, nil),
		"the long lane has no limit of its own")
	assert.True(t, res.Ok)
	assert.Error(t, r.callJSON(output{}, http.MethodGet, "/api/v1/cluster/nodes", nil, &res, nil),
		"the ordinary lane gives up at its limit")
}
