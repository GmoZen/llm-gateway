package main

// These tests play Envoy's part: they open a gRPC stream to the ext_proc
// service and send it request/response phases, then check its answers.

import (
	"context"
	"net"
	"testing"
	"time"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	filterv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// startExtProc runs the service on a random local port and returns a client.
func startExtProc(t *testing.T, tokensPerMinute int) extprocv3.ExternalProcessorClient {
	client, _ := startExtProcWithMetrics(t, tokensPerMinute)
	return client
}

// startExtProcWithMetrics also returns the service's metrics.
func startExtProcWithMetrics(t *testing.T, tokensPerMinute int) (extprocv3.ExternalProcessorClient, *metrics) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	metrics := newMetrics(prometheus.NewRegistry())
	server := grpc.NewServer()
	extprocv3.RegisterExternalProcessorServer(server, newExtProcServer(newTokenLimiter(tokensPerMinute), metrics))
	go server.Serve(listener)
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return extprocv3.NewExternalProcessorClient(conn), metrics
}

// fakeEnvoy is one HTTP request's ext_proc stream.
type fakeEnvoy struct {
	t      *testing.T
	stream extprocv3.ExternalProcessor_ProcessClient
}

func newRequest(t *testing.T, client extprocv3.ExternalProcessorClient) *fakeEnvoy {
	t.Helper()
	stream, err := client.Process(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stream.CloseSend() })
	return &fakeEnvoy{t: t, stream: stream}
}

func (e *fakeEnvoy) send(request *extprocv3.ProcessingRequest) *extprocv3.ProcessingResponse {
	e.t.Helper()
	if err := e.stream.Send(request); err != nil {
		e.t.Fatal(err)
	}
	response, err := e.stream.Recv()
	if err != nil {
		e.t.Fatal(err)
	}
	return response
}

func (e *fakeEnvoy) requestHeaders(kv ...string) *extprocv3.ProcessingResponse {
	return e.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestHeaders{
		RequestHeaders: &extprocv3.HttpHeaders{Headers: headerList(kv...)}}})
}

func (e *fakeEnvoy) requestBody(body string) *extprocv3.ProcessingResponse {
	return e.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_RequestBody{
		RequestBody: &extprocv3.HttpBody{Body: []byte(body), EndOfStream: true}}})
}

func (e *fakeEnvoy) responseHeaders(kv ...string) *extprocv3.ProcessingResponse {
	return e.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseHeaders{
		ResponseHeaders: &extprocv3.HttpHeaders{Headers: headerList(kv...)}}})
}

func (e *fakeEnvoy) responseBody(body string) *extprocv3.ProcessingResponse {
	return e.responseChunk(body, true)
}

// responseChunk sends one piece of a streamed response body.
func (e *fakeEnvoy) responseChunk(chunk string, endOfStream bool) *extprocv3.ProcessingResponse {
	return e.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseBody{
		ResponseBody: &extprocv3.HttpBody{Body: []byte(chunk), EndOfStream: endOfStream}}})
}

// isRateLimited reports whether a new request from apiKey would get a 429.
func isRateLimited(t *testing.T, client extprocv3.ExternalProcessorClient, apiKey string) bool {
	t.Helper()
	reject := newRequest(t, client).requestHeaders("x-api-key", apiKey).GetImmediateResponse()
	return reject.GetStatus().GetCode() == 429
}

// headerList builds Envoy's header format from "key", "value", ... pairs.
func headerList(kv ...string) *corev3.HeaderMap {
	headers := &corev3.HeaderMap{}
	for i := 0; i+1 < len(kv); i += 2 {
		headers.Headers = append(headers.Headers, &corev3.HeaderValue{Key: kv[i], RawValue: []byte(kv[i+1])})
	}
	return headers
}

// fullRequest runs a successful non-streamed request through every phase.
func fullRequest(t *testing.T, client extprocv3.ExternalProcessorClient, apiKey, usageJSON string) {
	t.Helper()
	envoy := newRequest(t, client)
	if r := envoy.requestHeaders(":method", "POST", ":path", "/v1/messages", "x-api-key", apiKey); r.GetImmediateResponse() != nil {
		t.Fatalf("request with key %q was rejected: %v", apiKey, r.GetImmediateResponse())
	}
	envoy.requestBody(`{"model":"test-model","messages":[]}`)
	envoy.responseHeaders(":status", "200", "content-type", "application/json")
	envoy.responseBody(`{"id":"msg_1","usage":` + usageJSON + `}`)
	envoy.stream.CloseSend() // as Envoy does when the request is done
}

