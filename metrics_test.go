package main

import (
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestRecordsMetrics(t *testing.T) {
	client, metrics := startExtProcWithMetrics(t, 1000)

	fullRequest(t, client, "key-a", `{"input_tokens":12,"output_tokens":34}`)
	rejected := newRequest(t, client)
	rejected.requestHeaders() // no x-api-key: rejected with 401
	rejected.stream.CloseSend()

	// Each request is recorded when its stream closes, in the background.
	deadline := time.Now().Add(2 * time.Second)
	for testutil.CollectAndCount(metrics.requests) < 2 {
		if time.Now().After(deadline) {
			t.Fatal("requests were never recorded")
		}
		time.Sleep(10 * time.Millisecond)
	}

	key := keyID("key-a")
	checks := []struct {
		name string
		got  float64
		want float64
	}{
		{"successful request", testutil.ToFloat64(metrics.requests.WithLabelValues(key, "test-model", "200")), 1},
		{"rejected request", testutil.ToFloat64(metrics.requests.WithLabelValues("-", "-", "401")), 1},
		{"input tokens", testutil.ToFloat64(metrics.tokens.WithLabelValues(key, "test-model", "input")), 12},
		{"output tokens", testutil.ToFloat64(metrics.tokens.WithLabelValues(key, "test-model", "output")), 34},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, c.got, c.want)
		}
	}
}
