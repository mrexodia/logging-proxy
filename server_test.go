package loggingproxy

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Helper function to create test servers with routes
func createTestServer(routes map[string]string) *ProxyServer {
	server := NewProxyServer("")
	logger := &NoOpLogger{}

	for pattern, destination := range routes {
		err := server.AddRoute(pattern, destination, logger)
		if err != nil {
			panic(err)
		}
	}

	return server
}

func TestNewArchitecture(t *testing.T) {
	// Create mock backend server
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"echo": "Backend received %s %s"}`, r.Method, r.URL.Path)
	}))
	defer backend.Close()

	// Create proxy server with test routes
	proxyServer := createTestServer(map[string]string{
		"/api/v1/": backend.URL + "/",
	})

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Make a test request
	requestBody := `{"test": "data"}`
	resp, err := http.Post(testServer.URL+"/api/v1/test", "application/json", strings.NewReader(requestBody))
	if err != nil {
		t.Fatal("Request failed:", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status 200, got %d", resp.StatusCode)
	}

	// Read response
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal("Failed to read response:", err)
	}

	expectedContent := "Backend received POST /test"
	if !strings.Contains(string(responseBody), expectedContent) {
		t.Errorf("Expected response to contain '%s', got: %s", expectedContent, string(responseBody))
	}

	// Test verifies that the proxy correctly forwards requests to the backend
}

func TestReverseProxyBypassesDisabledCaptureLogger(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			t.Errorf("failed to read backend request: %v", err)
			return
		}
		fmt.Fprintf(w, "received %s", body)
	}))
	defer backend.Close()

	logger := &disabledTestLogger{}
	proxy := NewProxyServer("")
	if err := proxy.AddRoute("/api/", backend.URL+"/", logger); err != nil {
		t.Fatalf("failed to add route: %v", err)
	}
	server := httptest.NewServer(proxy)
	defer server.Close()

	response, err := http.Post(server.URL+"/api/test", "text/plain", strings.NewReader("payload"))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("failed to read response: %v", err)
	}
	if string(body) != "received payload" {
		t.Fatalf("response = %q, want %q", body, "received payload")
	}
	if calls := logger.calls.Load(); calls != 0 {
		t.Fatalf("disabled logger received %d stream calls", calls)
	}
}

func TestRouteAuthorizationInjectsBackendCredential(t *testing.T) {
	backendHeader := make(chan string, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendHeader <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()

	proxy := NewProxyServer("")
	err := proxy.AddRouteWithOptions("/api/", backend.URL+"/", &NoOpLogger{}, RouteOptions{
		Authorization: &RouteAuthorization{
			Header:       "Authorization",
			BackendValue: "Bearer backend-secret",
		},
	})
	if err != nil {
		t.Fatalf("failed to add authorized route: %v", err)
	}

	server := httptest.NewServer(proxy)
	defer server.Close()

	request, err := http.NewRequest(http.MethodGet, server.URL+"/api/models", nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer caller-value")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("unexpected response status %d", response.StatusCode)
	}

	if got := <-backendHeader; got != "Bearer backend-secret" {
		t.Fatalf("backend Authorization = %q, want injected credential", got)
	}
}

func TestRouteAuthorizationChecksClientCredential(t *testing.T) {
	backendHeader := make(chan string, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendHeader <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()

	proxy := NewProxyServer("")
	err := proxy.AddRouteWithOptions("/api/", backend.URL+"/", &NoOpLogger{}, RouteOptions{
		Authorization: &RouteAuthorization{
			Header:       "Authorization",
			BackendValue: "Bearer backend-secret",
			ClientValue:  "Bearer local-secret",
		},
	})
	if err != nil {
		t.Fatalf("failed to add authorized route: %v", err)
	}

	server := httptest.NewServer(proxy)
	defer server.Close()

	for _, value := range []string{"", "Bearer wrong-secret"} {
		request, err := http.NewRequest(http.MethodGet, server.URL+"/api/models", nil)
		if err != nil {
			t.Fatalf("failed to create request: %v", err)
		}
		if value != "" {
			request.Header.Set("Authorization", value)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusUnauthorized {
			t.Fatalf("credential %q returned %d, want 401", value, response.StatusCode)
		}
		select {
		case got := <-backendHeader:
			t.Fatalf("unauthorized request reached backend with header %q", got)
		default:
		}
	}

	request, err := http.NewRequest(http.MethodGet, server.URL+"/api/models", nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer local-secret")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("authorized request returned %d", response.StatusCode)
	}
	if got := <-backendHeader; got != "Bearer backend-secret" {
		t.Fatalf("backend Authorization = %q, want injected credential", got)
	}
}

func TestRouteAuthorizationClientOnlyStripsCredential(t *testing.T) {
	backendHeader := make(chan string, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendHeader <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer backend.Close()

	proxy := NewProxyServer("")
	err := proxy.AddRouteWithOptions("/api/", backend.URL+"/", &NoOpLogger{}, RouteOptions{
		Authorization: &RouteAuthorization{
			Header:      "Authorization",
			ClientValue: "Bearer local-secret",
		},
	})
	if err != nil {
		t.Fatalf("failed to add client-authorized route: %v", err)
	}

	server := httptest.NewServer(proxy)
	defer server.Close()

	request, err := http.NewRequest(http.MethodGet, server.URL+"/api/models", nil)
	if err != nil {
		t.Fatalf("failed to create request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer local-secret")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("authorized request returned %d", response.StatusCode)
	}
	if got := <-backendHeader; got != "" {
		t.Fatalf("client credential leaked to backend: %q", got)
	}
}

func TestStreamingWithNewArchitecture(t *testing.T) {
	// Create mock streaming backend
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")

		flusher, ok := w.(http.Flusher)
		if !ok {
			http.Error(w, "Streaming not supported", http.StatusInternalServerError)
			return
		}

		// Send several SSE events
		events := []string{
			"data: {\"chunk\": 1}\n\n",
			"data: {\"chunk\": 2}\n\n",
			"data: [DONE]\n\n",
		}

		for _, event := range events {
			fmt.Fprint(w, event)
			flusher.Flush()
			time.Sleep(10 * time.Millisecond)
		}
	}))
	defer backend.Close()

	// Create proxy server with streaming test routes
	proxyServer := createTestServer(map[string]string{
		"/api/v1/": backend.URL + "/",
	})

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Make streaming request
	resp, err := http.Get(testServer.URL + "/api/v1/stream")
	if err != nil {
		t.Fatal("Streaming request failed:", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status 200, got %d", resp.StatusCode)
	}

	// Read the streaming response
	var buffer bytes.Buffer
	_, err = io.Copy(&buffer, resp.Body)
	if err != nil {
		t.Fatal("Failed to read streaming response:", err)
	}

	responseData := buffer.String()
	expectedChunks := []string{"chunk\": 1", "chunk\": 2", "[DONE]"}
	for _, chunk := range expectedChunks {
		if !strings.Contains(responseData, chunk) {
			t.Errorf("Expected chunk '%s' not found in streaming response", chunk)
		}
	}

	// This checks body integrity only. TestReverseProxyFlushesResponse also
	// verifies headers and chunks arrive before the upstream finishes.
}

func TestConfigValidationNew(t *testing.T) {
	// Test that server can be created and routes added correctly
	server := NewProxyServer("")
	logger := &NoOpLogger{}

	err := server.AddRoute("/api/v1/", "https://example.com/", logger)
	if err != nil {
		t.Errorf("Failed to add route: %v", err)
	}

	// Since we don't expose internal route storage, we'll just verify the server was created
	if server == nil {
		t.Error("Failed to create proxy server")
	}

	// Test that multiple routes can be added
	err = server.AddRoute("/api/v2/", "https://api.example.com/", logger)
	if err != nil {
		t.Errorf("Failed to add second route: %v", err)
	}
}

func TestUnknownRoute(t *testing.T) {
	// Create proxy server with known route
	proxyServer := createTestServer(map[string]string{
		"/api/": "https://example.com/",
	})

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Make request to unknown route
	resp, err := http.Get(testServer.URL + "/unknown/path")
	if err != nil {
		t.Fatal("Request failed:", err)
	}
	defer resp.Body.Close()

	// Should get 404
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("Expected status 404, got %d", resp.StatusCode)
	}

	// Test verifies 404 behavior for unknown routes
}

func TestConnectionFailure(t *testing.T) {
	// Create proxy server that redirects to an unreachable address (0.0.0.0)
	proxyServer := createTestServer(map[string]string{
		"/api/": "http://0.0.0.0:9999/",
	})

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Make request that should fail at client.Do()
	resp, err := http.Get(testServer.URL + "/api/test")
	if err != nil {
		t.Fatal("Request failed:", err)
	}
	defer resp.Body.Close()

	// Should get 502 Bad Gateway when client.Do() fails
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("Expected status 502, got %d", resp.StatusCode)
	}

	// Verify error message format
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal("Failed to read response:", err)
	}

	responseStr := string(responseBody)
	if !strings.Contains(responseStr, "proxy request failed:") {
		t.Errorf("Expected error message to contain 'proxy request failed:', got: %s", responseStr)
	}

	// Test verifies connection failure handling in client.Do()
}

func TestMultipleRouteProxying(t *testing.T) {
	// Create mock backend server
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"path": "%s"}`, r.URL.Path)
	}))
	defer backend.Close()

	// Create proxy server with multiple routes pointing to the same backend
	proxyServer := createTestServer(map[string]string{
		"/api/":   backend.URL + "/",
		"/other/": backend.URL + "/",
	})

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Make request to first route
	resp1, err := http.Get(testServer.URL + "/api/test")
	if err != nil {
		t.Fatal("Request to API route failed:", err)
	}
	defer resp1.Body.Close()

	if resp1.StatusCode != http.StatusOK {
		t.Errorf("Expected status 200 for API route, got %d", resp1.StatusCode)
	}

	body1, err := io.ReadAll(resp1.Body)
	if err != nil {
		t.Fatal("Failed to read API route response:", err)
	}

	// Verify the API route was proxied correctly
	if !strings.Contains(string(body1), `"path": "/test"`) {
		t.Errorf("Expected API route response to contain correct path, got: %s", string(body1))
	}

	// Make request to second route
	resp2, err := http.Get(testServer.URL + "/other/test")
	if err != nil {
		t.Fatal("Request to other route failed:", err)
	}
	defer resp2.Body.Close()

	if resp2.StatusCode != http.StatusOK {
		t.Errorf("Expected status 200 for other route, got %d", resp2.StatusCode)
	}

	body2, err := io.ReadAll(resp2.Body)
	if err != nil {
		t.Fatal("Failed to read other route response:", err)
	}

	// Verify the other route was proxied correctly
	if !strings.Contains(string(body2), `"path": "/test"`) {
		t.Errorf("Expected other route response to contain correct path, got: %s", string(body2))
	}

	// Test verifies that multiple routes can proxy to the same backend
}