func TestRejectsMissingAPIKey(t *testing.T) {
	envoy := newRequest(t, startExtProc(t, 1000))

	reject := envoy.requestHeaders(":method", "POST", ":path", "/v1/messages").GetImmediateResponse()

	if reject == nil {
		t.Fatal("want an immediate response, got the request let through")
	}
	if code := reject.GetStatus().GetCode(); code != 401 {
		t.Errorf("status = %d, want 401", code)
	}
}

func TestRateLimitsByTokens(t *testing.T) {
	client := startExtProc(t, 100)

	// 80 + 40 = 120 tokens: more than the whole budget of 100.
	fullRequest(t, client, "key-a", `{"input_tokens":80,"output_tokens":40}`)

	reject := newRequest(t, client).requestHeaders("x-api-key", "key-a").GetImmediateResponse()
	if reject == nil || reject.GetStatus().GetCode() != 429 {
		t.Fatalf("second request: want 429, got %v", reject)
	}
	var retryAfter string
	for _, h := range reject.GetHeaders().GetSetHeaders() {
		if h.GetHeader().GetKey() == "retry-after" {
			retryAfter = string(h.GetHeader().GetRawValue())
		}
	}
	if retryAfter == "" {
		t.Error("429 is missing retry-after")
	}

	if r := newRequest(t, client).requestHeaders("x-api-key", "key-b"); r.GetImmediateResponse() != nil {
		t.Error("other keys should have their own budget")
	}
}

func TestChoosesResponseBodyMode(t *testing.T) {
	cases := []struct {
		name, status, contentType string
		wantOverride              *filterv3.ProcessingMode_BodySendMode // nil: keep BUFFERED from envoy.yaml
	}{
		{"json success", "200", "application/json", nil},
		{"streamed success", "200", "text/event-stream", filterv3.ProcessingMode_STREAMED.Enum()},
		{"json error", "503", "application/json", filterv3.ProcessingMode_NONE.Enum()},
		{"streamed error", "529", "text/event-stream", filterv3.ProcessingMode_NONE.Enum()},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			envoy := newRequest(t, startExtProc(t, 1000))
			envoy.requestHeaders("x-api-key", "key-a")

			override := envoy.responseHeaders(":status", c.status, "content-type", c.contentType).GetModeOverride()

			switch {
			case c.wantOverride == nil && override != nil:
				t.Errorf("got mode override %v, want none", override)
			case c.wantOverride != nil && override.GetResponseBodyMode() != *c.wantOverride:
				t.Errorf("response_body_mode = %v, want %v", override.GetResponseBodyMode(), *c.wantOverride)
			}
		})
	}
}

// A streamed response, as Anthropic sends it. Chunks below split it mid-line.
const streamedResponse = "event: message_start\r\n" +
	`data: {"type":"message_start","message":{"usage":{"input_tokens":80,"output_tokens":1}}}` + "\r\n\r\n" +
	"event: content_block_delta\r\n" +
	`data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"Hi"}}` + "\r\n\r\n" +
	"event: message_delta\r\n" +
	`data: {"type":"message_delta","usage":{"output_tokens":40}}` + "\r\n\r\n" +
	"event: message_stop\r\n" +
	`data: {"type":"message_stop"}` + "\r\n\r\n"

func TestRateLimitsStreamedResponses(t *testing.T) {
	client := startExtProc(t, 100)
	envoy := newRequest(t, client)
	envoy.requestHeaders("x-api-key", "key-a")
	envoy.responseHeaders(":status", "200", "content-type", "text/event-stream")

	// 80 in + 40 out = 120 tokens, sent in uneven chunks.
	for i := 0; i < len(streamedResponse); i += 37 {
		end := min(i+37, len(streamedResponse))
		envoy.responseChunk(streamedResponse[i:end], end == len(streamedResponse))
	}

	if !isRateLimited(t, client, "key-a") {
		t.Error("want key-a rate limited after a 120-token stream with a budget of 100")
	}
}

func TestChargesStreamThatEndsEarly(t *testing.T) {
	client := startExtProc(t, 100)
	envoy := newRequest(t, client)
	envoy.requestHeaders("x-api-key", "key-a")
	envoy.responseHeaders(":status", "200", "content-type", "text/event-stream")

	// Only the first event arrives (120 input tokens), then the stream closes,
	// as when a client disconnects mid-response.
	envoy.responseChunk("event: message_start\n"+
		`data: {"type":"message_start","message":{"usage":{"input_tokens":120,"output_tokens":1}}}`+"\n\n", false)
	envoy.stream.CloseSend()

	// The service charges when it sees the stream close, which happens in the
	// background, so give it a moment.
	deadline := time.Now().Add(2 * time.Second)
	for !isRateLimited(t, client, "key-a") {
		if time.Now().After(deadline) {
			t.Fatal("tokens from a stream that ended early were never charged")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
