package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	loggingproxy "github.com/mrexodia/logging-proxy"
)

func writeTestConfig(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write config: %v", err)
	}
	return path
}

func TestWebUIConfiguration(t *testing.T) {
	for _, host := range []string{"127.0.0.1", "localhost", "::1", "0.0.0.0", "external.test"} {
		t.Run(host, func(t *testing.T) {
			filename := writeTestConfig(t, "server:\n  port: 5601\nwebui:\n  host: '"+host+"'\n  port: 5602\n")
			config, err := loadConfig(filename)
			if host == "0.0.0.0" || host == "external.test" {
				if err == nil {
					t.Fatal("nonloopback web UI accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if config.WebUI == nil || config.WebUI.Port != 5602 {
				t.Fatal("web UI config missing")
			}
		})
	}
}

func TestCRLHostnameUsesConfiguredMITMHostname(t *testing.T) {
	got, err := crlHostname("litellm.ogilvie.lan", "0.0.0.0", 8841)
	if err != nil {
		t.Fatalf("crlHostname failed: %v", err)
	}
	want := "litellm.ogilvie.lan:8841"
	if got != want {
		t.Fatalf("crlHostname() = %q, want %q", got, want)
	}
}

func TestCRLHostnameFallsBackToConcreteListenHost(t *testing.T) {
	got, err := crlHostname("", "proxy.example", 8841)
	if err != nil {
		t.Fatalf("crlHostname failed: %v", err)
	}
	want := "proxy.example:8841"
	if got != want {
		t.Fatalf("crlHostname() = %q, want %q", got, want)
	}
}

func TestCRLHostnameRejectsWildcardListenHostWithoutMITMHostname(t *testing.T) {
	for _, host := range []string{"0.0.0.0", "::", ""} {
		_, err := crlHostname("", host, 8841)
		if err == nil {
			t.Fatalf("expected crlHostname to reject wildcard host %q", host)
		}
		if !strings.Contains(err.Error(), "proxy.mitm.hostname is required") {
			t.Fatalf("unexpected error for host %q: %v", host, err)
		}
	}
}

func TestCRLHostnameRejectsWildcardMITMHostnameWithPort(t *testing.T) {
	for _, host := range []string{"0.0.0.0:8841", "[::]:8841"} {
		_, err := crlHostname(host, "127.0.0.1", 8841)
		if err == nil {
			t.Fatalf("expected crlHostname to reject wildcard MITM hostname %q", host)
		}
		if !strings.Contains(err.Error(), "invalid proxy.mitm.hostname") {
			t.Fatalf("unexpected error for host %q: %v", host, err)
		}
	}
}

func TestDescribeHTTPClientProxyConfigExplicitProxy(t *testing.T) {
	endpoints, message, err := describeHTTPClientProxyConfig(loggingproxy.HTTPClientProxyConfig{
		ProxyURL: "http://user:pass@proxy.example:3128",
	})
	if err != nil {
		t.Fatalf("describeHTTPClientProxyConfig failed: %v", err)
	}
	if len(endpoints) != 1 {
		t.Fatalf("expected one proxy endpoint, got %d", len(endpoints))
	}
	if endpoints[0].label != "http_client.proxy_url" {
		t.Fatalf("unexpected endpoint label %q", endpoints[0].label)
	}
	if endpoints[0].url.Host != "proxy.example:3128" {
		t.Fatalf("unexpected endpoint URL %q", endpoints[0].url.String())
	}
	if !strings.Contains(message, "http_client.proxy_url") || !strings.Contains(message, "proxy.example:3128") {
		t.Fatalf("unexpected proxy log message %q", message)
	}
	if strings.Contains(message, "pass") {
		t.Fatalf("proxy log message leaked password: %q", message)
	}
}

func TestValidateHTTPClientProxyRejectsSelfProxyOnWildcardListener(t *testing.T) {
	proxyURL, err := loggingproxy.ParseHTTPClientProxyURL("http://127.0.0.1:8080")
	if err != nil {
		t.Fatalf("failed to parse proxy URL: %v", err)
	}

	err = validateHTTPClientProxyEndpoints(
		[]httpClientProxyEndpoint{{label: "HTTP_PROXY", url: proxyURL}},
		[]listenerAddress{{name: "forward", host: "0.0.0.0", port: 8080}},
	)
	if err == nil {
		t.Fatal("expected self proxy to fail")
	}
	if !strings.Contains(err.Error(), "points to this process") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateHTTPClientProxyRejectsSelfProxyOnResolvedListener(t *testing.T) {
	proxyURL, err := loggingproxy.ParseHTTPClientProxyURL("http://127.0.0.1:5601")
	if err != nil {
		t.Fatalf("failed to parse proxy URL: %v", err)
	}

	err = validateHTTPClientProxyEndpoints(
		[]httpClientProxyEndpoint{{label: "HTTP_PROXY", url: proxyURL}},
		[]listenerAddress{{name: "reverse", host: "localhost", port: 5601}},
	)
	if err == nil {
		t.Fatal("expected self proxy to fail")
	}
	if !strings.Contains(err.Error(), "points to this process") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestValidateHTTPClientProxyAllowsDifferentPort(t *testing.T) {
	proxyURL, err := loggingproxy.ParseHTTPClientProxyURL("http://127.0.0.1:3128")
	if err != nil {
		t.Fatalf("failed to parse proxy URL: %v", err)
	}

	err = validateHTTPClientProxyEndpoints(
		[]httpClientProxyEndpoint{{label: "HTTP_PROXY", url: proxyURL}},
		[]listenerAddress{{name: "forward", host: "127.0.0.1", port: 8080}},
	)
	if err != nil {
		t.Fatalf("expected different port to pass, got %v", err)
	}
}

func TestLoadConfigAllowsProxyOnlyConfig(t *testing.T) {
	config, err := loadConfig(writeTestConfig(t, `
logging:
  enabled: false
proxy:
  host: "127.0.0.1"
  port: 8888
`))
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if config.Server != nil {
		t.Fatalf("expected omitted server to remain nil, got %#v", config.Server)
	}
	if config.Proxy == nil {
		t.Fatal("expected proxy config")
	}
	if config.Proxy.Host != "127.0.0.1" || config.Proxy.Port != 8888 {
		t.Fatalf("unexpected proxy address %s:%d", config.Proxy.Host, config.Proxy.Port)
	}
}

func TestLoadConfigResolvesProxyAuthFromEnvironmentAndDotEnv(t *testing.T) {
	const usernameVariable = "LOGGING_PROXY_TEST_PROXY_AUTH_USERNAME"
	const passwordVariable = "LOGGING_PROXY_TEST_PROXY_AUTH_PASSWORD"

	oldPassword, hadPassword := os.LookupEnv(passwordVariable)
	if err := os.Unsetenv(passwordVariable); err != nil {
		t.Fatalf("failed to unset test environment variable: %v", err)
	}
	t.Cleanup(func() {
		if hadPassword {
			os.Setenv(passwordVariable, oldPassword)
		} else {
			os.Unsetenv(passwordVariable)
		}
	})
	t.Setenv(usernameVariable, "username-from-process")

	path := writeTestConfig(t, `
proxy:
  auth:
    username: "${LOGGING_PROXY_TEST_PROXY_AUTH_USERNAME}"
    password: "${LOGGING_PROXY_TEST_PROXY_AUTH_PASSWORD}"
`)
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), ".env"), []byte(
		usernameVariable+"=username-from-dotenv\n"+
			passwordVariable+"=password-from-dotenv\n"), 0600); err != nil {
		t.Fatalf("failed to write .env: %v", err)
	}

	config, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if config.Proxy == nil || config.Proxy.Auth == nil {
		t.Fatal("expected proxy authentication config")
	}
	if config.Proxy.Auth.Username != "username-from-process" {
		t.Fatal("process environment did not override .env for proxy username")
	}
	if config.Proxy.Auth.Password != "password-from-dotenv" {
		t.Fatal("proxy password was not resolved from .env")
	}
}

func TestLoadConfigRejectsMissingProxyAuthEnvironmentVariable(t *testing.T) {
	const variable = "LOGGING_PROXY_TEST_MISSING_PROXY_AUTH_PASSWORD"
	old, hadValue := os.LookupEnv(variable)
	if err := os.Unsetenv(variable); err != nil {
		t.Fatalf("failed to unset test environment variable: %v", err)
	}
	t.Cleanup(func() {
		if hadValue {
			os.Setenv(variable, old)
		} else {
			os.Unsetenv(variable)
		}
	})

	_, err := loadConfig(writeTestConfig(t, `
proxy:
  auth:
    username: "proxy-user"
    password: "${LOGGING_PROXY_TEST_MISSING_PROXY_AUTH_PASSWORD}"
`))
	if err == nil {
		t.Fatal("expected missing proxy auth environment variable to fail")
	}
	if !strings.Contains(err.Error(), "proxy.auth.password") || !strings.Contains(err.Error(), variable) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadConfigAppliesServerDefaultsWhenServerPresent(t *testing.T) {
	config, err := loadConfig(writeTestConfig(t, `
server: {}
logging:
  enabled: false
`))
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if config.Server == nil {
		t.Fatal("expected server config")
	}
	if config.Server.Host != "localhost" || config.Server.Port != 5601 {
		t.Fatalf("unexpected default server address %s:%d", config.Server.Host, config.Server.Port)
	}
}

func TestLoadConfigResolvesRouteDestinationsFromEnvironmentAndDotEnv(t *testing.T) {
	const processVariable = "LOGGING_PROXY_TEST_PROCESS_DESTINATION"
	const dotEnvVariable = "LOGGING_PROXY_TEST_DOTENV_DESTINATION"

	oldDotEnv, hadDotEnv := os.LookupEnv(dotEnvVariable)
	if err := os.Unsetenv(dotEnvVariable); err != nil {
		t.Fatalf("failed to unset test environment variable: %v", err)
	}
	t.Cleanup(func() {
		if hadDotEnv {
			os.Setenv(dotEnvVariable, oldDotEnv)
		} else {
			os.Unsetenv(dotEnvVariable)
		}
	})
	t.Setenv(processVariable, "https://process.example")

	path := writeTestConfig(t, `
server: {}
routes:
  process:
    pattern: "/process/"
    destination: "${LOGGING_PROXY_TEST_PROCESS_DESTINATION}/v1/"
  dotenv:
    pattern: "/dotenv/"
    destination: "${LOGGING_PROXY_TEST_DOTENV_DESTINATION}/v1/"
`)
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), ".env"), []byte(
		processVariable+"=https://dotenv-override.example\n"+
			dotEnvVariable+"=https://dotenv.example\n"), 0600); err != nil {
		t.Fatalf("failed to write .env: %v", err)
	}

	config, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if got := config.Routes["process"].Destination; got != "https://process.example/v1/" {
		t.Fatalf("process destination = %q, want process environment value", got)
	}
	if got := config.Routes["dotenv"].Destination; got != "https://dotenv.example/v1/" {
		t.Fatalf("dotenv destination = %q, want .env value", got)
	}
}