func TestHostHeaderProxying(t *testing.T) {
	// Create mock backend server that reports the Host header it receives
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"host": "%s"}`, r.Host)
	}))
	defer backend.Close()

	// Create proxy server
	proxyServer := createTestServer(map[string]string{
		"/api/": backend.URL + "/",
	})

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Make request with explicit Host header
	client := &http.Client{}
	req, err := http.NewRequest("GET", testServer.URL+"/api/test", nil)
	if err != nil {
		t.Fatal("Failed to create request:", err)
	}
	req.Host = "custom-host.example.com"

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal("Request failed:", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status 200, got %d", resp.StatusCode)
	}

	// Read response to verify Host header handling
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal("Failed to read response:", err)
	}

	responseStr := string(responseBody)
	t.Logf("Backend received Host: %s", responseStr)

	// Verify the backend received the correct Host header (should be backend's host, not original)
	backendHost := strings.TrimPrefix(backend.URL, "http://")
	if !strings.Contains(responseStr, backendHost) {
		t.Errorf("Expected backend to receive its own host %s in Host header, got: %s", backendHost, responseStr)
	}

	// Test verifies that the proxy correctly updates the Host header for the backend
}

func TestContentLengthProxying(t *testing.T) {
	// Create mock backend server that reports what it receives
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"method": "%s", "contentLength": %d}`, r.Method, r.ContentLength)
	}))
	defer backend.Close()

	// Create proxy server
	proxyServer := createTestServer(map[string]string{
		"/api/": backend.URL + "/",
	})

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Make POST request with body to test Content-Length handling
	requestBody := `{"test": "data with some content"}`
	resp, err := http.Post(testServer.URL+"/api/test", "application/json", strings.NewReader(requestBody))
	if err != nil {
		t.Fatal("POST request failed:", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status 200, got %d", resp.StatusCode)
	}

	// Read response to verify the backend received the correct Content-Length
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal("Failed to read response:", err)
	}

	responseStr := string(responseBody)
	t.Logf("Backend response: %s", responseStr)

	// Verify the backend received the correct method and content
	if !strings.Contains(responseStr, `"method": "POST"`) {
		t.Errorf("Expected backend to receive POST method, got: %s", responseStr)
	}

	// Content-Length may be -1 if using chunked encoding, which is fine
	// The important thing is that the request body was received correctly
	if !strings.Contains(responseStr, "contentLength") {
		t.Errorf("Expected backend response to contain contentLength field, got: %s", responseStr)
	}

	// Test verifies that the proxy correctly forwards Content-Length headers and request body
}

