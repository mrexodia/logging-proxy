package loggingproxy

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/google/uuid"
	"golang.org/x/net/http/httpguts"
)

// RouteAuthorization configures an optional client credential check and an
// optional authorization value sent to the backend for a reverse proxy route.
// ClientValue and ClientValues are combined into an allowlist. When client
// credentials are configured without BackendValue, the validated header is
// removed before forwarding.
type RouteAuthorization struct {
	Header       string
	BackendValue string
	ClientValue  string // Legacy single credential; accepted alongside ClientValues.
	ClientValues []string
}

// RouteOptions configures optional behavior for a reverse proxy route.
type RouteOptions struct {
	Authorization *RouteAuthorization
}

type ProxyServer struct {
	mux    *http.ServeMux
	client *http.Client
}

func NewProxyServer(notFoundEndpoint string) *ProxyServer {
	return newProxyServerWithClient(notFoundEndpoint, newDirectHTTPClient())
}

func NewProxyServerWithHTTPClientProxy(notFoundEndpoint string, proxyConfig HTTPClientProxyConfig) (*ProxyServer, error) {
	client, err := newHTTPClient(proxyConfig)
	if err != nil {
		return nil, err
	}
	return newProxyServerWithClient(notFoundEndpoint, client), nil
}

func newProxyServerWithClient(notFoundEndpoint string, client *http.Client) *ProxyServer {
	mux := http.NewServeMux()
	if notFoundEndpoint != "" {
		if !strings.HasSuffix(notFoundEndpoint, "/") {
			notFoundEndpoint += "/"
		}
		mux.HandleFunc(notFoundEndpoint, func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, fmt.Sprintf("No route found for %s", r.URL.String()), http.StatusNotFound)
		})
	}
	if client == nil {
		client = newDirectHTTPClient()
	}
	return &ProxyServer{
		mux:    mux,
		client: client,
	}
}

// ServeHTTP implements http.Handler interface
func (s *ProxyServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mux.ServeHTTP(w, r)
}

var routeWildcardRegex = regexp.MustCompile(`{[a-zA-Z0-9_.]+`)

func registerMuxHandler(mux *http.ServeMux, pattern string, handler http.HandlerFunc) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("failed to register route pattern %q: %v", pattern, recovered)
		}
	}()
	mux.HandleFunc(pattern, handler)
	return nil
}

func (s *ProxyServer) AddRoute(pattern string, destination string, logger Logger) error {
	return s.AddRouteWithOptions(pattern, destination, logger, RouteOptions{})
}

