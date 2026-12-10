package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"strconv"
	"strings"

	corev3 "github.com/envoyproxy/go-control-plane/envoy/config/core/v3"
	filterv3 "github.com/envoyproxy/go-control-plane/envoy/extensions/filters/http/ext_proc/v3"
	extprocv3 "github.com/envoyproxy/go-control-plane/envoy/service/ext_proc/v3"
	typev3 "github.com/envoyproxy/go-control-plane/envoy/type/v3"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// extProcServer implements Envoy's ExternalProcessor gRPC service.
type extProcServer struct {
	extprocv3.UnimplementedExternalProcessorServer
	limiter *tokenLimiter
	metrics *metrics
}

func newExtProcServer(limiter *tokenLimiter, metrics *metrics) *extProcServer {
	return &extProcServer{limiter: limiter, metrics: metrics}
}

// requestState is what we learn about one HTTP request. Envoy opens one gRPC
// stream per HTTP request, so each Process call owns its own requestState and
// no locking is needed.
type requestState struct {
	requestID    string // Envoy's x-request-id, also in Envoy's access log
	apiKeyID     string // short fingerprint of the caller's API key, never the key itself
	model        string
	status       int
	streamed     bool           // the response is a stream of server-sent events
	streamReader sseUsageReader // reads usage from a streamed response, chunk by chunk
	used         usage
	usageKnown   bool
	charged      bool // used has been charged to the key's budget
}

func (state *requestState) String() string {
	tokens := "-"
	if state.usageKnown {
		tokens = fmt.Sprintf("%d in/%d out", state.used.InputTokens, state.used.OutputTokens)
	}
	if state.streamed {
		tokens += " (streamed)"
	}
	return fmt.Sprintf("request_id=%s key=%s model=%s status=%d tokens=%s",
		dashIfEmpty(state.requestID), dashIfEmpty(state.apiKeyID), dashIfEmpty(state.model), state.status, tokens)
}

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// Process handles one HTTP request. Envoy sends one message per phase enabled
// in envoy.yaml's processing_mode and waits for our reply to each.
func (s *extProcServer) Process(stream extprocv3.ExternalProcessor_ProcessServer) error {
	state := &requestState{}
	defer func() {
		// Normally usage is charged when the response ends. If the stream
		// closed early (e.g. the client disconnected mid-stream), charge
		// whatever usage we saw.
		s.chargeUsage(state)
		s.metrics.record(state)
		log.Print(state)
	}()

	for {
		request, err := stream.Recv()
		if errors.Is(err, io.EOF) || status.Code(err) == codes.Canceled {
			return nil // Envoy is done with this request
		}
		if err != nil {
			return err
		}

		response, err := s.handle(state, request)
		if err != nil {
			return err
		}
		if err := stream.Send(response); err != nil {
			return err
		}
	}
}

func (s *extProcServer) handle(state *requestState, request *extprocv3.ProcessingRequest) (*extprocv3.ProcessingResponse, error) {
	switch phase := request.Request.(type) {
	case *extprocv3.ProcessingRequest_RequestHeaders:
		return s.onRequestHeaders(state, phase.RequestHeaders), nil
	case *extprocv3.ProcessingRequest_RequestBody:
		return onRequestBody(state, phase.RequestBody), nil
	case *extprocv3.ProcessingRequest_ResponseHeaders:
		return onResponseHeaders(state, phase.ResponseHeaders), nil
	case *extprocv3.ProcessingRequest_ResponseBody:
		return s.onResponseBody(state, phase.ResponseBody), nil
	default:
		return nil, status.Errorf(codes.Unimplemented, "unexpected phase %T; check processing_mode in envoy.yaml", phase)
	}
}

// onRequestHeaders identifies the caller and checks its token budget.
// Rejected requests get an immediate response from Envoy and never reach a
// provider.
func (s *extProcServer) onRequestHeaders(state *requestState, headers *extprocv3.HttpHeaders) *extprocv3.ProcessingResponse {
	h := headerMap(headers.GetHeaders())
	state.requestID = h["x-request-id"]

	apiKey := h["x-api-key"]
	if apiKey == "" {
		state.status = 401
		return rejectRequest(401, "authentication_error", "x-api-key header is required", nil)
	}
	state.apiKeyID = keyID(apiKey)

	if allowed, wait := s.limiter.allow(state.apiKeyID); !allowed {
		seconds := max(1, int(math.Ceil(wait.Seconds())))
		state.status = 429
		return rejectRequest(429, "rate_limit_error",
			fmt.Sprintf("token budget for this API key is used up; retry in %ds", seconds),
			map[string]string{"retry-after": strconv.Itoa(seconds)})
	}

	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_RequestHeaders{RequestHeaders: &extprocv3.HeadersResponse{}},
	}
}

