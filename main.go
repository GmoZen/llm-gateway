// Listens locally, forwards every /v1/ request to one upstream LLM API
// (Anthropic for now), and logs each request. Standard library only.
package main

import (
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"time"
)

func main() {
	listenAddr := envOrDefault("LISTEN_ADDR", "localhost:8080")
	upstreamURL := envOrDefault("UPSTREAM_URL", "https://api.anthropic.com")

	upstreamParsedURL, err := url.Parse(upstreamURL)
	if err != nil {
		log.Fatalf("invalid UPSTREAM_URL %q: %v", upstreamURL, err)
	}

	// ReverseProxy does the actual forwarding. Rewrite runs once per request;
	// SetURL points it at the upstream (scheme, host, and Host header).
	proxy := &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			req.SetURL(upstreamParsedURL)
		},
	}

	mux := http.NewServeMux()
	mux.Handle("/v1/", logRequests(proxy))

	log.Printf("gateway listening on %s, forwarding /v1/ to %s", listenAddr, upstreamParsedURL)
	log.Fatal(http.ListenAndServe(listenAddr, mux))
}

// logRequests wraps a handler and logs method, path, status, and duration.
func logRequests(nextHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: writer, status: http.StatusOK}
		nextHandler.ServeHTTP(rec, request)
		log.Printf("%s %s -> %d (%s)", request.Method, request.URL.Path, rec.status, time.Since(start).Round(time.Millisecond))
	})
}

// statusRecorder captures the status code the proxy writes, so we can log it.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// Unwrap lets the proxy reach the original ResponseWriter, e.g. to flush
// streamed responses immediately.
func (s *statusRecorder) Unwrap() http.ResponseWriter {
	return s.ResponseWriter
}

func envOrDefault(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}