func (s *ProxyServer) AddRouteWithOptions(pattern string, destination string, logger Logger, options RouteOptions) error {
	// Make sure the pattern doesn't contain a wildcard
	if routeWildcardRegex.MatchString(pattern) {
		return fmt.Errorf("pattern %s contains a wildcard, which is not supported", pattern)
	}

	// Append a named wildcard so we can extract the path from the request
	if strings.HasSuffix(pattern, "/") {
		pattern += "{path...}"
	}

	destinationURL, err := url.Parse(destination)
	if err != nil {
		return fmt.Errorf("failed to parse destination URL %q: %v", destination, err)
	}

	// Go URLs support relative paths, but passing them to the http.Client after
	// JoinPath will result in an invalid HTTP request.
	// Issue: https://github.com/golang/go/issues/76635
	if destinationURL.Path == "" {
		destinationURL.Path = "/"
	}
	// Use the same normalization as wildcard requests for the containment
	// check. Keep the original URL for requests with no path to append.
	basePath := destinationURL.JoinPath().Path

	authorization, err := validateRouteAuthorization(options.Authorization)
	if err != nil {
		return err
	}

	return registerMuxHandler(s.mux, pattern, func(w http.ResponseWriter, r *http.Request) {
		if authorization != nil {
			if !authorization.acceptsClientValue(r.Header.Get(authorization.Header)) {
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
		}
		s.handleRequest(w, r, *destinationURL, basePath, logger, authorization)
	})
}

// MaintenanceOptions configures the in-process maintenance endpoint.
type MaintenanceOptions struct {
	// Message is placed in an OpenAI-style error envelope. Ignored when Body is set.
	Message string
	// Body is sent verbatim when non-empty, overriding Message.
	Body string
	// ContentType of the response. Defaults to application/json.
	ContentType string
	// RetryAfterSeconds sets the Retry-After header. Defaults to 60.
	RetryAfterSeconds int
}

const defaultMaintenanceMessage = "This endpoint is temporarily down for maintenance. Please retry later."

// AddMaintenanceEndpoint registers an in-process endpoint (for example "/503/")
// that answers every request beneath it with HTTP 503 and a fixed body. Point a
// route's destination at it (e.g. http://127.0.0.1:5601/503/) to take that
// backend down for maintenance while keeping the proxy and its logging running.
func (s *ProxyServer) AddMaintenanceEndpoint(pattern string, options MaintenanceOptions) error {
	if !strings.HasSuffix(pattern, "/") {
		pattern += "/"
	}

	contentType := strings.TrimSpace(options.ContentType)
	if contentType == "" {
		contentType = "application/json"
	}
	retryAfter := options.RetryAfterSeconds
	if retryAfter <= 0 {
		retryAfter = 60
	}

	body := options.Body
	if body == "" {
		message := strings.TrimSpace(options.Message)
		if message == "" {
			message = defaultMaintenanceMessage
		}
		encoded, err := json.Marshal(map[string]any{
			"error": map[string]any{
				"message": message,
				"type":    "server_error",
				"param":   nil,
				"code":    "maintenance",
			},
		})
		if err != nil {
			return fmt.Errorf("failed to encode maintenance body: %w", err)
		}
		body = string(encoded) + "\n"
	}

	retryAfterValue := fmt.Sprintf("%d", retryAfter)
	return registerMuxHandler(s.mux, pattern, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Retry-After", retryAfterValue)
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, body)
	})
}

// AddNotFoundCatchAll registers an in-process "/" fallback handler that logs
// unmatched requests (when capture is enabled) and responds with HTTP 404
// without opening a loopback proxy connection to itself.
func (s *ProxyServer) AddNotFoundCatchAll(logger Logger) error {
	return registerMuxHandler(s.mux, "/{path...}", func(w http.ResponseWriter, r *http.Request) {
		requestTime := time.Now()
		bodyText := fmt.Sprintf("No route found for %s\n", r.URL.String())

		if loggerCaptureEnabled(logger) {
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			sourceURL := fmt.Sprintf("%s://%s%s", scheme, r.Host, r.URL.String())
			requestContentEncoding := r.Header.Get("Content-Encoding")
			metadata := RequestMetadata{
				ID:                     uuid.New().String(),
				Pattern:                r.Pattern,
				Method:                 r.Method,
				SourceURL:              sourceURL,
				DestinationURL:         sourceURL,
				RequestStartedAt:       requestTime,
				RequestContentEncoding: requestContentEncoding,
			}

			var reqBodyBytes []byte
			if r.Body != nil {
				reqBodyBytes, _ = io.ReadAll(r.Body)
				_ = r.Body.Close()
			}
			reqHeaders := r.Header.Clone()
			go logDecompressedRequest(logger, metadata, requestTime, r.Method, sourceURL, r.Proto, reqHeaders, requestContentEncoding, io.NopCloser(bytes.NewReader(reqBodyBytes)))

			responseTime := time.Now()
			respHeaders := http.Header{
				"Content-Type":           {"text/plain; charset=utf-8"},
				"X-Content-Type-Options": {"nosniff"},
			}
			metadata.UpstreamResponseAt = &responseTime
			metadata.UpstreamHeaderDurationMS = responseTime.Sub(requestTime).Milliseconds()
			metadata.ResponseStatus = fmt.Sprintf("%d %s", http.StatusNotFound, http.StatusText(http.StatusNotFound))
			metadata.ResponseStatusCode = http.StatusNotFound
			go logDecompressedResponse(logger, metadata, responseTime, r.Proto, metadata.ResponseStatus, respHeaders, "", io.NopCloser(strings.NewReader(bodyText)))
		}

		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, bodyText)
	})
}

