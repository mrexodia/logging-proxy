package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
	loggingproxy "github.com/mrexodia/logging-proxy"
	"github.com/mrexodia/logging-proxy/webui"
	"golang.org/x/net/http/httpguts"
	"gopkg.in/yaml.v3"
)

// Route defines a reverse proxy route configuration.
// Pattern uses Go's http.ServeMux pattern syntax (Go 1.22+):
//   - "/api/" matches "/api/" and everything under it (like "/api/v1/chat")
//   - "/exact" matches only "/exact"
//   - "/" is a catch-all that matches everything
//   - Go ServeMux supports wildcards, but this proxy currently rejects named
//     wildcards like "{id}" and "{path...}" in configured patterns
//   - The special end-anchor pattern "{$}" is still allowed
//
// Logging defaults to logging.enabled unless explicitly overridden per-route.
type Route struct {
	Pattern       string               `yaml:"pattern"`
	Destination   string               `yaml:"destination"`
	Logging       *bool                `yaml:"logging"`
	Authorization *AuthorizationConfig `yaml:"authorization"`
}

// AuthorizationConfig injects a backend credential and optionally requires a
// different credential from clients of the local reverse proxy route.
type AuthorizationConfig struct {
	Header     string   `yaml:"header"`
	BackendKey string   `yaml:"backend_key"`
	Template   string   `yaml:"template"`
	ClientKey  string   `yaml:"client_key"`
	ClientKeys []string `yaml:"client_keys"`
}

type ProxyAuthConfig struct {
	Username string `yaml:"username"`
	Password string `yaml:"password"`
}

type ProxyConfig struct {
	Host    string           `yaml:"host"`
	Port    int              `yaml:"port"`
	Verbose bool             `yaml:"verbose"`
	Auth    *ProxyAuthConfig `yaml:"auth"`
	MITM    struct {
		Enabled                   bool     `yaml:"enabled"`
		CertsDir                  string   `yaml:"certs_dir"`
		Organization              string   `yaml:"organization"`
		Hostname                  string   `yaml:"hostname"`
		IncludeHosts              []string `yaml:"include_hosts"`
		ExcludeHosts              []string `yaml:"exclude_hosts"`
		LoggingExcludeURLPrefixes []string `yaml:"logging_exclude_url_prefixes"`
	} `yaml:"mitm"`
}

type HTTPClientConfig struct {
	ProxyURL             string `yaml:"proxy_url"`
	ProxyFromEnvironment *bool  `yaml:"proxy_from_environment"`
}

type ServerConfig struct {
	Port     int    `yaml:"port"`
	Host     string `yaml:"host"`
	NotFound string `yaml:"not_found"`
	// Maintenance is optional. If present, an in-process endpoint is registered
	// that answers HTTP 503. Point a route's destination at it to take that
	// backend down (e.g. destination: "http://127.0.0.1:5601/503/").
	Maintenance *MaintenanceConfig `yaml:"maintenance"`
}

// MaintenanceConfig configures the in-process 503 endpoint.
type MaintenanceConfig struct {
	Endpoint string `yaml:"endpoint"` // e.g. "/503/"
	// Message is wrapped in an OpenAI-style error envelope (default body).
	Message string `yaml:"message"`
	// Body, when set, is sent verbatim instead of the generated envelope.
	Body        string `yaml:"body"`
	ContentType string `yaml:"content_type"` // default: application/json
	RetryAfter  int    `yaml:"retry_after"`  // seconds, default: 60
}

type Config struct {
	WebUI   *WebUIConfig  `yaml:"webui"`
	Server  *ServerConfig `yaml:"server"`
	Logging struct {
		Enabled bool   `yaml:"enabled"`
		Console bool   `yaml:"console"`
		LogDir  string `yaml:"log_dir"`
	} `yaml:"logging"`
	HTTPClient HTTPClientConfig `yaml:"http_client"`
	// proxy is optional. If present, a forward proxy listener is started.
	Proxy  *ProxyConfig     `yaml:"proxy"`
	Routes map[string]Route `yaml:"routes"`
}

