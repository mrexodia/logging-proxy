package loggingproxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMaintenanceEndpointViaRouteDestination(t *testing.T) {
	proxy := NewProxyServer("")
	if err := proxy.AddMaintenanceEndpoint("/503/", MaintenanceOptions{Message: "Back at 18:00 UTC"}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(proxy)
	defer srv.Close()

	// Simulate the operator pointing a route's destination at the 503 endpoint.
	if err := proxy.AddRoute("/vllm/", srv.URL+"/503/", &NoOpLogger{}); err != nil {
		t.Fatal(err)
	}

	resp, err := http.Post(srv.URL+"/vllm/chat/completions", "application/json", strings.NewReader(`{"model":"x","messages":[]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d: %s", resp.StatusCode, body)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("unexpected content type %q", ct)
	}
	if ra := resp.Header.Get("Retry-After"); ra != "60" {
		t.Fatalf("unexpected Retry-After %q", ra)
	}
	var parsed struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatalf("invalid JSON body %s: %v", body, err)
	}
	if parsed.Error.Message != "Back at 18:00 UTC" || parsed.Error.Type != "server_error" || parsed.Error.Code != "maintenance" {
		t.Fatalf("unexpected error payload: %s", body)
	}
}

func TestMaintenanceEndpointDefaultsAndRawBody(t *testing.T) {
	proxy := NewProxyServer("")
	if err := proxy.AddMaintenanceEndpoint("/503", MaintenanceOptions{}); err != nil { // no trailing slash
		t.Fatal(err)
	}
	if err := proxy.AddMaintenanceEndpoint("/down/", MaintenanceOptions{
		Body:              "nope",
		ContentType:       "text/plain",
		RetryAfterSeconds: 5,
	}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(proxy)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/503/anything/nested")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 503 || !strings.Contains(string(body), defaultMaintenanceMessage) {
		t.Fatalf("expected default 503 body, got %d: %s", resp.StatusCode, body)
	}

	resp, err = http.Get(srv.URL + "/down/x")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 503 || string(body) != "nope" || resp.Header.Get("Content-Type") != "text/plain" || resp.Header.Get("Retry-After") != "5" {
		t.Fatalf("raw body options not honored: %d %q %v", resp.StatusCode, body, resp.Header)
	}
}