func TestLoadConfigRejectsMissingRouteDestinationEnvironmentVariable(t *testing.T) {
	const variable = "LOGGING_PROXY_TEST_MISSING_DESTINATION"
	old, hadValue := os.LookupEnv(variable)
	if err := os.Unsetenv(variable); err != nil {
		t.Fatalf("failed to unset test environment variable: %v", err)
	}
	t.Cleanup(func() {
		if hadValue {
			os.Setenv(variable, old)
		} else {
			os.Unsetenv(variable)
		}
	})

	_, err := loadConfig(writeTestConfig(t, `
server: {}
routes:
  api:
    pattern: "/api/"
    destination: "${LOGGING_PROXY_TEST_MISSING_DESTINATION}/v1"
`))
	if err == nil {
		t.Fatal("expected a missing destination environment variable to fail")
	}
	if !strings.Contains(err.Error(), "route api destination") || !strings.Contains(err.Error(), variable) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadConfigAppliesRouteAuthorizationDefaults(t *testing.T) {
	config, err := loadConfig(writeTestConfig(t, `
server: {}
routes:
  api:
    pattern: "/api/"
    destination: "https://example.com/"
    authorization:
      backend_key: "literal-secret"
`))
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	authorization := config.Routes["api"].Authorization
	if authorization == nil {
		t.Fatal("expected route authorization")
	}
	if authorization.Header != "Authorization" || authorization.Template != "Bearer {}" {
		t.Fatalf("unexpected authorization defaults: %#v", authorization)
	}
	if got := renderAuthorizationValue(authorization.Template, authorization.BackendKey); got != "Bearer literal-secret" {
		t.Fatalf("rendered backend value = %q", got)
	}
}

func TestLoadConfigAllowsClientOnlyAuthorization(t *testing.T) {
	config, err := loadConfig(writeTestConfig(t, `
server: {}
routes:
  api:
    pattern: "/api/"
    destination: "https://example.com/"
    authorization:
      client_key: "local-secret"
      template: "Bearer {}"
`))
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}

	authorization := config.Routes["api"].Authorization
	if authorization == nil || authorization.BackendKey != "" || authorization.ClientKey != "local-secret" {
		t.Fatalf("unexpected client-only authorization: %#v", authorization)
	}
}

