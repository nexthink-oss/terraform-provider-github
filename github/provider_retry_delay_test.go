package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

func TestProviderWaitsRetryDelayBetweenRetries(t *testing.T) {
	t.Setenv("GITHUB_OWNER", "")
	t.Setenv("GITHUB_ORGANIZATION", "")

	var requests []time.Time
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests = append(requests, time.Now())
		if len(requests) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = w.Write([]byte(`{"id":1,"login":"org"}`))
	}))
	defer server.Close()

	diags := Provider().Configure(context.Background(), terraform.NewResourceConfigRaw(map[string]any{
		"base_url":       server.URL + "/",
		"owner":          "org",
		"token":          "token",
		"read_delay_ms":  0,
		"retry_delay_ms": 200,
	}))
	if diags.HasError() {
		t.Fatalf("configure: %v", diags)
	}

	if len(requests) != 2 {
		t.Fatalf("got %d requests, want 2: the failed one and its retry", len(requests))
	}
	if waited := requests[1].Sub(requests[0]); waited < 200*time.Millisecond {
		t.Errorf("retried after %s, want at least the 200ms of retry_delay_ms", waited)
	}
}
