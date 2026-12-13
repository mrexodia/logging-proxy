package loggingproxy

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// trackingReader records how much of it was read and whether it reached EOF.
type trackingReader struct {
	r    io.Reader
	read int
	eof  bool
}

func (t *trackingReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	t.read += n
	if err == io.EOF {
		t.eof = true
	}
	return n, err
}

const truncationNotice = "[logging-proxy: decompressed body truncated at"

func TestCappedDecompressedReaderExactlyAtLimitHasNoNotice(t *testing.T) {
	source := &trackingReader{r: strings.NewReader("compressed")}
	got, err := io.ReadAll(newCappedDecompressedReader(strings.NewReader("abcde"), source, 5))
	if err != nil || string(got) != "abcde" {
		t.Fatalf("got %q, %v; want the whole body without a notice", got, err)
	}
}

func TestCappedDecompressedReaderTruncatesAndDrainsTheSource(t *testing.T) {
	source := &trackingReader{r: strings.NewReader(strings.Repeat("c", 100000))}
	got, err := io.ReadAll(newCappedDecompressedReader(strings.NewReader("abcdef"), source, 5))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(got), "abcde\r\n"+truncationNotice+" 5 bytes]") || strings.Contains(string(got), "f") {
		t.Errorf("got %q; want the first 5 bytes then the notice", got)
	}
	if !source.eof || source.read != 100000 {
		t.Errorf("compressed source not drained: read %d, eof %v", source.read, source.eof)
	}
}

func TestCappedDecompressedReaderPassesErrorsBelowTheLimit(t *testing.T) {
	broken := io.MultiReader(strings.NewReader("ab"), iotestErrReader{errors.New("bad gzip")})
	_, err := io.ReadAll(newCappedDecompressedReader(broken, strings.NewReader(""), 100))
	if err == nil || err.Error() != "bad gzip" {
		t.Errorf("err = %v, want the decompression error", err)
	}
	// An error right at the limit is still an error, not a truncation.
	broken = io.MultiReader(strings.NewReader("abc"), iotestErrReader{errors.New("bad gzip")})
	got, err := io.ReadAll(newCappedDecompressedReader(broken, strings.NewReader(""), 3))
	if err == nil || strings.Contains(string(got), truncationNotice) {
		t.Errorf("got %q, %v; want the error and no notice", got, err)
	}
}