func TestLoadConfigRequiresTemplateForCustomAuthorizationHeader(t *testing.T) {
	_, err := loadConfig(writeTestConfig(t, `
server: {}
routes:
  api:
    pattern: "/api/"
    destination: "https://example.com/"
    authorization:
      header: "X-API-Key"
      backend_key: "backend-secret"
`))
	if err == nil {
		t.Fatal("expected a custom authorization header without a template to fail")
	}
	if !strings.Contains(err.Error(), `template is required for header "X-API-Key"`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadConfigRejectsEmptyAuthorization(t *testing.T) {
	_, err := loadConfig(writeTestConfig(t, `
server: {}
routes:
  api:
    pattern: "/api/"
    destination: "https://example.com/"
    authorization: {}
`))
	if err == nil {
		t.Fatal("expected empty authorization to fail")
	}
	if !strings.Contains(err.Error(), "at least one of backend_key, client_key, or client_keys") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadConfigResolvesRouteAuthorizationFromDotEnv(t *testing.T) {
	const backendVariable = "LOGGING_PROXY_TEST_DOTENV_BACKEND_KEY"
	const clientVariable = "LOGGING_PROXY_TEST_DOTENV_CLIENT_KEY"

	oldBackend, hadBackend := os.LookupEnv(backendVariable)
	if err := os.Unsetenv(backendVariable); err != nil {
		t.Fatalf("failed to unset test environment variable: %v", err)
	}
	t.Cleanup(func() {
		if hadBackend {
			os.Setenv(backendVariable, oldBackend)
		} else {
			os.Unsetenv(backendVariable)
		}
	})
	t.Setenv(clientVariable, "client-from-process")

	path := writeTestConfig(t, `
server: {}
routes:
  api:
    pattern: "/api/"
    destination: "https://example.com/"
    authorization:
      backend_key: "${LOGGING_PROXY_TEST_DOTENV_BACKEND_KEY}"
      client_key: "${LOGGING_PROXY_TEST_DOTENV_CLIENT_KEY}"
      template: "Bearer {}"
`)
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), ".env"), []byte(
		backendVariable+"=backend-from-dotenv\n"+
			clientVariable+"=client-from-dotenv\n"), 0600); err != nil {
		t.Fatalf("failed to write .env: %v", err)
	}

	config, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	authorization := config.Routes["api"].Authorization
	if authorization == nil {
		t.Fatal("expected route authorization")
	}
	if authorization.Header != "Authorization" {
		t.Fatalf("authorization header = %q, want default", authorization.Header)
	}
	if authorization.BackendKey != "backend-from-dotenv" {
		t.Fatalf("backend key was not resolved from .env")
	}
	if authorization.ClientKey != "client-from-process" {
		t.Fatalf("process environment did not override .env")
	}
	if got := renderAuthorizationValue(authorization.Template, authorization.BackendKey); got != "Bearer backend-from-dotenv" {
		t.Fatalf("rendered backend value = %q", got)
	}
}

