package main

// These tests play Envoy's part: they open a gRPC stream to the ext_proc
// service and send it request/response phases, then check its answers.

import (
	"context"
	"net"
	"testing"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	filterv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// startExtProc runs the service on a random local port and returns a client.
func startExtProc(t *testing.T, tokensPerMinute int) extprocv3.ExternalProcessorClient {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	extprocv3.RegisterExternalProcessorServer(server, newExtProcServer(newTokenLimiter(tokensPerMinute)))
	go server.Serve(listener)
	t.Cleanup(server.Stop)

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return extprocv3.NewExternalProcessorClient(conn)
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
	return e.send(&extprocv3.ProcessingRequest{Request: &extprocv3.ProcessingRequest_ResponseBody{
		ResponseBody: &extprocv3.HttpBody{Body: []byte(body), EndOfStream: true}}})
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

func TestSkipsResponseBodyUnlessItHasUsage(t *testing.T) {
	cases := []struct {
		name, status, contentType string
		wantBody                  bool
	}{
		{"json success", "200", "application/json", true},
		{"streamed", "200", "text/event-stream", false},
		{"error", "503", "application/json", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			envoy := newRequest(t, startExtProc(t, 1000))
			envoy.requestHeaders("x-api-key", "key-a")

			response := envoy.responseHeaders(":status", c.status, "content-type", c.contentType)

			override := response.GetModeOverride()
			skipped := override != nil && override.GetResponseBodyMode() == filterv3.ProcessingMode_NONE
			if skipped == c.wantBody {
				t.Errorf("body phase skipped = %v, want %v", skipped, !c.wantBody)
			}
		})
	}
}

func TestParseUsage(t *testing.T) {
	got, ok := parseUsage([]byte(`{"usage":{"input_tokens":12,"output_tokens":34}}`))
	if !ok || got.InputTokens != 12 || got.OutputTokens != 34 {
		t.Errorf("got %+v, %v", got, ok)
	}
	if _, ok := parseUsage([]byte(`{"input_tokens":5}`)); ok {
		t.Error("a body without a usage object should report ok=false")
	}
}