type WebUIConfig struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
}

type namedServer struct {
	name   string
	server *http.Server
}

func main() {
	// Allow passing the config file as the first argument
	configFile := "config.yaml"
	if len(os.Args) > 1 {
		configFile = os.Args[1]
	}

	config, err := loadConfig(configFile)
	if err != nil {
		log.Fatal("Error loading config:", err)
	}

	logger, err := buildGlobalLogger(config)
	if err != nil {
		log.Fatal(err)
	}

	clientProxyConfig := buildHTTPClientProxyConfig(config)
	proxyEndpoints, proxyLogMessage, err := describeHTTPClientProxyConfig(clientProxyConfig)
	if err != nil {
		log.Fatal(err)
	}
	if err := validateHTTPClientProxyEndpoints(proxyEndpoints, configuredListenerAddresses(config)); err != nil {
		log.Fatal(err)
	}
	log.Print(proxyLogMessage)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var closers []io.Closer
	defer func() {
		for _, c := range closers {
			_ = c.Close()
		}
	}()

	servers := []namedServer{}
	if config.Server != nil {
		reverseHandler, err := buildReverseProxy(config, logger, clientProxyConfig)
		if err != nil {
			log.Fatal(err)
		}
		servers = append(servers, namedServer{
			name: "reverse proxy",
			server: &http.Server{
				Addr:                         net.JoinHostPort(config.Server.Host, strconv.Itoa(config.Server.Port)),
				Handler:                      reverseHandler,
				ReadHeaderTimeout:            10 * time.Second,
				DisableGeneralOptionsHandler: true,
			},
		})
	}

	if config.Proxy != nil {
		forwardHandler, closer, err := buildForwardProxyWithCloser(config.Proxy, logger, clientProxyConfig)
		if err != nil {
			log.Fatal(err)
		}
		if closer != nil {
			closers = append(closers, closer)
		}
		servers = append(servers, namedServer{
			name: "forward proxy",
			server: &http.Server{
				Addr:                         net.JoinHostPort(config.Proxy.Host, strconv.Itoa(config.Proxy.Port)),
				Handler:                      forwardHandler,
				ReadHeaderTimeout:            10 * time.Second,
				DisableGeneralOptionsHandler: true,
			},
		})
	}

	if config.WebUI != nil {
		address, err := webui.ListenAddress(config.WebUI.Host, config.WebUI.Port)
		if err != nil {
			log.Fatal(err)
		}
		directory := config.Logging.LogDir
		if directory == "" {
			directory = "logs"
		}
		store, err := webui.NewStore(directory)
		if err != nil {
			log.Fatal("Cannot open web UI log directory: ", err)
		}
		go store.Run(ctx)
		servers = append(servers, namedServer{
			name: "web UI",
			server: &http.Server{
				Addr:              address,
				Handler:           webui.NewHandler(store),
				ReadHeaderTimeout: 10 * time.Second,
				IdleTimeout:       60 * time.Second,
			},
		})
	}

	errCh := make(chan error, len(servers))
	for _, srv := range servers {
		log.Printf("%s starting on %s", srv.name, srv.server.Addr)
		go func(s namedServer) {
			if err := s.server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- fmt.Errorf("%s failed: %w", s.name, err)
			}
		}(srv)
	}

	select {
	case err := <-errCh:
		stop()
		shutdownServers(servers)
		log.Fatal(err)
	case <-ctx.Done():
		log.Print("Shutting down...")
		shutdownServers(servers)
	}
}

func shutdownServers(servers []namedServer) {
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	for _, srv := range servers {
		_ = srv.server.Shutdown(shutdownCtx)
		_ = srv.server.Close()
	}
}