func validateRouteAuthorization(authorization *RouteAuthorization) (*RouteAuthorization, error) {
	if authorization == nil {
		return nil, nil
	}

	validated := *authorization
	validated.Header = strings.TrimSpace(validated.Header)
	if validated.Header == "" {
		validated.Header = "Authorization"
	}
	if !httpguts.ValidHeaderFieldName(validated.Header) {
		return nil, fmt.Errorf("invalid authorization header name %q", validated.Header)
	}
	if validated.ClientValues != nil && len(validated.ClientValues) == 0 {
		return nil, fmt.Errorf("authorization client values must not be an empty list")
	}
	validated.ClientValues = append([]string(nil), authorization.ClientValues...)
	for i, value := range validated.ClientValues {
		if value == "" || !httpguts.ValidHeaderFieldValue(value) {
			return nil, fmt.Errorf("authorization client value at index %d must be a non-empty valid HTTP header value", i)
		}
	}
	if validated.BackendValue == "" && validated.ClientValue == "" && len(validated.ClientValues) == 0 {
		return nil, fmt.Errorf("authorization requires a backend value, a client value, or both")
	}
	if validated.BackendValue != "" && !httpguts.ValidHeaderFieldValue(validated.BackendValue) {
		return nil, fmt.Errorf("authorization backend value is not a valid HTTP header value")
	}
	if validated.ClientValue != "" && !httpguts.ValidHeaderFieldValue(validated.ClientValue) {
		return nil, fmt.Errorf("authorization client value is not a valid HTTP header value")
	}
	return &validated, nil
}

func (a *RouteAuthorization) acceptsClientValue(value string) bool {
	if a.ClientValue == "" && len(a.ClientValues) == 0 {
		return true
	}
	matched := 0
	if a.ClientValue != "" {
		matched |= subtle.ConstantTimeCompare([]byte(value), []byte(a.ClientValue))
	}
	for _, allowed := range a.ClientValues {
		matched |= subtle.ConstantTimeCompare([]byte(value), []byte(allowed))
	}
	return matched == 1
}

type readCloser struct {
	io.Reader
	io.Closer
}

const proxyCopyBufferSize = 32 * 1024

var proxyCopyBufferPool = sync.Pool{
	New: func() any {
		return new([proxyCopyBufferSize]byte)
	},
}

func copyProxyStream(destination io.Writer, source io.Reader) (int64, error) {
	buffer := proxyCopyBufferPool.Get().(*[proxyCopyBufferSize]byte)
	defer proxyCopyBufferPool.Put(buffer)

	// Hide optional ReaderFrom/WriterTo methods so io.CopyBuffer uses the
	// supplied pooled buffer rather than allocating inside an optimized path.
	writer := struct{ io.Writer }{Writer: destination}
	reader := struct{ io.Reader }{Reader: source}
	return io.CopyBuffer(writer, reader, buffer[:])
}

type bestEffortTeeReader struct {
	source   io.Reader
	writer   *io.PipeWriter
	disabled bool
}

func (t *bestEffortTeeReader) Read(p []byte) (int, error) {
	n, err := t.source.Read(p)
	if n > 0 && !t.disabled {
		if _, writeErr := t.writer.Write(p[:n]); writeErr != nil {
			// Logging is best-effort. Never fail proxying because the log
			// reader closed early (e.g., disk full or abandoning logger).
			t.disabled = true
			_ = t.writer.CloseWithError(writeErr)
		}
	}
	return n, err
}

var hopByHopHeaders = []string{
	"Connection",
	"Keep-Alive",
	"Proxy-Authenticate",
	"Proxy-Authorization",
	"Proxy-Connection",
	"Te",
	"Trailers",
	"Transfer-Encoding",
	"Upgrade",
}

func stripHopByHopHeaders(headers http.Header) {
	if headers == nil {
		return
	}
	for _, value := range headers.Values("Connection") {
		for _, field := range strings.Split(value, ",") {
			if field = strings.TrimSpace(field); field != "" {
				headers.Del(field)
			}
		}
	}
	for _, name := range hopByHopHeaders {
		if name == "Te" && strings.EqualFold(headers.Get("Te"), "trailers") {
			continue
		}
		headers.Del(name)
	}
}

