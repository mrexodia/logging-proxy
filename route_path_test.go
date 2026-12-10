package loggingproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// countingLogger counts the streams it is given and drains them.
type countingLogger struct {
	streams atomic.Int32
	done    sync.WaitGroup
}

func (l *countingLogger) LogRequest(_ RequestMetadata, _ time.Time, stream io.ReadCloser) {
	l.streams.Add(1)
	defer stream.Close()
	_, _ = io.Copy(io.Discard, stream)
}

func (l *countingLogger) LogResponse(_ RequestMetadata, _ time.Time, stream io.ReadCloser) {
	l.streams.Add(1)
	defer stream.Close()
	_, _ = io.Copy(io.Discard, stream)
}

// rawGet sends a request line exactly as given: no client-side path cleaning.
func rawGet(t *testing.T, server *httptest.Server, path string) int {
	t.Helper()
	req, err := http.NewRequest("GET", server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.URL.Opaque = path
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	_, _ = io.ReadAll(resp.Body)
	return resp.StatusCode
}

func TestRoutePathCannotEscapeDestination(t *testing.T) {
	for _, destinationPath := range []string{"/v1/", "/v1"} {
		t.Run("destination "+destinationPath, func(t *testing.T) {
			var mu sync.Mutex
			var reached []string
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				reached = append(reached, r.URL.Path)
				mu.Unlock()
				w.WriteHeader(http.StatusOK)
			}))
			defer backend.Close()

			logger := &countingLogger{}
			proxy := NewProxyServer("")
			if err := proxy.AddRoute("/api/", backend.URL+destinationPath, logger); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(proxy)
			defer server.Close()

			for _, path := range []string{
				"/api/%2e%2e/admin",
				"/api/%2E%2E/admin",
				"/api/..%2fadmin",
				"/api/%2e%2e%2fadmin",
				"/api/%2e%2e/%2e%2e/etc/passwd",
				"/api/models/%2e%2e/%2e%2e/admin",
				"/api/%2e%2e",
				"/api/%2e%2e/",
			} {
				if code := rawGet(t, server, path); code != http.StatusBadRequest {
					t.Errorf("GET %s: status %d, want 400", path, code)
				}
			}
			mu.Lock()
			if len(reached) != 0 {
				t.Errorf("escaping requests reached the backend at %v", reached)
			}
			mu.Unlock()
			if n := logger.streams.Load(); n != 0 {
				t.Errorf("escaping requests were logged: %d streams", n)
			}

			// Paths that stay inside the destination still work, ".." included.
			base := strings.TrimSuffix(destinationPath, "/")
			for path, want := range map[string]string{
				"/api/models":                    base + "/models",
				"/api/a/b":                       base + "/a/b",
				"/api/a/%2e%2e/models":           base + "/models",
				"/api/a%2fb":                     base + "/a/b",
				"/api/chat/completions?x=%2e%2e": base + "/chat/completions",
			} {
				mu.Lock()
				reached = nil
				mu.Unlock()
				if code := rawGet(t, server, path); code != http.StatusOK {
					t.Errorf("GET %s: status %d, want 200", path, code)
					continue
				}
				mu.Lock()
				if len(reached) != 1 || reached[0] != want {
					t.Errorf("GET %s reached %v, want [%s]", path, reached, want)
				}
				mu.Unlock()
			}
		})
	}
}

func TestPathWithin(t *testing.T) {
	cases := []struct {
		path, base string
		want       bool
	}{
		{"/v1/models", "/v1/", true},
		{"/v1/models", "/v1", true},
		{"/v1", "/v1/", true},
		{"/v1/", "/v1", true},
		{"/v1x/models", "/v1", false}, // a sibling sharing the prefix is outside
		{"/admin", "/v1/", false},
		{"/", "/v1/", false},
		{"/anything", "/", true},
		{"/anything", "", true},
	}
	for _, c := range cases {
		if got := pathWithin(c.path, c.base); got != c.want {
			t.Errorf("pathWithin(%q, %q) = %v, want %v", c.path, c.base, got, c.want)
		}
	}
}