func TestLoadConfigRejectsMissingAuthorizationEnvironmentVariable(t *testing.T) {
	const variable = "LOGGING_PROXY_TEST_MISSING_AUTHORIZATION_KEY"
	old, hadValue := os.LookupEnv(variable)
	if err := os.Unsetenv(variable); err != nil {
		t.Fatalf("failed to unset test environment variable: %v", err)
	}
	t.Cleanup(func() {
		if hadValue {
			os.Setenv(variable, old)
		} else {
			os.Unsetenv(variable)
		}
	})

	_, err := loadConfig(writeTestConfig(t, `
server: {}
routes:
  api:
    pattern: "/api/"
    destination: "https://example.com/"
    authorization:
      backend_key: "${LOGGING_PROXY_TEST_MISSING_AUTHORIZATION_KEY}"
`))
	if err == nil {
		t.Fatal("expected a missing authorization environment variable to fail")
	}
	if !strings.Contains(err.Error(), variable) || !strings.Contains(err.Error(), "not set") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadConfigValidatesAuthorizationTemplate(t *testing.T) {
	for _, template := range []string{"Bearer key", "{} {}"} {
		_, err := loadConfig(writeTestConfig(t, `
server: {}
routes:
  api:
    pattern: "/api/"
    destination: "https://example.com/"
    authorization:
      backend_key: "backend-secret"
      template: "`+template+`"
`))
		if err == nil {
			t.Fatalf("expected template %q to fail", template)
		}
		if !strings.Contains(err.Error(), "exactly one {}") {
			t.Fatalf("unexpected error for template %q: %v", template, err)
		}
	}
}

func TestLoadConfigRejectsRoutesWithoutServer(t *testing.T) {
	_, err := loadConfig(writeTestConfig(t, `
logging:
  enabled: false
proxy:
  host: "127.0.0.1"
routes:
  api:
    pattern: "/api/"
    destination: "https://example.com/"
`))
	if err == nil {
		t.Fatal("expected routes without server to fail")
	}
	if !strings.Contains(err.Error(), "routes require a server section") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadConfigRejectsConfigWithoutListeners(t *testing.T) {
	_, err := loadConfig(writeTestConfig(t, `
logging:
  enabled: false
`))
	if err == nil {
		t.Fatal("expected config without server or proxy to fail")
	}
	if !strings.Contains(err.Error(), "at least one of server or proxy") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadConfigRejectsUnknownYAMLFields(t *testing.T) {
	_, err := loadConfig(writeTestConfig(t, `
server:
  port: 5601
  host: "127.0.0.1"
  unknown_typo: true
`))
	if err == nil {
		t.Fatal("expected unknown YAML field to fail config loading")
	}
	if !strings.Contains(err.Error(), "unknown_typo") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadConfigRejectsOutOfRangePorts(t *testing.T) {
	for _, content := range []string{
		"server:\n  port: -1\n",
		"server:\n  port: 70000\n",
		"proxy:\n  port: -5\n",
		"proxy:\n  port: 65536\n",
	} {
		if _, err := loadConfig(writeTestConfig(t, content)); err == nil {
			t.Fatalf("expected invalid port config to fail: %q", content)
		}
	}
}

func TestBuildReverseProxyCatchAllWorksWithWildcardHost(t *testing.T) {
	config, err := loadConfig(writeTestConfig(t, `
server:
  host: "0.0.0.0"
  port: 5601
  not_found: "/404/"
logging:
  enabled: false
routes:
  api:
    pattern: "/api/"
    destination: "http://example.test/"
`))
	if err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	handler, err := buildReverseProxy(config, &loggingproxy.NoOpLogger{}, loggingproxy.HTTPClientProxyConfig{})
	if err != nil {
		t.Fatalf("buildReverseProxy failed: %v", err)
	}

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://0.0.0.0:5601/unknown", nil)
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 (body=%q)", rec.Code, rec.Body.String())
	}
}