func buildGlobalLogger(config *Config) (loggingproxy.Logger, error) {
	// Configure logger
	if !config.Logging.Enabled {
		return &loggingproxy.NoOpLogger{}, nil
	}

	logDir := config.Logging.LogDir
	if logDir == "" {
		logDir = "logs"
	}

	fileLogger, err := loggingproxy.NewFileLogger(logDir, config.Logging.Console)
	if err != nil {
		return nil, fmt.Errorf("failed to create file logger: %w", err)
	}
	log.Printf("Logging requests/responses to: %s", logDir)
	return fileLogger, nil
}

func buildHTTPClientProxyConfig(config *Config) loggingproxy.HTTPClientProxyConfig {
	return loggingproxy.HTTPClientProxyConfig{
		ProxyURL:             strings.TrimSpace(config.HTTPClient.ProxyURL),
		ProxyFromEnvironment: config.HTTPClient.ProxyFromEnvironment,
	}
}

type httpClientProxyEndpoint struct {
	label string
	url   *url.URL
}

type listenerAddress struct {
	name string
	host string
	port int
}

func describeHTTPClientProxyConfig(config loggingproxy.HTTPClientProxyConfig) ([]httpClientProxyEndpoint, string, error) {
	if strings.TrimSpace(config.ProxyURL) != "" {
		proxyURL, err := loggingproxy.ParseHTTPClientProxyURL(config.ProxyURL)
		if err != nil {
			return nil, "", err
		}
		return []httpClientProxyEndpoint{{label: "http_client.proxy_url", url: proxyURL}},
			fmt.Sprintf("HTTP client proxy: %s (from http_client.proxy_url)", proxyURL.Redacted()), nil
	}

	if config.ProxyFromEnvironment != nil && !*config.ProxyFromEnvironment {
		return nil, "HTTP client proxy: disabled", nil
	}

	envConfig := loggingproxy.ReadHTTPClientProxyEnvironment()
	endpoints := []httpClientProxyEndpoint{}
	parts := []string{}
	if strings.TrimSpace(envConfig.HTTPProxy) != "" {
		proxyURL, err := loggingproxy.ParseHTTPClientProxyURL(envConfig.HTTPProxy)
		if err != nil {
			return nil, "", fmt.Errorf("invalid HTTP_PROXY: %w", err)
		}
		endpoints = append(endpoints, httpClientProxyEndpoint{label: "HTTP_PROXY", url: proxyURL})
		parts = append(parts, fmt.Sprintf("HTTP_PROXY=%s", proxyURL.Redacted()))
	}
	if strings.TrimSpace(envConfig.HTTPSProxy) != "" {
		proxyURL, err := loggingproxy.ParseHTTPClientProxyURL(envConfig.HTTPSProxy)
		if err != nil {
			return nil, "", fmt.Errorf("invalid HTTPS_PROXY: %w", err)
		}
		endpoints = append(endpoints, httpClientProxyEndpoint{label: "HTTPS_PROXY", url: proxyURL})
		parts = append(parts, fmt.Sprintf("HTTPS_PROXY=%s", proxyURL.Redacted()))
	}
	if strings.TrimSpace(envConfig.NoProxy) != "" {
		parts = append(parts, fmt.Sprintf("NO_PROXY=%q", envConfig.NoProxy))
	}
	if len(endpoints) == 0 {
		return nil, "HTTP client proxy: none configured", nil
	}
	return endpoints, "HTTP client proxy: " + strings.Join(parts, ", "), nil
}

func configuredListenerAddresses(config *Config) []listenerAddress {
	listeners := []listenerAddress{}
	if config.Server != nil {
		listeners = append(listeners, listenerAddress{name: "reverse", host: config.Server.Host, port: config.Server.Port})
	}
	if config.Proxy != nil {
		listeners = append(listeners, listenerAddress{name: "forward", host: config.Proxy.Host, port: config.Proxy.Port})
	}
	return listeners
}