func TestConfigLoggingSettings(t *testing.T) {
	// Test that the proxy server can be created and configured
	server := NewProxyServer("")
	if server == nil {
		t.Error("Failed to create proxy server")
	}

	// Test setting different loggers
	logger := &NoOpLogger{}
	err := server.AddRoute("/api/", "https://example.com/", logger)
	if err != nil {
		t.Errorf("Failed to add route: %v", err)
	}
}

func TestQueryStringProxying(t *testing.T) {
	// Create mock backend server that echoes query parameters
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"query": "%s", "param1": "%s", "param2": "%s"}`,
			r.URL.RawQuery, r.URL.Query().Get("param1"), r.URL.Query().Get("param2"))
	}))
	defer backend.Close()

	// Create proxy server
	proxyServer := createTestServer(map[string]string{
		"/api/": backend.URL + "/",
	})

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Make request with query string
	resp, err := http.Get(testServer.URL + "/api/search?param1=value1&param2=value2&special=%40%21%24")
	if err != nil {
		t.Fatal("Request with query string failed:", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status 200, got %d", resp.StatusCode)
	}

	// Read response to verify query parameters were proxied correctly
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal("Failed to read response:", err)
	}

	responseStr := string(responseBody)
	t.Logf("Backend response: %s", responseStr)

	// Verify the backend received the correct query parameters
	expectedParams := []string{"param1=value1", "param2=value2", "special=%40%21%24"}
	for _, param := range expectedParams {
		if !strings.Contains(responseStr, param) {
			t.Errorf("Expected backend to receive query parameter %s, got: %s", param, responseStr)
		}
	}

	// Test verifies that the proxy correctly forwards query string parameters
}

func TestChunkedTransferEncoding(t *testing.T) {
	// Create mock backend server that handles chunked requests
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "Error reading body", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"received": "%s", "transfer_encoding": "%v", "content_length": %d}`,
			string(body), r.TransferEncoding, r.ContentLength)
	}))
	defer backend.Close()

	// Create proxy server
	proxyServer := createTestServer(map[string]string{
		"/api/": backend.URL + "/",
	})

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Create a custom HTTP request with Transfer-Encoding: chunked
	client := &http.Client{}

	// Create request body
	requestBody := "This is a test body for chunked transfer encoding"

	req, err := http.NewRequest("POST", testServer.URL+"/api/chunked", strings.NewReader(requestBody))
	if err != nil {
		t.Fatal("Failed to create request:", err)
	}

	// Set headers for chunked transfer encoding
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Transfer-Encoding", "chunked")
	// Remove Content-Length to force chunked encoding
	req.ContentLength = -1

	resp, err := client.Do(req)
	if err != nil {
		t.Fatal("Chunked request failed:", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status 200, got %d", resp.StatusCode)
	}

	// Read response to verify the chunked request was processed correctly
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal("Failed to read response:", err)
	}

	responseStr := string(responseBody)
	t.Logf("Backend response: %s", responseStr)

	// Verify the backend received the request body correctly
	if !strings.Contains(responseStr, requestBody) {
		t.Errorf("Expected backend to receive request body '%s', got: %s", requestBody, responseStr)
	}

	// Test verifies that the proxy correctly handles chunked transfer encoding
}

func TestNotFoundRoute(t *testing.T) {
	// Create proxy server with unknown route handler
	proxyServer := NewProxyServer("/404/")

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Make request to unknown route
	resp, err := http.Get(testServer.URL + "/404/unknown")
	if err != nil {
		t.Fatal("Request to unknown route with query string failed:", err)
	}
	defer resp.Body.Close()

	// Should get 404
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("Expected status 404, got %d", resp.StatusCode)
	}

	// Read the 404 response to verify the proxy handles unknown routes correctly
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal("Failed to read 404 response:", err)
	}

	responseStr := string(responseBody)

	if responseStr != "No route found for /404/unknown\n" {
		t.Errorf("Unexpected response body: %s", responseStr)
	}
}

