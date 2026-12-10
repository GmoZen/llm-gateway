package main

// Prometheus metrics for what only the gateway knows: which API key and model
// each request was for, and how many tokens it used. Envoy already exports
// traffic metrics (latency, retries, upstream errors) on its admin port.

import (
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
)

type metrics struct {
	requests *prometheus.CounterVec
	tokens   *prometheus.CounterVec
}

func newMetrics(registry prometheus.Registerer) *metrics {
	m := &metrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llm_gateway_requests_total",
			Help: "Requests seen by the gateway, by API key, model and response status.",
		}, []string{"key", "model", "status"}),
		tokens: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "llm_gateway_tokens_total",
			Help: "Tokens used, by API key, model and type (input or output).",
		}, []string{"key", "model", "type"}),
	}
	registry.MustRegister(m.requests, m.tokens)
	return m
}

// record counts one finished request.
func (m *metrics) record(state *requestState) {
	key, model := dashIfEmpty(state.apiKeyID), dashIfEmpty(state.model)

	status := "none" // the request ended before any response, e.g. the client left
	if state.status != 0 {
		status = strconv.Itoa(state.status)
	}
	m.requests.WithLabelValues(key, model, status).Inc()

	if state.usageKnown {
		m.tokens.WithLabelValues(key, model, "input").Add(float64(state.used.InputTokens))
		m.tokens.WithLabelValues(key, model, "output").Add(float64(state.used.OutputTokens))
	}
}