func validateHTTPClientProxyEndpoints(endpoints []httpClientProxyEndpoint, listeners []listenerAddress) error {
	for _, endpoint := range endpoints {
		for _, listener := range listeners {
			pointsToSelf, err := proxyEndpointPointsToListener(endpoint.url, listener)
			if err != nil {
				return fmt.Errorf("failed to resolve HTTP client proxy %s=%s against %s listener %s:%d: %w", endpoint.label, endpoint.url.Redacted(), listener.name, listener.host, listener.port, err)
			}
			if pointsToSelf {
				return fmt.Errorf("HTTP client proxy %s=%s points to this process's %s listener at %s:%d", endpoint.label, endpoint.url.Redacted(), listener.name, listener.host, listener.port)
			}
		}
	}
	return nil
}

func proxyEndpointPointsToListener(proxyURL *url.URL, listener listenerAddress) (bool, error) {
	if proxyURL == nil {
		return false, nil
	}
	proxyPort, err := proxyURLPort(proxyURL)
	if err != nil {
		return false, err
	}
	if proxyPort != listener.port {
		return false, nil
	}

	proxyHost := proxyURL.Hostname()
	listenerHost := listener.host
	if isWildcardHost(proxyHost) {
		return true, nil
	}
	if strings.EqualFold(normalizeAddressHost(proxyHost), normalizeAddressHost(listenerHost)) {
		return true, nil
	}
	if isLoopbackHost(proxyHost) && isLoopbackHost(listenerHost) {
		return true, nil
	}
	if isWildcardHost(listenerHost) {
		return hostResolvesToLocal(proxyHost)
	}

	proxyIPs, err := resolveHostIPs(proxyHost)
	if err != nil {
		return false, err
	}
	listenerIPs, err := resolveHostIPs(listenerHost)
	if err != nil {
		return false, err
	}
	return ipSetsIntersect(proxyIPs, listenerIPs), nil
}

func proxyURLPort(proxyURL *url.URL) (int, error) {
	if port := proxyURL.Port(); port != "" {
		parsedPort, err := strconv.Atoi(port)
		if err != nil {
			return 0, fmt.Errorf("invalid proxy port %q", port)
		}
		return parsedPort, nil
	}

	switch strings.ToLower(proxyURL.Scheme) {
	case "http":
		return 80, nil
	case "https":
		return 443, nil
	case "socks5", "socks5h":
		return 1080, nil
	default:
		return 0, fmt.Errorf("unsupported proxy scheme %q", proxyURL.Scheme)
	}
}

func hostResolvesToLocal(host string) (bool, error) {
	hostIPs, err := resolveHostIPs(host)
	if err != nil {
		return false, err
	}
	localIPs, err := localHostIPs()
	if err != nil {
		return false, err
	}
	return ipSetsIntersect(hostIPs, localIPs), nil
}

func localHostIPs() ([]net.IP, error) {
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	for _, iface := range interfaces {
		addrs, err := iface.Addrs()
		if err != nil {
			return nil, err
		}
		for _, addr := range addrs {
			switch value := addr.(type) {
			case *net.IPNet:
				ips = append(ips, value.IP)
			case *net.IPAddr:
				ips = append(ips, value.IP)
			}
		}
	}
	if hostname, err := os.Hostname(); err == nil && hostname != "" {
		if hostnameIPs, err := net.LookupIP(hostname); err == nil {
			ips = append(ips, hostnameIPs...)
		}
	}
	return ips, nil
}

func resolveHostIPs(host string) ([]net.IP, error) {
	host = normalizeAddressHost(host)
	if host == "" {
		return nil, fmt.Errorf("empty host")
	}
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, nil
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return nil, err
	}
	if len(ips) == 0 {
		return nil, fmt.Errorf("host %q resolved to no addresses", host)
	}
	return ips, nil
}

