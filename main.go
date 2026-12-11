// The LLM gateway's "brain": an Envoy External Processing (ext_proc) service.
//
// Envoy (envoy/envoy.yaml) accepts client traffic, routes it to LLM providers,
// and fails over between them. For every HTTP request it also opens a gRPC
// stream to this service and sends us each phase of the request, waiting for
// our answer before it continues. We use those phases to:
//
//   - request headers:  require x-api-key and check the key's token budget
//   - request body:     read the model
//   - response headers: read the status and choose how to receive the body:
//     whole (JSON), chunk by chunk (streamed), or not at all (errors)
//   - response body:    read token usage and charge it to the key
//
// It also serves Prometheus metrics (requests and tokens per key and model)
// over HTTP at /metrics.
package main

import (
	"log"
	"net"
	"net/http"
	"os"
	"strconv"

	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"
)

func main() {
	// Must match the ext_proc cluster address in envoy/envoy.yaml.
	listenAddr := envOrDefault("LISTEN_ADDR", "127.0.0.1:50051")
	metricsAddr := envOrDefault("METRICS_ADDR", "127.0.0.1:9100")

	tokensPerMinute, err := strconv.Atoi(envOrDefault("TOKENS_PER_MINUTE", "20000"))
	if err != nil || tokensPerMinute <= 0 {
		log.Fatal("TOKENS_PER_MINUTE must be a positive integer")
	}

	listener, err := net.Listen("tcp", listenAddr)
	if err != nil {
		log.Fatalf("listen on %s: %v", listenAddr, err)
	}

	// Our own registry, so /metrics shows only the gateway's metrics.
	registry := prometheus.NewRegistry()
	gatewayMetrics := newMetrics(registry)
	go func() {
		http.Handle("/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
		log.Printf("metrics at http://%s/metrics", metricsAddr)
		log.Fatal(http.ListenAndServe(metricsAddr, nil))
	}()

	grpcServer := grpc.NewServer()
	extprocv3.RegisterExternalProcessorServer(grpcServer, newExtProcServer(newTokenLimiter(tokensPerMinute), gatewayMetrics))

	log.Printf("ext_proc service listening on %s", listenAddr)
	log.Printf("token limit: %d tokens/minute per API key", tokensPerMinute)
	log.Fatal(grpcServer.Serve(listener))
}

func envOrDefault(key, defaultValue string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return defaultValue
}
