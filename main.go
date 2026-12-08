// Listens locally and forwards every /v1/ request to an upstream LLM provider
// that speaks the Anthropic Messages API. Along the way it reads the model and
// token usage, rate limits each API key by tokens, and fails over between
// providers. Standard library only.
//
// Each request passes through this chain (like an Envoy HTTP filter chain):
//
//	logRequests -> rateLimit -> inspectRequest -> proxy (failoverTransport)
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httputil"
	"os"
	"strconv"
	"strings"
)

type config struct {
	listenAddr      string
	providers       []provider // tried in this order
	tokensPerMinute int        // token budget per API key
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}

	var names []string
	for _, p := range cfg.providers {
		names = append(names, fmt.Sprintf("%s (%s)", p.name, p.url))
	}
	log.Printf("gateway listening on %s", cfg.listenAddr)
	log.Printf("providers, in failover order: %s", strings.Join(names, ", "))
	log.Printf("token limit: %d tokens/minute per API key", cfg.tokensPerMinute)

	log.Fatal(http.ListenAndServe(cfg.listenAddr, newGateway(cfg)))
}

func loadConfig() (config, error) {
	providers, err := parseProviders(envOrDefault("PROVIDERS", "anthropic=https://api.anthropic.com"))
	if err != nil {
		return config{}, fmt.Errorf("PROVIDERS: %w", err)
	}

	tokensPerMinute, err := strconv.Atoi(envOrDefault("TOKENS_PER_MINUTE", "20000"))
	if err != nil || tokensPerMinute <= 0 {
		return config{}, fmt.Errorf("TOKENS_PER_MINUTE must be a positive integer")
	}

	return config{
		listenAddr:      envOrDefault("LISTEN_ADDR", "localhost:8080"),
		providers:       providers,
		tokensPerMinute: tokensPerMinute,
	}, nil
}

// newGateway wires up the handler chain. Tests call it directly.
func newGateway(cfg config) http.Handler {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(req *httputil.ProxyRequest) {
			// Choosing the provider happens in failoverTransport. Here we only
			// drop Accept-Encoding so responses reach us uncompressed and we
			// can read token usage. (Go's transport still uses gzip on the
			// wire and decompresses it for us.)
			req.Out.Header.Del("Accept-Encoding")
		},
		Transport:      newFailoverTransport(cfg.providers),
		ModifyResponse: recordUsage,
		ErrorHandler: func(writer http.ResponseWriter, request *http.Request, err error) {
			log.Printf("proxy error: %v", err)
			writeAPIError(writer, http.StatusBadGateway, "api_error", "no provider could serve the request")
		},
	}

	limiter := newTokenLimiter(cfg.tokensPerMinute)

	mux := http.NewServeMux()
	mux.Handle("/v1/", logRequests(rateLimit(limiter, inspectRequest(proxy))))
	return mux
}

// writeAPIError replies with an error in the same JSON shape Anthropic uses,
// so clients and SDKs handle gateway errors the same way as provider errors.
func writeAPIError(writer http.ResponseWriter, status int, errorType, message string) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": errorType, "message": message},
	})
}

func envOrDefault(key, defaultVal string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultVal
}
