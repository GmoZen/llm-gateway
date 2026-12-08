package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// requestInfo collects what the gateway learns about one request as it moves
// through the handler chain, for the rate limiter and the final log line.
//
// Every stage (handlers, transport, ModifyResponse) runs on the request's own
// goroutine, one after another, so no locking is needed.
type requestInfo struct {
	apiKeyID     string // short fingerprint of the caller's API key, never the key itself
	model        string
	stream       bool
	provider     string // the provider that produced the final response
	attempts     int    // how many providers were tried
	inputTokens  int
	outputTokens int
	usageKnown   bool // false for streamed responses (handled in a later step)
}

func (info *requestInfo) String() string {
	tokens := "-"
	switch {
	case info.usageKnown:
		tokens = fmt.Sprintf("%d in/%d out", info.inputTokens, info.outputTokens)
	case info.stream:
		tokens = "untracked (streaming)"
	}
	return fmt.Sprintf("key=%s model=%s provider=%s attempts=%d tokens=%s",
		dashIfEmpty(info.apiKeyID), dashIfEmpty(info.model), dashIfEmpty(info.provider), info.attempts, tokens)
}

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// The context carries requestInfo from handler to handler. ctxKey is a private
// type, so no other package can read or overwrite our value.
type ctxKey struct{}

func withRequestInfo(ctx context.Context, info *requestInfo) context.Context {
	return context.WithValue(ctx, ctxKey{}, info)
}

// requestInfoFrom returns the request's info, or nil if there is none.
func requestInfoFrom(ctx context.Context) *requestInfo {
	info, _ := ctx.Value(ctxKey{}).(*requestInfo)
	return info
}

// maxRequestBodyBytes matches the Messages API's own 32 MB request limit.
const maxRequestBodyBytes = 32 << 20

// inspectRequest reads the request body to learn the model and whether the
// client asked for streaming, then puts the body back for the proxy.
func inspectRequest(nextHandler http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		info := requestInfoFrom(request.Context())

		body, err := io.ReadAll(http.MaxBytesReader(writer, request.Body, maxRequestBodyBytes))
		if err != nil {
			var tooLarge *http.MaxBytesError
			if errors.As(err, &tooLarge) {
				writeAPIError(writer, http.StatusRequestEntityTooLarge, "request_too_large", "request body is too large")
			} else {
				writeAPIError(writer, http.StatusBadRequest, "invalid_request_error", "could not read request body")
			}
			return
		}
		// Reading consumed the body; give the proxy a fresh reader over the same bytes.
		request.Body = io.NopCloser(bytes.NewReader(body))

		// Only the fields we care about. If the body isn't JSON (or is empty,
		// like GET /v1/models), we forward it anyway and let the provider decide.
		var fields struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		if json.Unmarshal(body, &fields) == nil {
			info.model = fields.Model
			info.stream = fields.Stream
		}

		nextHandler.ServeHTTP(writer, request)
	})
}

// recordUsage is the proxy's ModifyResponse hook: it runs after the provider
// responds and before the response is sent to the client. For successful JSON
// responses it reads usage.input_tokens and usage.output_tokens.
//
// Streamed (text/event-stream) responses are passed through untouched; counting
// their tokens is a later step.
func recordUsage(response *http.Response) error {
	info := requestInfoFrom(response.Request.Context())
	if info == nil ||
		response.StatusCode != http.StatusOK ||
		!strings.HasPrefix(response.Header.Get("Content-Type"), "application/json") {
		return nil
	}

	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		return err // the proxy's ErrorHandler turns this into a 502
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	response.ContentLength = int64(len(body))
	response.Header.Set("Content-Length", strconv.Itoa(len(body)))

	var parsed struct {
		Usage *struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &parsed) == nil && parsed.Usage != nil {
		info.inputTokens = parsed.Usage.InputTokens
		info.outputTokens = parsed.Usage.OutputTokens
		info.usageKnown = true
	}
	return nil
}