func TestTruncatedCaptureReportsDrainError(t *testing.T) {
	dir := t.TempDir()
	logger, err := NewFileLogger(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	interrupted := errors.New("copy interrupted")
	source := io.MultiReader(strings.NewReader("remaining"), iotestErrReader{interrupted})
	body := newCappedDecompressedReader(strings.NewReader("abcdef"), source, 5)
	logger.LogResponse(RequestMetadata{ID: "test"}, time.Now(), io.NopCloser(body))

	_, events := waitForFileLogEvents(t, dir, 2)
	last := events[1]
	if last.Completed || last.Error != interrupted.Error() {
		t.Errorf("interrupted capture: completed=%v, error=%q", last.Completed, last.Error)
	}
	if want := int64(len("abcde\r\n" + truncationNotice + " 5 bytes]\r\n")); last.BytesWritten != want {
		t.Errorf("wrote %d bytes, want %d including the truncation notice", last.BytesWritten, want)
	}
}

type logSizeCounter struct{ request, response int64 }

func (l *logSizeCounter) LogRequest(_ RequestMetadata, _ time.Time, stream io.ReadCloser) {
	defer stream.Close()
	l.request, _ = io.Copy(io.Discard, stream)
}

func (l *logSizeCounter) LogResponse(_ RequestMetadata, _ time.Time, stream io.ReadCloser) {
	defer stream.Close()
	l.response, _ = io.Copy(io.Discard, stream)
}

func TestIdentityBodiesAreLoggedInFull(t *testing.T) {
	const size = maxLoggedDecompressedBytes + 1024
	body := func() io.ReadCloser { return io.NopCloser(io.LimitReader(zeroReader{}, size)) }
	for _, encoding := range []string{"identity", "Identity, identity"} {
		logger := &logSizeCounter{}
		headers := http.Header{"Content-Encoding": {encoding}}
		logDecompressedRequest(logger, RequestMetadata{}, time.Now(), "POST", "/", "HTTP/1.1", headers, encoding, body())
		logDecompressedResponse(logger, RequestMetadata{}, time.Now(), "HTTP/1.1", "200 OK", headers, encoding, body())
		if logger.request != size+int64(len("POST / HTTP/1.1\r\n\r\n")) || logger.response != size+int64(len("HTTP/1.1 200 OK\r\n\r\n")) {
			t.Errorf("%q: expected %d body bytes plus headers, got request=%d response=%d", encoding, size, logger.request, logger.response)
		}
	}
}

type iotestErrReader struct{ err error }

func (r iotestErrReader) Read([]byte) (int, error) { return 0, r.err }

// gzipBomb compresses size zero bytes with gzip, layers times.
func gzipBomb(t *testing.T, size int64, layers int) []byte {
	t.Helper()
	var data []byte
	{
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		if _, err := io.CopyN(zw, zeroReader{}, size); err != nil {
			t.Fatal(err)
		}
		zw.Close()
		data = buf.Bytes()
	}
	for i := 1; i < layers; i++ {
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestCompression)
		zw.Write(data)
		zw.Close()
		data = buf.Bytes()
	}
	return data
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func TestDecompressionBombIsNotLoggedWhole(t *testing.T) {
	const expanded = maxLoggedDecompressedBytes + 32<<20
	cases := []struct {
		name     string
		encoding string
		body     []byte
	}{
		{"gzip", "gzip", gzipBomb(t, expanded, 1)},
		{"gzip, gzip", "gzip, gzip", gzipBomb(t, expanded, 2)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Logf("%d compressed bytes expand to %d", len(c.body), expanded)
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n, _ := io.Copy(io.Discard, r.Body)
				// Answer with the same bomb, to cover the response side.
				w.Header().Set("Content-Encoding", c.encoding)
				w.Header().Set("X-Received", strconv.FormatInt(n, 10))
				w.Write(c.body)
			}))
			defer backend.Close()

			logger := newTestLogger()
			proxy := NewProxyServer("")
			if err := proxy.AddRoute("/api/", backend.URL+"/", logger); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(proxy)
			defer server.Close()

			req, _ := http.NewRequest("POST", server.URL+"/api/upload", bytes.NewReader(c.body))
			req.Header.Set("Content-Encoding", c.encoding)
			transport := &http.Transport{DisableCompression: true}
			resp, err := (&http.Client{Transport: transport}).Do(req)
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			logger.wait(t)

			// Forwarding is untouched: every compressed byte both ways.
			if resp.Header.Get("X-Received") != strconv.Itoa(len(c.body)) {
				t.Errorf("backend received %s bytes, want %d", resp.Header.Get("X-Received"), len(c.body))
			}
			if !bytes.Equal(got, c.body) {
				t.Errorf("client received %d bytes, want the %d compressed bytes", len(got), len(c.body))
			}

			for name, logs := range map[string][]capturedLog{"request": logger.requests, "response": logger.responses} {
				if len(logs) != 1 {
					t.Fatalf("%s logs: %d", name, len(logs))
				}
				content := logs[0].content
				if len(content) > maxLoggedDecompressedBytes+4096 {
					t.Errorf("%s log is %d bytes: the decompressed body was not capped", name, len(content))
				}
				if !strings.HasSuffix(content, fmt.Sprintf("%s %d bytes]\r\n", truncationNotice, maxLoggedDecompressedBytes)) {
					t.Errorf("%s log does not end with the truncation notice: ...%q", name, content[max(0, len(content)-120):])
				}
			}
		})
	}
}

func TestCompressedBodyUnderTheLimitIsLoggedWhole(t *testing.T) {
	original := strings.Repeat("hello world ", 1000)
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	zw.Write([]byte(original))
	zw.Close()

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
	}))
	defer backend.Close()
	logger := newTestLogger()
	proxy := NewProxyServer("")
	if err := proxy.AddRoute("/api/", backend.URL+"/", logger); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(proxy)
	defer server.Close()

	req, _ := http.NewRequest("POST", server.URL+"/api/x", &buf)
	req.Header.Set("Content-Encoding", "gzip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()
	logger.wait(t)
	content := logger.requests[0].content
	if !strings.HasSuffix(content, "\r\n\r\n"+original) || strings.Contains(content, truncationNotice) {
		t.Errorf("small body not logged whole and unchanged: ...%q", content[max(0, len(content)-80):])
	}
}