func ipSetsIntersect(a, b []net.IP) bool {
	for _, left := range a {
		for _, right := range b {
			if left != nil && right != nil && left.Equal(right) {
				return true
			}
		}
	}
	return false
}

func isWildcardHost(host string) bool {
	host = normalizeAddressHost(host)
	return host == "" || host == "0.0.0.0" || host == "::"
}

func isLoopbackHost(host string) bool {
	host = normalizeAddressHost(host)
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func normalizeAddressHost(host string) string {
	host = strings.TrimSpace(host)
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	host = strings.TrimSuffix(host, ".")
	return strings.ToLower(host)
}

func buildReverseProxy(config *Config, globalLogger loggingproxy.Logger, clientProxyConfig loggingproxy.HTTPClientProxyConfig) (http.Handler, error) {
	proxy, err := loggingproxy.NewProxyServerWithHTTPClientProxy(config.Server.NotFound, clientProxyConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to configure reverse proxy HTTP client: %w", err)
	}
	noOpLogger := &loggingproxy.NoOpLogger{}

	routeNames := make([]string, 0, len(config.Routes))
	for routeName := range config.Routes {
		routeNames = append(routeNames, routeName)
	}
	sort.Strings(routeNames)

	hasCatchAll := false
	for _, routeName := range routeNames {
		route := config.Routes[routeName]
		logger := loggingproxy.Logger(noOpLogger)
		loggingEnabled := config.Logging.Enabled
		if route.Logging != nil {
			loggingEnabled = *route.Logging
		}
		if loggingEnabled {
			logger = globalLogger
			log.Printf("[route] %s -> %s (logging enabled)", route.Pattern, route.Destination)
		} else {
			log.Printf("[route] %s -> %s (logging disabled)", route.Pattern, route.Destination)
		}

		if !strings.HasSuffix(route.Pattern, "/") {
			log.Printf("  (warning) Pattern %q has no trailing '/'; will not match subpaths", route.Pattern)
		}

		options := loggingproxy.RouteOptions{}
		if route.Authorization != nil {
			authorization := route.Authorization
			options.Authorization = &loggingproxy.RouteAuthorization{
				Header: authorization.Header,
			}
			if authorization.BackendKey != "" {
				options.Authorization.BackendValue = renderAuthorizationValue(authorization.Template, authorization.BackendKey)
			}
			if authorization.ClientKey != "" {
				options.Authorization.ClientValue = renderAuthorizationValue(authorization.Template, authorization.ClientKey)
			}
			for _, key := range authorization.ClientKeys {
				options.Authorization.ClientValues = append(options.Authorization.ClientValues, renderAuthorizationValue(authorization.Template, key))
			}
		}

		if err := proxy.AddRouteWithOptions(route.Pattern, route.Destination, logger, options); err != nil {
			return nil, fmt.Errorf("failed to add route %s: %w", route.Pattern, err)
		}
		if route.Pattern == "/" {
			hasCatchAll = true
		}
	}

	if m := config.Server.Maintenance; m != nil && m.Endpoint != "" {
		log.Printf("Registering in-process maintenance 503 endpoint: %s", m.Endpoint)
		if err := proxy.AddMaintenanceEndpoint(m.Endpoint, loggingproxy.MaintenanceOptions{
			Message:           m.Message,
			Body:              m.Body,
			ContentType:       m.ContentType,
			RetryAfterSeconds: m.RetryAfter,
		}); err != nil {
			return nil, fmt.Errorf("failed to add maintenance endpoint: %w", err)
		}
	}

	// Set up catch-all 404 handler in-process if no "/" route was configured.
	if !hasCatchAll && config.Server.NotFound != "" {
		log.Printf("Registering in-process catch-all 404 handler (not_found: %s)", config.Server.NotFound)
		logger := loggingproxy.Logger(noOpLogger)
		if config.Logging.Enabled {
			logger = globalLogger
		}
		if err := proxy.AddNotFoundCatchAll(logger); err != nil {
			return nil, fmt.Errorf("failed to add catch-all route: %w", err)
		}
	}

	return proxy, nil
}

func buildForwardProxy(config *ProxyConfig, globalLogger loggingproxy.Logger, clientProxyConfig loggingproxy.HTTPClientProxyConfig) (http.Handler, error) {
	handler, _, err := buildForwardProxyWithCloser(config, globalLogger, clientProxyConfig)
	return handler, err
}

func buildForwardProxyWithCloser(config *ProxyConfig, globalLogger loggingproxy.Logger, clientProxyConfig loggingproxy.HTTPClientProxyConfig) (http.Handler, io.Closer, error) {
	options := loggingproxy.HTTPProxyOptions{
		Logger:                    globalLogger,
		MITM:                      config.MITM.Enabled,
		MITMIncludeHosts:          config.MITM.IncludeHosts,
		MITMExcludeHosts:          config.MITM.ExcludeHosts,
		LoggingExcludeURLPrefixes: config.MITM.LoggingExcludeURLPrefixes,
		ClientProxy:               clientProxyConfig,
		Verbose:                   config.Verbose,
	}

	if config.Auth != nil {
		if config.Auth.Username == "" || config.Auth.Password == "" {
			return nil, nil, fmt.Errorf("proxy.auth requires both username and password")
		}
		options.Auth = loggingproxy.HTTPProxyAuthConfig{
			Username: config.Auth.Username,
			Password: config.Auth.Password,
		}
		log.Printf("Forward proxy authentication enabled for user %q", config.Auth.Username)
	}

	var caCloser io.Closer
	if config.MITM.Enabled {
		crlHost, err := crlHostname(config.MITM.Hostname, config.Host, config.Port)
		if err != nil {
			return nil, nil, err
		}
		ca, err := loggingproxy.NewMITMCA(loggingproxy.MITMCAConfig{
			CertsDir:     config.MITM.CertsDir,
			Organization: config.MITM.Organization,
			CRLHost:      crlHost,
		})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to initialize MITM CA: %w", err)
		}
		options.MITMCA = ca
		caCloser = ca
		if len(config.MITM.IncludeHosts) > 0 {
			log.Printf("MITM included hosts: %s", strings.Join(config.MITM.IncludeHosts, ", "))
		}
		if len(config.MITM.ExcludeHosts) > 0 {
			log.Printf("MITM excluded hosts: %s", strings.Join(config.MITM.ExcludeHosts, ", "))
		}
		if len(config.MITM.LoggingExcludeURLPrefixes) > 0 {
			log.Printf("MITM logging excluded URL prefixes: %s", strings.Join(config.MITM.LoggingExcludeURLPrefixes, ", "))
		}
	}

	proxy, err := loggingproxy.NewHTTPProxyServer(options)
	if err != nil {
		if caCloser != nil {
			_ = caCloser.Close()
		}
		return nil, nil, err
	}
	return proxy, caCloser, nil
}