func copyNonHopByHopHeaders(dst, src http.Header) {
	cloned := src.Clone()
	stripHopByHopHeaders(cloned)
	for key, values := range cloned {
		for _, value := range values {
			dst.Add(key, value)
		}
	}
}

func applyRouteAuthorization(headers http.Header, authorization *RouteAuthorization) http.Header {
	if authorization == nil {
		return headers
	}
	if headers == nil {
		headers = make(http.Header)
	}
	if authorization.BackendValue == "" {
		headers.Del(authorization.Header)
	} else {
		headers.Set(authorization.Header, authorization.BackendValue)
	}
	return headers
}

// pathWithin reports whether path is base itself or below it, whether or not
// base ends with a slash.
func pathWithin(path, base string) bool {
	base = strings.TrimSuffix(base, "/")
	return path == base || strings.HasPrefix(path, base+"/")
}

func cloneRequestForProxy(request *http.Request, destinationURL url.URL, authorization *RouteAuthorization, keepUpgrade bool) *http.Request {
	out := request.Clone(request.Context())
	out.URL = &destinationURL
	out.Host = destinationURL.Host
	out.RequestURI = ""
	out.Header = applyRouteAuthorization(out.Header, authorization)
	if !keepUpgrade {
		stripHopByHopHeaders(out.Header)
	}
	return out
}

func shouldSkipLoggedRequestHeader(name string, stripContentEncoding bool) bool {
	return strings.EqualFold(name, "Host") ||
		(stripContentEncoding && strings.EqualFold(name, "Content-Encoding")) ||
		strings.EqualFold(name, "Proxy-Authorization") ||
		strings.EqualFold(name, "Proxy-Authenticate")
}

func parseContentEncodings(encoding string) ([]string, error) {
	encoding = strings.TrimSpace(strings.ToLower(encoding))
	if encoding == "" || encoding == "identity" {
		return nil, nil
	}

	parts := strings.Split(encoding, ",")
	encodings := make([]string, 0, len(parts))
	for _, part := range parts {
		enc := strings.TrimSpace(part)
		switch enc {
		case "", "identity":
			continue
		case "gzip", "x-gzip", "deflate", "br":
			encodings = append(encodings, enc)
		case "compress", "x-compress":
			return nil, fmt.Errorf("compress/LZW encoding not supported")
		default:
			return nil, fmt.Errorf("unknown encoding: %s", enc)
		}
	}
	return encodings, nil
}

type prefixCaptureReader struct {
	source    io.Reader
	captured  bytes.Buffer
	recording bool
}

func (p *prefixCaptureReader) Read(buf []byte) (int, error) {
	n, err := p.source.Read(buf)
	if n > 0 && p.recording {
		p.captured.Write(buf[:n])
	}
	return n, err
}

// lazyGzipReader defers gzip header parsing until the first Read so logger
// startup is not blocked waiting for body bytes. If the stream is empty it
// returns EOF cleanly; if the header is invalid it replays the captured prefix
// followed by the remaining raw bytes without losing data.
type lazyGzipReader struct {
	source io.Reader
	reader io.Reader
	closer io.Closer
}

func (l *lazyGzipReader) Read(p []byte) (int, error) {
	if l.reader == nil {
		capReader := &prefixCaptureReader{source: l.source, recording: true}
		gr, err := gzip.NewReader(capReader)
		capReader.recording = false
		switch {
		case err == nil:
			capReader.captured.Reset()
			l.reader = gr
			l.closer = gr
		case errors.Is(err, io.EOF) && capReader.captured.Len() == 0:
			l.reader = bytes.NewReader(nil)
			return 0, io.EOF
		default:
			l.reader = io.MultiReader(bytes.NewReader(capReader.captured.Bytes()), l.source)
		}
	}
	return l.reader.Read(p)
}

func (l *lazyGzipReader) Close() error {
	if l.closer != nil {
		return l.closer.Close()
	}
	return nil
}

