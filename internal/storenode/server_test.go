package storenode

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/banyan-vcs/banyan/internal/clusterauth"
)

// The storage node's two ends of the cluster token (docs/storage/ha.md
// §9): its /internal/* surface answers the token alone, on every path
// alike, and its heartbeat carries the token to the refs service.
func TestTheNodeAsksAndCarries(t *testing.T) {
	node := New("s1", t.TempDir(), "http://127.0.0.1:1", "127.0.0.1:1")
	node.Token = "cluster-secret"
	mux := http.NewServeMux()
	node.Register(mux)
	hs := httptest.NewServer(mux)
	t.Cleanup(hs.Close)

	for _, path := range []string{"/internal/status", "/internal/keys", "/internal/pack?repo=r&oid=00", "/internal/no-such-endpoint"} {
		resp, err := http.Get(hs.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "GET %s without the token", path)
	}
	req, err := http.NewRequest(http.MethodGet, hs.URL+"/internal/status", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer cluster-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode, "with the token")
	assert.Contains(t, string(body), `"storage"`)

	// The refs service, asking for the token: the node that carries it
	// registers, the node that does not stays unknown.
	var mu sync.Mutex
	var beats []string
	refs := httptest.NewServer(clusterauth.Token("cluster-secret").Guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		beats = append(beats, string(body))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})))
	t.Cleanup(refs.Close)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bare := New("bare", t.TempDir(), refs.URL, "bare:1")
	go bare.HeartbeatLoop(ctx, 10*time.Millisecond)
	carrier := New("s1", t.TempDir(), refs.URL, "s1:8103")
	carrier.Token = "cluster-secret"
	go carrier.HeartbeatLoop(ctx, 10*time.Millisecond)

	registered := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(beats) >= 3
	}
	if !assert.Eventually(t, registered, 5*time.Second, 10*time.Millisecond, "the heartbeat that carries the token") {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, `{"node_id":"s1","addr":"s1:8103"}`, beats[0], "the first beat is sent at once")
	for _, beat := range beats {
		assert.NotContains(t, beat, "bare:1", "a beat without the token never reaches refs")
	}
}