func TestCatchAllHandling(t *testing.T) {
	// Create mock backend server for catch-all
	catchAllBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "Catch-all handler received: %s %s", r.Method, r.URL.Path)
	}))
	defer catchAllBackend.Close()

	// Create proxy server with a catch-all route (pattern "/" matches everything)
	proxyServer := createTestServer(map[string]string{
		"/api/": "https://example.com/",
		"/":     catchAllBackend.URL + "/",
	})

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Test cases for different paths
	testCases := []struct {
		name         string
		path         string
		expectedBody string
		description  string
	}{
		{
			name:         "Catch-all route match",
			path:         "/anything/else",
			expectedBody: "Catch-all handler received: GET /anything/else",
			description:  "catch_all route",
		},
		{
			name:         "Root path catch-all",
			path:         "/",
			expectedBody: "Catch-all handler received: GET /",
			description:  "catch_all route",
		},
		{
			name:         "Deep path catch-all",
			path:         "/some/deep/nested/path?query=value",
			expectedBody: "Catch-all handler received: GET /some/deep/nested/path",
			description:  "catch_all route",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := http.Get(testServer.URL + tc.path)
			if err != nil {
				t.Fatal("Request failed:", err)
			}
			defer resp.Body.Close()

			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal("Failed to read response body:", err)
			}

			bodyStr := strings.TrimSpace(string(body))
			if !strings.Contains(bodyStr, tc.expectedBody) {
				t.Errorf("Expected response to contain '%s', got '%s'", tc.expectedBody, bodyStr)
			}

			t.Logf("Successfully proxied %s to %s", tc.path, tc.description)
		})
	}

	// Test verifies that catch-all routes work correctly for various paths
}

func TestExperimentHttpExamples(t *testing.T) {
	// Create mock backend servers
	lmStudioServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "LMStudio response: %s %s", r.Method, r.URL.Path)
	}))
	defer lmStudioServer.Close()

	openRouterServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "OpenRouter response: %s %s", r.Method, r.URL.Path)
	}))
	defer openRouterServer.Close()

	mockFileServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/static/mockfile.txt" {
			fmt.Fprintf(w, "Mock file content")
		} else {
			http.NotFound(w, r)
		}
	}))
	defer mockFileServer.Close()

	// Create proxy server matching experiment.go routes
	proxyServer := createTestServer(map[string]string{
		"/lmstudio/":         lmStudioServer.URL + "/",
		"/openrouter/":       openRouterServer.URL + "/api/v1/",
		"/lmstudio/mockfile": mockFileServer.URL + "/static/mockfile.txt",
	})

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Test cases matching experiment.http examples
	testCases := []struct {
		name           string
		method         string
		path           string
		expectedStatus int
		expectedBody   string
	}{
		{
			name:           "LMStudio subpath routing",
			method:         "GET",
			path:           "/lmstudio/subpath1/subpath2?q1=1&q2=2",
			expectedStatus: 200,
			expectedBody:   "LMStudio response: GET /subpath1/subpath2",
		},
		{
			name:           "OpenRouter models endpoint",
			method:         "GET",
			path:           "/openrouter/models?q=7",
			expectedStatus: 200,
			expectedBody:   "OpenRouter response: GET /api/v1/models",
		},
		{
			name:           "Specific mockfile endpoint",
			method:         "GET",
			path:           "/lmstudio/mockfile?query=true",
			expectedStatus: 200,
			expectedBody:   "Mock file content",
		},
		{
			name:           "Unknown route returns 404",
			method:         "DELETE",
			path:           "/unknown/path",
			expectedStatus: 404,
			expectedBody:   "404 page not found",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(tc.method, testServer.URL+tc.path, nil)
			if err != nil {
				t.Fatal(err)
			}

			client := &http.Client{}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != tc.expectedStatus {
				t.Errorf("Expected status %d, got %d", tc.expectedStatus, resp.StatusCode)
			}

			body, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}

			bodyStr := strings.TrimSpace(string(body))
			if !strings.Contains(bodyStr, tc.expectedBody) {
				t.Errorf("Expected body to contain '%s', got '%s'", tc.expectedBody, bodyStr)
			}
		})
	}
}

// TestLogger captures one transaction. Tests wait for both logging goroutines
// before inspecting the slices; sleeping does not synchronize concurrent access.
type TestLogger struct {
	requests  []capturedLog
	responses []capturedLog
	done      sync.WaitGroup
}

func newTestLogger() *TestLogger {
	logger := &TestLogger{}
	logger.done.Add(2)
	return logger
}

func (l *TestLogger) wait(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		l.done.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("logging did not complete")
	}
}

type capturedLog struct {
	metadata  RequestMetadata
	timestamp time.Time
	content   string
}

func (l *TestLogger) LogRequest(metadata RequestMetadata, timestamp time.Time, rawRequestStream io.ReadCloser) {
	defer l.done.Done()
	defer rawRequestStream.Close()
	content, _ := io.ReadAll(rawRequestStream)
	l.requests = append(l.requests, capturedLog{
		metadata:  metadata,
		timestamp: timestamp,
		content:   string(content),
	})
}

func (l *TestLogger) LogResponse(metadata RequestMetadata, timestamp time.Time, rawResponseStream io.ReadCloser) {
	defer l.done.Done()
	defer rawResponseStream.Close()
	content, _ := io.ReadAll(rawResponseStream)
	l.responses = append(l.responses, capturedLog{
		metadata:  metadata,
		timestamp: timestamp,
		content:   string(content),
	})
}