// lazyDeflateReader handles HTTP Content-Encoding: deflate (RFC 9110 zlib
// wrapper) and falls back to raw RFC 1951 deflate for non-compliant peers.
type lazyDeflateReader struct {
	source io.Reader
	reader io.Reader
	closer io.Closer
}

func (l *lazyDeflateReader) Read(p []byte) (int, error) {
	if l.reader == nil {
		capReader := &prefixCaptureReader{source: l.source, recording: true}
		zr, err := zlib.NewReader(capReader)
		capReader.recording = false
		switch {
		case err == nil:
			capReader.captured.Reset()
			l.reader = zr
			l.closer = zr
		case errors.Is(err, io.EOF) && capReader.captured.Len() == 0:
			l.reader = bytes.NewReader(nil)
			return 0, io.EOF
		default:
			fr := flate.NewReader(io.MultiReader(bytes.NewReader(capReader.captured.Bytes()), l.source))
			l.reader = fr
			l.closer = fr
		}
	}
	return l.reader.Read(p)
}

func (l *lazyDeflateReader) Close() error {
	if l.closer != nil {
		return l.closer.Close()
	}
	return nil
}

type multiReadCloser struct {
	io.Reader
	closers []io.Closer
}

func (m *multiReadCloser) Close() error {
	var err error
	for i := len(m.closers) - 1; i >= 0; i-- {
		err = errors.Join(err, m.closers[i].Close())
	}
	return err
}

// decompressReader lazily decodes a logged body and caps the decoded output.
// Identity-only bodies pass through without a limit.
func decompressReader(r io.Reader, encoding string) (io.ReadCloser, error) {
	encodings, err := parseContentEncodings(encoding)
	if err != nil {
		return nil, err
	}
	if len(encodings) == 0 {
		return io.NopCloser(r), nil
	}

	current := r
	var closers []io.Closer
	for i := len(encodings) - 1; i >= 0; i-- {
		switch encodings[i] {
		case "gzip", "x-gzip":
			gr := &lazyGzipReader{source: current}
			current = gr
			closers = append(closers, gr)
		case "deflate":
			dr := &lazyDeflateReader{source: current}
			current = dr
			closers = append(closers, dr)
		case "br":
			current = brotli.NewReader(current)
		}
	}
	return &multiReadCloser{
		Reader:  newCappedDecompressedReader(current, r, maxLoggedDecompressedBytes),
		closers: closers,
	}, nil
}

// maxLoggedDecompressedBytes bounds how much of one decompressed body is
// logged. Decompression only feeds the log, never forwarding, but a small
// compressed body can expand without limit (a decompression bomb, made worse
// by stacked encodings such as "gzip, gzip") and fill the log's disk.
const maxLoggedDecompressedBytes = 64 << 20

// cappedDecompressedReader yields at most limit decompressed bytes. Past
// them, it stops decompressing, drains the compressed source so the tee that
// feeds it never stalls forwarding, and ends with a truncation notice.
type cappedDecompressedReader struct {
	decompressed io.Reader
	source       io.Reader
	limit        int64
	remaining    int64
	tail         *strings.Reader
	tailErr      error
}

func newCappedDecompressedReader(decompressed, source io.Reader, limit int64) *cappedDecompressedReader {
	return &cappedDecompressedReader{decompressed: decompressed, source: source, limit: limit, remaining: limit}
}

func (c *cappedDecompressedReader) Read(p []byte) (int, error) {
	if c.tail != nil {
		if c.tail.Len() == 0 && c.tailErr != nil {
			return 0, c.tailErr
		}
		return c.tail.Read(p)
	}
	if c.remaining > 0 {
		if int64(len(p)) > c.remaining {
			p = p[:c.remaining]
		}
		n, err := c.decompressed.Read(p)
		c.remaining -= int64(n)
		return n, err
	}
	// The cap is reached: end here if the body ends here too.
	var probe [1]byte
	for {
		n, err := c.decompressed.Read(probe[:])
		if n > 0 {
			if err != io.EOF {
				c.tailErr = err
			}
			break
		}
		if err != nil {
			return 0, err
		}
	}
	// Report an interrupted capture after the logger has written the notice.
	_, drainErr := io.Copy(io.Discard, c.source)
	c.tailErr = errors.Join(c.tailErr, drainErr)
	c.tail = strings.NewReader(fmt.Sprintf("\r\n[logging-proxy: decompressed body truncated at %d bytes]\r\n", c.limit))
	return c.tail.Read(p)
}