// onRequestBody reads the model. Envoy buffers the whole body before sending
// it (BUFFERED mode). Requests without a body, like GET /v1/models, skip this
// phase.
func onRequestBody(state *requestState, body *extprocv3.HttpBody) *extprocv3.ProcessingResponse {
	state.model = parseModel(body.GetBody())
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_RequestBody{RequestBody: &extprocv3.BodyResponse{}},
	}
}

// onResponseHeaders records the status and decides how Envoy should send us
// the response body, based on what kind of response it is. (Changing the mode
// per request requires allow_mode_override: true in envoy.yaml.)
func onResponseHeaders(state *requestState, headers *extprocv3.HttpHeaders) *extprocv3.ProcessingResponse {
	h := headerMap(headers.GetHeaders())
	state.status, _ = strconv.Atoi(h[":status"])
	contentType := h["content-type"]

	response := &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_ResponseHeaders{ResponseHeaders: &extprocv3.HeadersResponse{}},
	}
	switch {
	case state.status == 200 && strings.HasPrefix(contentType, "application/json"):
		// Keep the default (BUFFERED): we read usage from the complete body.

	case state.status == 200 && strings.HasPrefix(contentType, "text/event-stream"):
		// A streamed response must reach the client as it's generated, so
		// instead of buffering, Envoy sends us each chunk as it arrives
		// (STREAMED) and forwards it once we reply, which is quick since we
		// only read it.
		state.streamed = true
		response.ModeOverride = &filterv3.ProcessingMode{ResponseBodyMode: filterv3.ProcessingMode_STREAMED}

	default:
		// Errors and other responses carry no usage: skip the body entirely.
		response.ModeOverride = &filterv3.ProcessingMode{ResponseBodyMode: filterv3.ProcessingMode_NONE}
	}
	return response
}

// onResponseBody reads token usage. A JSON response arrives as one complete
// body; a streamed one arrives as many chunks, the last marked end_of_stream.
func (s *extProcServer) onResponseBody(state *requestState, body *extprocv3.HttpBody) *extprocv3.ProcessingResponse {
	if state.streamed {
		state.streamReader.feed(body.GetBody())
		state.used, state.usageKnown = state.streamReader.usage, state.streamReader.found
	} else {
		state.used, state.usageKnown = parseUsage(body.GetBody())
	}

	if body.GetEndOfStream() {
		s.chargeUsage(state)
	}
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_ResponseBody{ResponseBody: &extprocv3.BodyResponse{}},
	}
}

// chargeUsage charges the request's tokens to its API key's budget, once.
func (s *extProcServer) chargeUsage(state *requestState) {
	if state.charged || !state.usageKnown {
		return
	}
	state.charged = true
	s.limiter.charge(state.apiKeyID, state.used.InputTokens+state.used.OutputTokens)
}

// rejectRequest tells Envoy to answer the client directly with an error in the
// Anthropic API's format, without contacting any provider.
func rejectRequest(httpStatus int, errorType, message string, extraHeaders map[string]string) *extprocv3.ProcessingResponse {
	headers := []*corev3.HeaderValueOption{header("content-type", "application/json")}
	for key, value := range extraHeaders {
		headers = append(headers, header(key, value))
	}
	return &extprocv3.ProcessingResponse{
		Response: &extprocv3.ProcessingResponse_ImmediateResponse{
			ImmediateResponse: &extprocv3.ImmediateResponse{
				Status:  &typev3.HttpStatus{Code: typev3.StatusCode(httpStatus)},
				Headers: &extprocv3.HeaderMutation{SetHeaders: headers},
				Body:    errorBody(errorType, message),
				Details: "llm_gateway_" + errorType, // shows up in Envoy's %RESPONSE_CODE_DETAILS%
			},
		},
	}
}

// headerMap flattens Envoy's header list into a map with lowercase keys.
// Envoy sends values in RawValue (bytes); older versions used Value.
func headerMap(headers *corev3.HeaderMap) map[string]string {
	out := make(map[string]string, len(headers.GetHeaders()))
	for _, h := range headers.GetHeaders() {
		value := h.GetValue()
		if len(h.GetRawValue()) > 0 {
			value = string(h.GetRawValue())
		}
		out[strings.ToLower(h.GetKey())] = value
	}
	return out
}

func header(key, value string) *corev3.HeaderValueOption {
	return &corev3.HeaderValueOption{
		Header: &corev3.HeaderValue{Key: key, RawValue: []byte(value)},
	}
}