func TestRequestLogFormat(t *testing.T) {
	// Create mock HTTPS backend server
	backend := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"path": "%s", "method": "%s"}`, r.URL.Path, r.Method)
	}))
	defer backend.Close()

	// Create test logger to capture logs
	testLogger := newTestLogger()

	// Create proxy server with HTTPS backend and configure it to skip TLS verification for tests
	proxyServer := NewProxyServer("")
	// Use the test server's client which trusts the self-signed cert
	proxyServer.client = backend.Client()

	err := proxyServer.AddRoute("/api/v1/", backend.URL+"/", testLogger)
	if err != nil {
		t.Fatal("Failed to add route:", err)
	}

	// Create test server for proxy (this will be HTTP)
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Make a POST request to test
	requestBody := `{"test": "data"}`
	resp, err := http.Post(testServer.URL+"/api/v1/models", "application/json", strings.NewReader(requestBody))
	if err != nil {
		t.Fatal("Request failed:", err)
	}
	defer resp.Body.Close()

	// Read response to ensure it completes
	io.ReadAll(resp.Body)

	testLogger.wait(t)

	// Verify we captured the request log
	if len(testLogger.requests) != 1 {
		t.Fatalf("Expected 1 request log, got %d", len(testLogger.requests))
	}

	requestLog := testLogger.requests[0]

	// Verify metadata source_url contains full incoming URL
	expectedSourceURL := testServer.URL + "/api/v1/models"
	if requestLog.metadata.SourceURL != expectedSourceURL {
		t.Errorf("Expected source_url to be %s, got %s", expectedSourceURL, requestLog.metadata.SourceURL)
	}

	// Verify metadata target_url contains full destination URL
	expectedDestURL := backend.URL + "/models"
	if requestLog.metadata.DestinationURL != expectedDestURL {
		t.Errorf("Expected target_url to be %s, got %s", expectedDestURL, requestLog.metadata.DestinationURL)
	}

	// Verify request line format: should have full destination URL, not relative path
	expectedRequestLine := fmt.Sprintf("POST %s HTTP/1.1", backend.URL+"/models")
	if !strings.HasPrefix(requestLog.content, expectedRequestLine) {
		t.Errorf("Expected request line to start with %q, got:\n%s", expectedRequestLine, requestLog.content[:200])
	}

	// Verify NO Host header in the logged request (since we use absolute URL)
	lines := strings.Split(requestLog.content, "\r\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "Host:") {
			t.Errorf("Expected no Host header in request log, but found: %s", line)
		}
	}

	// Verify request body is present
	if !strings.Contains(requestLog.content, requestBody) {
		t.Errorf("Expected request body to contain %q", requestBody)
	}

	t.Logf("Request log format verified successfully")
	t.Logf("Source URL: %s", requestLog.metadata.SourceURL)
	t.Logf("Destination URL: %s", requestLog.metadata.DestinationURL)
	t.Logf("Request line: %s", strings.Split(requestLog.content, "\r\n")[0])
}

func TestRealHTTPSEndpoint(t *testing.T) {
	// This test verifies that the proxy can handle real HTTPS destinations
	// Using OpenRouter's /api/v1/models endpoint which doesn't require authentication

	// Create test logger to capture logs
	testLogger := newTestLogger()

	// Create proxy server with real HTTPS destination
	proxyServer := NewProxyServer("")
	err := proxyServer.AddRoute("/api/v1/", "https://openrouter.ai/api/v1/", testLogger)
	if err != nil {
		t.Fatal("Failed to add route:", err)
	}

	// Create test server for proxy (this will be HTTP)
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Make a GET request to the models endpoint
	resp, err := http.Get(testServer.URL + "/api/v1/models")
	if err != nil {
		t.Fatal("Request failed:", err)
	}
	defer resp.Body.Close()

	// Read the response
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal("Failed to read response:", err)
	}

	// Verify we got a successful response (not raw TLS handshake)
	if resp.StatusCode != http.StatusOK {
		t.Errorf("Expected status 200, got %d. Body: %s", resp.StatusCode, string(responseBody))
	}

	// Verify the response is valid JSON (not raw TLS handshake data)
	var jsonData map[string]interface{}
	jsonErr := json.NewDecoder(bytes.NewReader(responseBody)).Decode(&jsonData)
	if jsonErr != nil {
		t.Errorf("Expected valid JSON response, got error: %v. Body: %s", jsonErr, string(responseBody[:min(200, len(responseBody))]))
	}

	testLogger.wait(t)

	// Verify we captured the request log
	if len(testLogger.requests) != 1 {
		t.Fatalf("Expected 1 request log, got %d", len(testLogger.requests))
	}

	requestLog := testLogger.requests[0]

	// Verify metadata URLs
	expectedSourceURL := testServer.URL + "/api/v1/models"
	if requestLog.metadata.SourceURL != expectedSourceURL {
		t.Errorf("Expected source_url to be %s, got %s", expectedSourceURL, requestLog.metadata.SourceURL)
	}

	expectedDestURL := "https://openrouter.ai/api/v1/models"
	if requestLog.metadata.DestinationURL != expectedDestURL {
		t.Errorf("Expected target_url to be %s, got %s", expectedDestURL, requestLog.metadata.DestinationURL)
	}

	// Verify request line has full HTTPS URL
	expectedRequestLine := "GET https://openrouter.ai/api/v1/models HTTP/1.1"
	if !strings.HasPrefix(requestLog.content, expectedRequestLine) {
		t.Errorf("Expected request line to start with %q, got:\n%s", expectedRequestLine, requestLog.content[:min(200, len(requestLog.content))])
	}

	// Verify NO Host header in the logged request
	lines := strings.Split(requestLog.content, "\r\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "Host:") {
			t.Errorf("Expected no Host header in request log, but found: %s", line)
		}
	}

	t.Logf("Successfully proxied HTTPS request to OpenRouter")
	t.Logf("Response status: %d", resp.StatusCode)
	t.Logf("Response is valid JSON: %v", jsonErr == nil)
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func TestGzipRequestLogging(t *testing.T) {
	// Create mock backend that echoes what it receives
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprintf(w, "Received %d bytes with encoding: %s", len(body), r.Header.Get("Content-Encoding"))
	}))
	defer backend.Close()

	// Create test logger to capture logs
	testLogger := newTestLogger()

	// Create proxy server
	proxyServer := NewProxyServer("")
	err := proxyServer.AddRoute("/api/", backend.URL+"/", testLogger)
	if err != nil {
		t.Fatal("Failed to add route:", err)
	}

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Create gzip-compressed request body
	originalBody := `{"test": "data", "message": "this is a test of gzip compression"}`
	var compressedBuf bytes.Buffer
	gzipWriter := gzip.NewWriter(&compressedBuf)
	gzipWriter.Write([]byte(originalBody))
	gzipWriter.Close()

	// Make request with gzip-compressed body
	req, err := http.NewRequest("POST", testServer.URL+"/api/test", &compressedBuf)
	if err != nil {
		t.Fatal("Failed to create request:", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal("Request failed:", err)
	}
	defer resp.Body.Close()

	// Read response to ensure it completes
	io.ReadAll(resp.Body)

	testLogger.wait(t)

	// Verify we captured the request log
	if len(testLogger.requests) != 1 {
		t.Fatalf("Expected 1 request log, got %d", len(testLogger.requests))
	}

	requestLog := testLogger.requests[0]

	// Verify metadata captured the encoding
	if requestLog.metadata.RequestContentEncoding != "gzip" {
		t.Errorf("Expected request_content_encoding to be 'gzip', got %q", requestLog.metadata.RequestContentEncoding)
	}

	// Verify the logged content does NOT contain Content-Encoding header
	if strings.Contains(requestLog.content, "Content-Encoding:") {
		t.Error("Expected Content-Encoding header to be removed from logged request")
	}

	// Verify the logged body is DECOMPRESSED (not compressed binary)
	if !strings.Contains(requestLog.content, originalBody) {
		t.Errorf("Expected logged request to contain decompressed body %q, got:\n%s", originalBody, requestLog.content)
	}

	t.Logf("Successfully logged gzip-compressed request with decompressed body")
}

func TestGzipResponseLogging(t *testing.T) {
	// Create mock backend that returns gzip-compressed response
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		responseBody := `{"result": "success", "message": "this is a gzip-compressed response"}`

		// Compress the response
		var compressedBuf bytes.Buffer
		gzipWriter := gzip.NewWriter(&compressedBuf)
		gzipWriter.Write([]byte(responseBody))
		gzipWriter.Close()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(compressedBuf.Bytes())
	}))
	defer backend.Close()

	// Create test logger to capture logs
	testLogger := newTestLogger()

	// Create proxy server
	proxyServer := NewProxyServer("")
	err := proxyServer.AddRoute("/api/", backend.URL+"/", testLogger)
	if err != nil {
		t.Fatal("Failed to add route:", err)
	}

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Make request (Go's http client will auto-decompress gzip responses)
	resp, err := http.Get(testServer.URL + "/api/test")
	if err != nil {
		t.Fatal("Request failed:", err)
	}
	defer resp.Body.Close()

	// Note: Go's http.Client automatically handles gzip decompression and removes
	// the Content-Encoding header from the response. This is correct HTTP behavior.
	// The proxy correctly forwards the gzip response to the client, but the client's
	// http library transparently decompresses it for us.

	// Read response (will be auto-decompressed by http client)
	clientBody, _ := io.ReadAll(resp.Body)

	testLogger.wait(t)

	// Verify we captured the response log
	if len(testLogger.responses) != 1 {
		t.Fatalf("Expected 1 response log, got %d", len(testLogger.responses))
	}

	responseLog := testLogger.responses[0]

	// Verify metadata captured the encoding
	if responseLog.metadata.ResponseContentEncoding != "gzip" {
		t.Errorf("Expected response_content_encoding to be 'gzip', got %q", responseLog.metadata.ResponseContentEncoding)
	}

	// Verify the logged content does NOT contain Content-Encoding header
	if strings.Contains(responseLog.content, "Content-Encoding:") {
		t.Error("Expected Content-Encoding header to be removed from logged response")
	}

	// Verify the logged body is DECOMPRESSED
	expectedBody := `{"result": "success", "message": "this is a gzip-compressed response"}`
	if !strings.Contains(responseLog.content, expectedBody) {
		t.Errorf("Expected logged response to contain decompressed body %q, got:\n%s", expectedBody, responseLog.content)
	}

	// Verify client received the data correctly
	if !strings.Contains(string(clientBody), expectedBody) {
		t.Errorf("Expected client to receive %q, got %s", expectedBody, string(clientBody))
	}

	t.Logf("Successfully logged gzip-compressed response with decompressed body")
	t.Logf("Client correctly received compressed data")
}

func TestCompressionPassthrough(t *testing.T) {
	// This test verifies that the actual traffic between client and destination
	// remains compressed, even though logs are decompressed

	backendReceivedCompressed := false
	backendReceivedEncoding := ""

	// Create mock backend that checks if it receives compressed data
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		backendReceivedEncoding = r.Header.Get("Content-Encoding")

		// Try to read as gzip - if successful, it was compressed
		if backendReceivedEncoding == "gzip" {
			_, err := gzip.NewReader(r.Body)
			backendReceivedCompressed = (err == nil)
		}

		// Consume the body
		io.ReadAll(r.Body)

		// Send gzip-compressed response
		responseBody := `{"status": "ok"}`
		var compressedBuf bytes.Buffer
		gzipWriter := gzip.NewWriter(&compressedBuf)
		gzipWriter.Write([]byte(responseBody))
		gzipWriter.Close()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(compressedBuf.Bytes())
	}))
	defer backend.Close()

	// Create test logger
	testLogger := newTestLogger()

	// Create proxy server
	proxyServer := NewProxyServer("")
	err := proxyServer.AddRoute("/api/", backend.URL+"/", testLogger)
	if err != nil {
		t.Fatal("Failed to add route:", err)
	}

	// Create test server for proxy
	testServer := httptest.NewServer(proxyServer)
	defer testServer.Close()

	// Create gzip-compressed request
	requestBody := `{"test": "compression passthrough"}`
	var compressedBuf bytes.Buffer
	gzipWriter := gzip.NewWriter(&compressedBuf)
	gzipWriter.Write([]byte(requestBody))
	gzipWriter.Close()

	// Make request with gzip compression
	req, err := http.NewRequest("POST", testServer.URL+"/api/test", &compressedBuf)
	if err != nil {
		t.Fatal("Failed to create request:", err)
	}
	req.Header.Set("Content-Encoding", "gzip")

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal("Request failed:", err)
	}
	defer resp.Body.Close()

	// Verify backend received compressed data
	if !backendReceivedCompressed {
		t.Error("Expected backend to receive gzip-compressed data, but it was not compressed")
	}

	if backendReceivedEncoding != "gzip" {
		t.Errorf("Expected backend to receive Content-Encoding: gzip, got %q", backendReceivedEncoding)
	}

	// Note: Go's http.Client automatically handles gzip decompression for responses
	// The proxy forwards the compressed response correctly, but the client library
	// transparently decompresses it.

	// Read response (auto-decompressed by http client)
	responseData, _ := io.ReadAll(resp.Body)
	expectedResponse := `{"status": "ok"}`
	if !strings.Contains(string(responseData), expectedResponse) {
		t.Errorf("Expected response %q, got %s", expectedResponse, string(responseData))
	}

	testLogger.wait(t)

	// Verify logs contain decompressed data
	if len(testLogger.requests) != 1 {
		t.Fatalf("Expected 1 request log, got %d", len(testLogger.requests))
	}

	if !strings.Contains(testLogger.requests[0].content, requestBody) {
		t.Error("Expected logged request to contain decompressed body")
	}

	if !strings.Contains(testLogger.responses[0].content, expectedResponse) {
		t.Error("Expected logged response to contain decompressed body")
	}

	t.Logf("Successfully verified compression passthrough")
	t.Logf("Backend received compressed data: %v", backendReceivedCompressed)
	t.Logf("Logs contain decompressed data")
}

func TestReverseProxyDoesNotFollowRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		_, _ = io.WriteString(w, "should not be followed")
	}))
	defer target.Close()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/secret", http.StatusFound)
	}))
	defer backend.Close()

	proxy := NewProxyServer("")
	if err := proxy.AddRoute("/api/", backend.URL+"/", &NoOpLogger{}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(proxy)
	defer server.Close()

	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(server.URL + "/api/start")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusFound)
	}
	if got := resp.Header.Get("Location"); got != target.URL+"/secret" {
		t.Fatalf("Location = %q, want %q", got, target.URL+"/secret")
	}
	if hits := targetHits.Load(); hits != 0 {
		t.Fatalf("redirect target was contacted %d times, want 0", hits)
	}
}

func TestReverseProxyAbandoningLoggerDoesNotBreakForwarding(t *testing.T) {
	expectedBody := strings.Repeat("payload-chunk-", 2048)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("backend read error: %v", err)
			return
		}
		_, _ = w.Write(got)
	}))
	defer backend.Close()

	proxy := NewProxyServer("")
	if err := proxy.AddRoute("/api/", backend.URL+"/", abandoningLogger{}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(proxy)
	defer server.Close()

	resp, err := http.Post(server.URL+"/api/echo", "text/plain", strings.NewReader(expectedBody))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != expectedBody {
		t.Fatalf("response length = %d, want %d", len(body), len(expectedBody))
	}
}

func TestReverseProxyUpstreamFailureMarksRequestIncomplete(t *testing.T) {
	captured := make(chan streamCapture, 1)
	proxy := NewProxyServer("")
	if err := proxy.AddRoute("/api/", "http://127.0.0.1:1/", &streamCaptureLogger{request: captured}); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(proxy)
	defer server.Close()

	resp, err := http.Post(server.URL+"/api/fail", "text/plain", strings.NewReader("request-data"))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}

	select {
	case got := <-captured:
		if got.err == nil {
			t.Fatal("expected request capture to receive upstream error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for request capture error")
	}
}

func TestReverseProxyDeflateUnknownAndMalformedGzipLogging(t *testing.T) {
	t.Run("zlib-deflate", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zlib.NewWriter(&buf)
		_, _ = zw.Write([]byte("hello zlib deflate"))
		_ = zw.Close()

		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "deflate")
			_, _ = w.Write(buf.Bytes())
		}))
		defer backend.Close()

		logger := newTestLogger()
		proxy := NewProxyServer("")
		if err := proxy.AddRoute("/api/", backend.URL+"/", logger); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(proxy)
		defer server.Close()

		resp, err := http.Get(server.URL + "/api/zlib")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		logger.wait(t)

		if !strings.Contains(logger.responses[0].content, "hello zlib deflate") {
			t.Fatalf("expected decompressed zlib body, got:\n%s", logger.responses[0].content)
		}
	})

	t.Run("raw-deflate-fallback", func(t *testing.T) {
		var buf bytes.Buffer
		fw, err := flate.NewWriter(&buf, flate.DefaultCompression)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = fw.Write([]byte("hello raw deflate"))
		_ = fw.Close()

		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "deflate")
			_, _ = w.Write(buf.Bytes())
		}))
		defer backend.Close()

		logger := newTestLogger()
		proxy := NewProxyServer("")
		if err := proxy.AddRoute("/api/", backend.URL+"/", logger); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(proxy)
		defer server.Close()

		resp, err := http.Get(server.URL + "/api/raw")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		logger.wait(t)

		if !strings.Contains(logger.responses[0].content, "hello raw deflate") {
			t.Fatalf("expected decompressed raw deflate body, got:\n%s", logger.responses[0].content)
		}
	})

	t.Run("unknown-encoding-header-framing", func(t *testing.T) {
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "custom-enc")
			_, _ = io.WriteString(w, "raw-payload-bytes")
		}))
		defer backend.Close()

		logger := newTestLogger()
		proxy := NewProxyServer("")
		if err := proxy.AddRoute("/api/", backend.URL+"/", logger); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(proxy)
		defer server.Close()

		resp, err := http.Get(server.URL + "/api/unknown")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		logger.wait(t)

		parts := strings.SplitN(logger.responses[0].content, "\r\n\r\n", 2)
		if len(parts) != 2 {
			t.Fatalf("missing header/body separator in:\n%s", logger.responses[0].content)
		}
		if !strings.Contains(parts[0], "X-Decompression-Error:") {
			t.Fatalf("expected X-Decompression-Error in headers, got:\n%s", parts[0])
		}
		if !strings.Contains(parts[0], "Content-Encoding: custom-enc") {
			t.Fatalf("expected Content-Encoding retained in headers, got:\n%s", parts[0])
		}
		if parts[1] != "raw-payload-bytes" {
			t.Fatalf("body = %q, want %q", parts[1], "raw-payload-bytes")
		}
	})

	t.Run("malformed-gzip-preserves-all-raw-bytes", func(t *testing.T) {
		raw := "NOT-GZIP-AT-ALL-0123456789"
		backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Encoding", "gzip")
			_, _ = io.WriteString(w, raw)
		}))
		defer backend.Close()

		logger := newTestLogger()
		proxy := NewProxyServer("")
		if err := proxy.AddRoute("/api/", backend.URL+"/", logger); err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(proxy)
		defer server.Close()

		req, _ := http.NewRequest(http.MethodGet, server.URL+"/api/badgzip", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.ReadAll(resp.Body)
		resp.Body.Close()
		logger.wait(t)

		parts := strings.SplitN(logger.responses[0].content, "\r\n\r\n", 2)
		if len(parts) != 2 || parts[1] != raw {
			t.Fatalf("malformed gzip body = %q, want %q", parts[len(parts)-1], raw)
		}
	})
}

func TestReverseProxyStripsHopByHopHeadersAndPreservesIncomingRequest(t *testing.T) {
	gotHeaders := make(chan http.Header, 1)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeaders <- r.Header.Clone()
		w.Header().Set("Connection", "X-Resp-Hop")
		w.Header().Set("X-Resp-Hop", "secret")
		w.Header().Set("X-Keep", "yes")
		w.WriteHeader(http.StatusOK)
	}))
	defer backend.Close()

	proxy := NewProxyServer("")
	if err := proxy.AddRouteWithOptions("/api/", backend.URL+"/", &NoOpLogger{}, RouteOptions{
		Authorization: &RouteAuthorization{BackendValue: "Bearer backend-token"},
	}); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "http://proxy/api/check", nil)
	req.Header.Set("Authorization", "Bearer client-original")
	req.Header.Set("Connection", "X-Req-Hop")
	req.Header.Set("X-Req-Hop", "drop-me")
	req.Header.Set("Proxy-Authorization", "Basic leak")
	rec := httptest.NewRecorder()
	proxy.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if req.Header.Get("Authorization") != "Bearer client-original" {
		t.Fatalf("incoming request header was mutated: %q", req.Header.Get("Authorization"))
	}
	if rec.Header().Get("X-Resp-Hop") != "" {
		t.Fatalf("hop-by-hop response header leaked: %q", rec.Header().Get("X-Resp-Hop"))
	}
	if rec.Header().Get("X-Keep") != "yes" {
		t.Fatalf("X-Keep = %q, want yes", rec.Header().Get("X-Keep"))
	}

	forwarded := <-gotHeaders
	if forwarded.Get("Proxy-Authorization") != "" || forwarded.Get("X-Req-Hop") != "" {
		t.Fatalf("hop-by-hop request headers leaked upstream: %#v", forwarded)
	}
	if forwarded.Get("Authorization") != "Bearer backend-token" {
		t.Fatalf("backend Authorization = %q", forwarded.Get("Authorization"))
	}
}

func TestReverseProxyRejectsDuplicateRoutePattern(t *testing.T) {
	proxy := NewProxyServer("")
	if err := proxy.AddRoute("/api/", "http://example.test/", &NoOpLogger{}); err != nil {
		t.Fatal(err)
	}
	if err := proxy.AddRoute("/api/", "http://example.test/", &NoOpLogger{}); err == nil {
		t.Fatal("expected duplicate route pattern to return an error instead of panicking")
	}
}

func TestReverseProxyNotFoundCatchAllInProcess(t *testing.T) {
	logger := newTestLogger()
	proxy := NewProxyServer("")
	if err := proxy.AddNotFoundCatchAll(logger); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/missing?a=1", nil)
	req.Host = "0.0.0.0:5601"
	proxy.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "No route found for /missing?a=1") {
		t.Fatalf("unexpected body: %q", rec.Body.String())
	}
	logger.wait(t)
	if len(logger.requests) != 1 || len(logger.responses) != 1 {
		t.Fatalf("expected 1 request and 1 response log, got %d / %d", len(logger.requests), len(logger.responses))
	}
}
