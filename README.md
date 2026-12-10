# llm-gateway

An LLM gateway built on Envoy. Envoy handles the traffic, and a Go service
plugged into Envoy's ext_proc filter decides what happens to each request.

Envoy listens on port 8080 and forwards requests under /v1/ to a list of
providers in failover order: first a local mock provider on port 9000, then
the Anthropic API. Envoy handles routing, retries and failover, and TLS to the
providers (see envoy/envoy.yaml).

For every request, Envoy also calls the Go ext_proc service on port 50051. It
requires an x-api-key header, rate limits each key by the number of tokens it
uses, and reads the model and token usage from the request and response (see
main.go, extproc.go and ratelimit.go). It also exports metrics for Prometheus
(metrics.go).

The mock provider in cmd/mockprovider is a fake version of the Messages API,
so you can test locally without an API key.

## Running it

You need Go and Envoy installed (brew install go envoy). Start each of these in
its own terminal:

    go run .                     # ext_proc service
    go run ./cmd/mockprovider    # mock provider (optional)
    envoy -c envoy/envoy.yaml    # Envoy

Then send a request:

    curl localhost:8080/v1/messages \
      -H "x-api-key: $ANTHROPIC_API_KEY" \
      -H "anthropic-version: 2023-06-01" \
      -H "content-type: application/json" \
      -d '{"model":"claude-haiku-5-5","max_tokens":64,"messages":[{"role":"user","content":"hello"}]}'

If the mock is running, it answers, and any x-api-key value works. If it isn't,
Envoy fails over to the real Anthropic API, which needs a real key.

## Things to try

- Rate limiting: start the ext_proc service with TOKENS_PER_MINUTE=30 and send
  two requests. The second one gets a 429 with a retry-after header.
- Failover on errors: start the mock with FAIL_STATUS=503. Envoy retries the
  request on Anthropic, and its access log shows attempts=2.
- Failover on connection failure: stop the mock.
- Streaming: add "stream": true to the request body and use curl -N. The reply
  arrives word by word, and its tokens still count against the key's budget.
- Envoy's admin page is at http://localhost:9901 (stats, clusters, config).

The ext_proc service reads three settings from the environment:
TOKENS_PER_MINUTE (default 20000), LISTEN_ADDR (default 127.0.0.1:50051) and
METRICS_ADDR (default 127.0.0.1:9100).

## Metrics

Both parts of the gateway export metrics in Prometheus format.

The ext_proc service, at http://localhost:9100/metrics, counts what only it
knows, per API key and model:

    llm_gateway_requests_total{key, model, status}
    llm_gateway_tokens_total{key, model, type}    type is input or output

The key label is a short fingerprint of the API key, not the key itself.
Requests rejected before the key or model is known have "-" for that label.
Requests that ended before any response, such as when the client disconnected
early, have status "none".

Envoy, at http://localhost:9901/stats/prometheus, covers the traffic itself.
Some useful ones:

    envoy_cluster_upstream_rq_time{envoy_cluster_name="providers"}
        time to get a response from a provider (histogram, in ms)
    envoy_cluster_upstream_rq_retry{envoy_cluster_name="providers"}
        failovers to the next provider
    envoy_cluster_upstream_rq_total{envoy_cluster_name="provider_mock"}
        requests sent to each provider
    envoy_http_downstream_rq_time{envoy_http_conn_manager_prefix="gateway"}
        total request time as the client sees it (histogram, in ms)

Envoy updates its histograms every 5 seconds, so they lag a little.

To collect them over time and query them, run Prometheus (brew install
prometheus) in another terminal:

    prometheus --config.file=prometheus/prometheus.yml --storage.tsdb.path=prometheus/data

Then open http://localhost:9090 and try these queries:

    sum by (key, model) (llm_gateway_tokens_total)
        tokens used so far, per key and model
    sum by (key) (rate(llm_gateway_tokens_total[5m])) * 60
        tokens per minute, per key
    sum by (status) (rate(llm_gateway_requests_total[5m]))
        requests per second, by status (watch for 429s)
    histogram_quantile(0.95, sum by (le) (rate(envoy_cluster_upstream_rq_time_bucket{envoy_cluster_name="providers"}[5m])))
        95th percentile provider latency, in ms

## Tests

    go test ./...

The ext_proc tests act as Envoy over gRPC, so Envoy doesn't need to be running.

## Features to be implemented soon

- Rate-limit budgets are kept in memory, so they reset on restart and aren't
  shared between instances.
- Every provider must speak the Anthropic Messages API.
