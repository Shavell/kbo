package main

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Shavell/kbo/internal/controller"
	"github.com/Shavell/kbo/internal/gateway"
)

// An agent that starts while its gateway restarts (an upgrade of kbo, a
// change of the storage) waits for it instead of failing on its first
// request.
func TestOpenGatewayWaitsUntilTheGatewayIsReady(t *testing.T) {
	var asked atomic.Int32
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != gateway.PathReadyz {
			http.NotFound(w, r)
			return
		}
		if asked.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	t.Setenv(controller.EnvGatewayURL, ts.URL)
	t.Setenv(controller.EnvGatewayCA, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})))
	t.Setenv(controller.EnvGatewayToken, "token")
	t.Setenv(controller.EnvPrefix, "backups/b1")
	defer func(wait, poll time.Duration) { gatewayWait, gatewayPoll = wait, poll }(gatewayWait, gatewayPoll)
	gatewayWait, gatewayPoll = 10*time.Second, 10*time.Millisecond

	client, prefix, err := openGateway(context.Background(), controller.EnvGatewayToken, controller.EnvPrefix)
	if err != nil {
		t.Fatalf("openGateway while the gateway becomes ready: %v", err)
	}
	client.Close()
	if prefix != "backups/b1" || asked.Load() != 3 {
		t.Fatalf("openGateway returned prefix %q after %d questions, want backups/b1 after 3", prefix, asked.Load())
	}

	gatewayWait = 100 * time.Millisecond
	asked.Store(-1000)
	if _, _, err := openGateway(context.Background(), controller.EnvGatewayToken, controller.EnvPrefix); err == nil {
		t.Fatal("openGateway returned a gateway that never became ready")
	}
}
