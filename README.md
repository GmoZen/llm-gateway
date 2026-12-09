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
main.go, extproc.go and ratelimit.go).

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

The ext_proc service reads two settings from the environment:
TOKENS_PER_MINUTE (default 20000) and LISTEN_ADDR (default 127.0.0.1:50051).

## Tests

    go test ./...

The ext_proc tests act as Envoy over gRPC, so Envoy doesn't need to be running.

## Features to be implemented soon

- Rate-limit budgets are kept in memory, so they reset on restart and aren't
  shared between instances.
- Every provider must speak the Anthropic Messages API.