func logDecompressedRequest(logger Logger, metadata RequestMetadata, timestamp time.Time, method, target, proto string, headers http.Header, contentEncoding string, body io.ReadCloser) {
	defer body.Close()

	var bodyReader io.Reader = body
	var decompressErr error
	stripEncoding := true
	if contentEncoding != "" {
		decompressed, err := decompressReader(body, contentEncoding)
		if err != nil {
			decompressErr = err
			stripEncoding = false
		} else {
			defer decompressed.Close()
			bodyReader = decompressed
		}
	}

	var headerBuf bytes.Buffer
	fmt.Fprintf(&headerBuf, "%s %s %s\r\n", method, target, proto)
	for name, values := range headers {
		if shouldSkipLoggedRequestHeader(name, stripEncoding) {
			continue
		}
		for _, value := range values {
			fmt.Fprintf(&headerBuf, "%s: %s\r\n", name, value)
		}
	}
	if decompressErr != nil {
		fmt.Fprintf(&headerBuf, "X-Decompression-Error: %v\r\n", decompressErr)
	}
	headerBuf.WriteString("\r\n")

	logger.LogRequest(metadata, timestamp, &readCloser{
		Reader: io.MultiReader(&headerBuf, bodyReader),
		Closer: io.NopCloser(nil),
	})
}

func logDecompressedResponse(logger Logger, metadata RequestMetadata, timestamp time.Time, proto, status string, headers http.Header, contentEncoding string, body io.ReadCloser) {
	defer body.Close()

	var bodyReader io.Reader = body
	var decompressErr error
	stripEncoding := true
	if contentEncoding != "" {
		decompressed, err := decompressReader(body, contentEncoding)
		if err != nil {
			decompressErr = err
			stripEncoding = false
		} else {
			defer decompressed.Close()
			bodyReader = decompressed
		}
	}

	var headerBuf bytes.Buffer
	fmt.Fprintf(&headerBuf, "%s %s\r\n", proto, status)
	for name, values := range headers {
		if stripEncoding && strings.EqualFold(name, "Content-Encoding") {
			continue
		}
		for _, value := range values {
			fmt.Fprintf(&headerBuf, "%s: %s\r\n", name, value)
		}
	}
	if decompressErr != nil {
		fmt.Fprintf(&headerBuf, "X-Decompression-Error: %v\r\n", decompressErr)
	}
	headerBuf.WriteString("\r\n")

	logger.LogResponse(metadata, timestamp, &readCloser{
		Reader: io.MultiReader(&headerBuf, bodyReader),
		Closer: io.NopCloser(nil),
	})
}