func crlHostname(configuredHostname, listenHost string, port int) (string, error) {
	host := strings.TrimSpace(configuredHostname)
	if host == "" {
		host = strings.TrimSpace(listenHost)
	}
	if strings.Contains(host, "://") {
		return "", fmt.Errorf("proxy.mitm.hostname must be a hostname or host:port, not a URL: %q", host)
	}
	if isWildcardHost(host) {
		return "", fmt.Errorf("proxy.mitm.hostname is required when proxy.host is %q", listenHost)
	}
	if splitHost, splitPort, err := net.SplitHostPort(host); err == nil {
		if splitHost == "" || splitPort == "" || isWildcardHost(splitHost) {
			return "", fmt.Errorf("invalid proxy.mitm.hostname %q", host)
		}
		return host, nil
	}
	host = normalizeAddressHost(host)
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

var environmentReferencePattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func renderAuthorizationValue(template, key string) string {
	return strings.Replace(template, "{}", key, 1)
}

func readDotEnv(configFilename string) (map[string]string, error) {
	dotEnvFilename := filepath.Join(filepath.Dir(configFilename), ".env")
	environment, err := godotenv.Read(dotEnvFilename)
	if err == nil {
		return environment, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	return nil, fmt.Errorf("failed to read %s: %w", dotEnvFilename, err)
}

func resolveEnvironmentVariable(name string, dotEnv map[string]string) (string, error) {
	if resolved, ok := os.LookupEnv(name); ok {
		if resolved == "" {
			return "", fmt.Errorf("environment variable %s is empty", name)
		}
		return resolved, nil
	}
	if resolved, ok := dotEnv[name]; ok {
		if resolved == "" {
			return "", fmt.Errorf("environment variable %s is empty", name)
		}
		return resolved, nil
	}
	return "", fmt.Errorf("environment variable %s is not set", name)
}

// resolveEnvironmentValue resolves only an exact ${VARIABLE} value. This keeps
// credentials literal unless the whole configured value is an explicit reference.
func resolveEnvironmentValue(value string, dotEnv map[string]string) (string, error) {
	matches := environmentReferencePattern.FindStringSubmatch(value)
	if matches == nil || matches[0] != value {
		return value, nil
	}
	return resolveEnvironmentVariable(matches[1], dotEnv)
}

// expandEnvironmentValues expands every ${VARIABLE} reference within a value.
func expandEnvironmentValues(value string, dotEnv map[string]string) (string, error) {
	var expansionErr error
	expanded := environmentReferencePattern.ReplaceAllStringFunc(value, func(reference string) string {
		if expansionErr != nil {
			return reference
		}
		matches := environmentReferencePattern.FindStringSubmatch(reference)
		resolved, err := resolveEnvironmentVariable(matches[1], dotEnv)
		if err != nil {
			expansionErr = err
			return reference
		}
		return resolved
	})
	if expansionErr != nil {
		return "", expansionErr
	}
	return expanded, nil
}

func resolveRouteAuthorization(routeName string, authorization *AuthorizationConfig, dotEnv map[string]string) error {
	if authorization == nil {
		return nil
	}

	authorization.Header = strings.TrimSpace(authorization.Header)
	if authorization.Header == "" {
		authorization.Header = "Authorization"
	}
	if !httpguts.ValidHeaderFieldName(authorization.Header) {
		return fmt.Errorf("route %s authorization header %q is invalid", routeName, authorization.Header)
	}
	if authorization.Template == "" {
		if strings.EqualFold(authorization.Header, "Authorization") {
			authorization.Template = "Bearer {}"
		} else {
			return fmt.Errorf("route %s authorization template is required for header %q", routeName, authorization.Header)
		}
	}
	if strings.Count(authorization.Template, "{}") != 1 {
		return fmt.Errorf("route %s authorization template must contain exactly one {} placeholder", routeName)
	}

	if authorization.ClientKeys != nil && len(authorization.ClientKeys) == 0 {
		return fmt.Errorf("route %s authorization client_keys must not be an empty list", routeName)
	}
	if authorization.BackendKey == "" && authorization.ClientKey == "" && len(authorization.ClientKeys) == 0 {
		return fmt.Errorf("route %s authorization requires at least one of backend_key, client_key, or client_keys", routeName)
	}

	var err error
	if authorization.BackendKey != "" {
		authorization.BackendKey, err = resolveEnvironmentValue(authorization.BackendKey, dotEnv)
		if err != nil {
			return fmt.Errorf("route %s authorization backend_key: %w", routeName, err)
		}
		if !httpguts.ValidHeaderFieldValue(renderAuthorizationValue(authorization.Template, authorization.BackendKey)) {
			return fmt.Errorf("route %s authorization backend value is not a valid HTTP header value", routeName)
		}
	}

	if authorization.ClientKey != "" {
		authorization.ClientKey, err = resolveEnvironmentValue(authorization.ClientKey, dotEnv)
		if err != nil {
			return fmt.Errorf("route %s authorization client_key: %w", routeName, err)
		}
		if !httpguts.ValidHeaderFieldValue(renderAuthorizationValue(authorization.Template, authorization.ClientKey)) {
			return fmt.Errorf("route %s authorization client value is not a valid HTTP header value", routeName)
		}
	}
	for i, key := range authorization.ClientKeys {
		resolved, err := resolveEnvironmentValue(key, dotEnv)
		if err != nil {
			return fmt.Errorf("route %s authorization client_keys[%d]: %w", routeName, i, err)
		}
		if resolved == "" {
			return fmt.Errorf("route %s authorization client_keys[%d] must not be empty", routeName, i)
		}
		if !httpguts.ValidHeaderFieldValue(renderAuthorizationValue(authorization.Template, resolved)) {
			return fmt.Errorf("route %s authorization client_keys[%d] is not a valid HTTP header value", routeName, i)
		}
		authorization.ClientKeys[i] = resolved
	}
	return nil
}

func resolveProxyAuth(auth *ProxyAuthConfig, dotEnv map[string]string) error {
	if auth == nil {
		return nil
	}

	var err error
	auth.Username, err = resolveEnvironmentValue(auth.Username, dotEnv)
	if err != nil {
		return fmt.Errorf("proxy.auth.username: %w", err)
	}
	auth.Password, err = resolveEnvironmentValue(auth.Password, dotEnv)
	if err != nil {
		return fmt.Errorf("proxy.auth.password: %w", err)
	}
	if auth.Username == "" || auth.Password == "" {
		return fmt.Errorf("proxy.auth requires both username and password")
	}
	return nil
}

func loadConfig(filename string) (*Config, error) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, err
	}

	dotEnv, err := readDotEnv(filename)
	if err != nil {
		return nil, err
	}

	var config Config
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	decoder.KnownFields(true)
	if err := decoder.Decode(&config); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}

	if config.Proxy != nil {
		if err := resolveProxyAuth(config.Proxy.Auth, dotEnv); err != nil {
			return nil, err
		}
	}

	for routeName, route := range config.Routes {
		route.Destination, err = expandEnvironmentValues(route.Destination, dotEnv)
		if err != nil {
			return nil, fmt.Errorf("route %s destination: %w", routeName, err)
		}
		if err := resolveRouteAuthorization(routeName, route.Authorization, dotEnv); err != nil {
			return nil, err
		}
		config.Routes[routeName] = route
	}

	if config.Server == nil && len(config.Routes) > 0 {
		return nil, fmt.Errorf("routes require a server section")
	}
	if config.Server == nil && config.Proxy == nil {
		return nil, fmt.Errorf("configuration must include at least one of server or proxy")
	}
	if config.Server != nil {
		if config.Server.Host == "" {
			config.Server.Host = "localhost"
		}
		if config.Server.Port == 0 {
			config.Server.Port = 5601
		}
		if config.Server.Port < 1 || config.Server.Port > 65535 {
			return nil, fmt.Errorf("server.port must be between 1 and 65535, got %d", config.Server.Port)
		}
	}
	if config.Proxy != nil {
		if config.Proxy.Host == "" {
			config.Proxy.Host = "localhost"
		}
		if config.Proxy.Port == 0 {
			config.Proxy.Port = 8080
		}
		if config.Proxy.Port < 1 || config.Proxy.Port > 65535 {
			return nil, fmt.Errorf("proxy.port must be between 1 and 65535, got %d", config.Proxy.Port)
		}
	}
	if config.WebUI != nil {
		if _, err := webui.ListenAddress(config.WebUI.Host, config.WebUI.Port); err != nil {
			return nil, err
		}
	}

	return &config, nil
}
