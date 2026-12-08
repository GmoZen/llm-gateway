package main

// End-to-end tests: requests go through the whole gateway to fake providers
// running in-process (httptest servers), so no API key or network is needed.

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

const testRequestBody = `{"model":"test-model","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`

// startProvider runs handler as a fake provider for the length of the test.
func startProvider(t *testing.T, name string, handler http.HandlerFunc) provider {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	serverURL, _ := url.Parse(server.URL)
	return provider{name: name, url: serverURL}
}

// fakeProvider answers every request with the given status and token usage,
// and counts how many requests it received.
func fakeProvider(t *testing.T, name string, status, inputTokens, outputTokens int) (provider, *atomic.Int32) {
	t.Helper()
	hits := &atomic.Int32{}
	p := startProvider(t, name, func(writer http.ResponseWriter, request *http.Request) {
		hits.Add(1)
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(status)
		fmt.Fprintf(writer, `{"id":"msg_from_%s","usage":{"input_tokens":%d,"output_tokens":%d}}`,
			name, inputTokens, outputTokens)
	})
	return p, hits
}

func newTestGateway(tokensPerMinute int, providers ...provider) http.Handler {
	return newGateway(config{providers: providers, tokensPerMinute: tokensPerMinute})
}

// send makes one Messages API call through the gateway.
func send(gateway http.Handler, apiKey string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(testRequestBody))
	request.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		request.Header.Set("x-api-key", apiKey)
	}
	recorder := httptest.NewRecorder()
	gateway.ServeHTTP(recorder, request)
	return recorder
}

func TestForwardsRequestToProvider(t *testing.T) {
	p := startProvider(t, "only", func(writer http.ResponseWriter, request *http.Request) {
		body, _ := io.ReadAll(request.Body)
		if request.URL.Path != "/v1/messages" {
			t.Errorf("provider got path %q, want /v1/messages", request.URL.Path)
		}
		if got := request.Header.Get("x-api-key"); got != "key-1" {
			t.Errorf("provider got x-api-key %q, want key-1", got)
		}
		if string(body) != testRequestBody {
			t.Errorf("provider got body %q, want %q", body, testRequestBody)
		}
		writer.Header().Set("Content-Type", "application/json")
		fmt.Fprint(writer, `{"id":"msg_1","usage":{"input_tokens":3,"output_tokens":5}}`)
	})

	response := send(newTestGateway(1000, p), "key-1")

	if response.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.Code)
	}
	if !strings.Contains(response.Body.String(), "msg_1") {
		t.Errorf("client got body %q, want the provider's response", response.Body.String())
	}
}

func TestRejectsMissingAPIKey(t *testing.T) {
	p, hits := fakeProvider(t, "only", http.StatusOK, 1, 1)

	response := send(newTestGateway(1000, p), "")

	if response.Code != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", response.Code)
	}
	if hits.Load() != 0 {
		t.Errorf("provider was called; requests without a key should stop at the gateway")
	}
}

func TestFailsOverOnRetryableStatus(t *testing.T) {
	for _, status := range []int{429, 500, 503, 529} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			primary, primaryHits := fakeProvider(t, "primary", status, 0, 0)
			backup, backupHits := fakeProvider(t, "backup", http.StatusOK, 1, 1)

			response := send(newTestGateway(1000, primary, backup), "key-1")

			if response.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200 from the backup", response.Code)
			}
			if !strings.Contains(response.Body.String(), "msg_from_backup") {
				t.Errorf("body = %q, want the backup's response", response.Body.String())
			}
			if primaryHits.Load() != 1 || backupHits.Load() != 1 {
				t.Errorf("hits: primary=%d backup=%d, want 1 each", primaryHits.Load(), backupHits.Load())
			}
		})
	}
}

func TestFailsOverWhenProviderUnreachable(t *testing.T) {
	// Start and immediately stop a server: its address now refuses connections.
	deadServer := httptest.NewServer(nil)
	deadURL, _ := url.Parse(deadServer.URL)
	deadServer.Close()
	dead := provider{name: "dead", url: deadURL}

	backup, backupHits := fakeProvider(t, "backup", http.StatusOK, 1, 1)

	response := send(newTestGateway(1000, dead, backup), "key-1")

	if response.Code != http.StatusOK || backupHits.Load() != 1 {
		t.Errorf("status = %d, backup hits = %d; want 200 from the backup", response.Code, backupHits.Load())
	}
}

func TestDoesNotFailOverOnClientError(t *testing.T) {
	primary, _ := fakeProvider(t, "primary", http.StatusBadRequest, 0, 0)
	backup, backupHits := fakeProvider(t, "backup", http.StatusOK, 1, 1)

	response := send(newTestGateway(1000, primary, backup), "key-1")

	if response.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want the primary's 400", response.Code)
	}
	if backupHits.Load() != 0 {
		t.Errorf("backup was called; a 400 would fail there too")
	}
}

func TestReturnsLastErrorWhenAllProvidersFail(t *testing.T) {
	primary, _ := fakeProvider(t, "primary", http.StatusServiceUnavailable, 0, 0)
	backup, _ := fakeProvider(t, "backup", http.StatusServiceUnavailable, 0, 0)

	response := send(newTestGateway(1000, primary, backup), "key-1")

	if response.Code != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503 from the last provider", response.Code)
	}
}

func TestRateLimitsByTokens(t *testing.T) {
	// Each call uses 120 tokens; the budget is 100 per minute.
	p, hits := fakeProvider(t, "only", http.StatusOK, 80, 40)
	gateway := newTestGateway(100, p)

	if response := send(gateway, "key-a"); response.Code != http.StatusOK {
		t.Fatalf("first call: status = %d, want 200", response.Code)
	}

	response := send(gateway, "key-a")
	if response.Code != http.StatusTooManyRequests {
		t.Fatalf("second call: status = %d, want 429", response.Code)
	}
	if response.Header().Get("Retry-After") == "" {
		t.Errorf("429 response is missing Retry-After")
	}

	if response := send(gateway, "key-b"); response.Code != http.StatusOK {
		t.Errorf("other key: status = %d, want 200 (budgets are per key)", response.Code)
	}

	if hits.Load() != 2 {
		t.Errorf("provider hits = %d, want 2 (the 429 should stop at the gateway)", hits.Load())
	}
}