func (s *ProxyServer) handleRequest(w http.ResponseWriter, request *http.Request, destinationURL url.URL, basePath string, logger Logger, authorization *RouteAuthorization) {
	// Construct the target URL before deciding whether stream capture is needed.
	path := request.PathValue("path")
	if len(path) > 0 {
		joined := destinationURL.JoinPath(path)
		// The wildcard value is decoded, and JoinPath resolves "..": an
		// encoded "%2e%2e/" would otherwise climb out of the destination.
		if !pathWithin(joined.Path, basePath) {
			http.Error(w, "Bad Request", http.StatusBadRequest)
			return
		}
		destinationURL = *joined
	}
	if len(request.URL.RawQuery) > 0 {
		destinationURL.RawQuery = request.URL.RawQuery
	}
	if isWebSocketUpgrade(request.Header) {
		s.handleWebSocket(w, request, destinationURL, logger, authorization)
		return
	}

	if !loggerCaptureEnabled(logger) {
		s.handleRequestWithoutLogging(w, request, destinationURL, authorization)
		return
	}

	requestTime := time.Now()

	// Construct the full source URL (incoming request).
	scheme := "http"
	if request.TLS != nil {
		scheme = "https"
	}
	sourceURL := fmt.Sprintf("%s://%s%s", scheme, request.Host, request.URL.String())

	// Capture request Content-Encoding before modifying the request.
	requestContentEncoding := request.Header.Get("Content-Encoding")

	// Create request metadata.
	metadata := RequestMetadata{
		ID:                     uuid.New().String(),
		Pattern:                request.Pattern,
		Method:                 request.Method,
		SourceURL:              sourceURL,
		DestinationURL:         destinationURL.String(),
		RequestStartedAt:       requestTime,
		RequestContentEncoding: requestContentEncoding,
	}

	outReq := cloneRequestForProxy(request, destinationURL, authorization, false)

	// Split request body stream for logging (best-effort so logger failure cannot abort forwarding).
	requestLogReader, requestLogWriter := io.Pipe()
	sourceBody := request.Body
	if sourceBody == nil {
		sourceBody = http.NoBody
	}
	requestBody := readCloser{
		Reader: &bestEffortTeeReader{source: sourceBody, writer: requestLogWriter},
		Closer: sourceBody,
	}
	defer requestBody.Close()
	outReq.Body = requestBody

	// Snapshot outgoing request values before the client transport runs.
	requestMetadata := metadata
	requestMethod := outReq.Method
	requestProtocol := outReq.Proto
	requestHeaders := outReq.Header.Clone()

	go logDecompressedRequest(logger, requestMetadata, requestTime, requestMethod, destinationURL.String(), requestProtocol, requestHeaders, requestContentEncoding, requestLogReader)

	// Execute the proxy request synchronously.
	response, err := s.client.Do(outReq)
	if err != nil {
		_ = requestLogWriter.CloseWithError(err)
		http.Error(w, fmt.Sprintf("[%s] proxy request failed: %v", metadata.ID, err), http.StatusBadGateway)
		return
	}
	_ = requestLogWriter.Close()
	defer response.Body.Close()

	// Capture response timestamp and Content-Encoding.
	responseTime := time.Now()
	responseHeaders := response.Header.Clone()
	responseContentEncoding := responseHeaders.Get("Content-Encoding")

	// Update metadata with upstream response status and header latency.
	metadata.UpstreamResponseAt = &responseTime
	metadata.UpstreamHeaderDurationMS = responseTime.Sub(requestTime).Milliseconds()
	metadata.ResponseStatus = response.Status
	metadata.ResponseStatusCode = response.StatusCode
	metadata.ResponseContentEncoding = responseContentEncoding

	// Send response headers as quickly as possible.
	copyNonHopByHopHeaders(w.Header(), response.Header)
	w.WriteHeader(response.StatusCode)

	// Split response stream for logging (best-effort so logger failure cannot abort forwarding).
	responseLogReader, responseLogWriter := io.Pipe()
	responseBody := &bestEffortTeeReader{source: response.Body, writer: responseLogWriter}

	responseProto := response.Proto
	responseStatus := response.Status
	go logDecompressedResponse(logger, metadata, responseTime, responseProto, responseStatus, responseHeaders, responseContentEncoding, responseLogReader)

	// Headers and body chunks must reach the client without waiting for the
	// response to finish. A failed copy/flush also marks the capture incomplete.
	_, copyErr := copyProxyResponse(w, responseBody)
	_ = responseLogWriter.CloseWithError(copyErr)
}

func (s *ProxyServer) handleRequestWithoutLogging(w http.ResponseWriter, request *http.Request, destinationURL url.URL, authorization *RouteAuthorization) {
	outReq := cloneRequestForProxy(request, destinationURL, authorization, false)

	response, err := s.client.Do(outReq)
	if err != nil {
		http.Error(w, fmt.Sprintf("proxy request failed: %v", err), http.StatusBadGateway)
		return
	}
	defer response.Body.Close()

	copyNonHopByHopHeaders(w.Header(), response.Header)
	w.WriteHeader(response.StatusCode)
	_, _ = copyProxyResponse(w, response.Body)
}
