package main

// Helpers for the JSON format of the Anthropic Messages API.

import (
	"bytes"
	"encoding/json"
)

// parseModel reads the request's model. A body that isn't JSON yields "";
// the provider will reject it.
func parseModel(body []byte) string {
	var fields struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &fields)
	return fields.Model
}

type usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// parseUsage reads the "usage" object of a non-streamed response.
func parseUsage(body []byte) (usage, bool) {
	var parsed struct {
		Usage *usage `json:"usage"`
	}
	if json.Unmarshal(body, &parsed) != nil || parsed.Usage == nil {
		return usage{}, false
	}
	return *parsed.Usage, true
}

// maxSSELineBytes caps how much of an unfinished line sseUsageReader keeps.
// Usage events are small; a line longer than this is something else.
const maxSSELineBytes = 1 << 20

// sseUsageReader reads token usage from a streamed response as it passes
// through. The stream is server-sent events (SSE): text lines like
//
//	event: message_start
//	data: {"type":"message_start","message":{"usage":{"input_tokens":25,"output_tokens":1}}}
//
//	event: content_block_delta
//	data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"Hello"}}
//
//	event: message_delta
//	data: {"type":"message_delta","usage":{"output_tokens":15}}
//
// Usage appears in message_start (input tokens) and message_delta (output
// tokens so far, as a running total). Every other event is skipped without
// parsing its JSON.
type sseUsageReader struct {
	partial []byte // the end of the last chunk, if it stopped mid-line
	event   string // the current event's name, from its "event:" line
	usage   usage
	found   bool
}

// feed reads one chunk of the stream. Chunks can split a line anywhere, so an
// unfinished line is kept until the rest of it arrives.
func (r *sseUsageReader) feed(chunk []byte) {
	r.partial = append(r.partial, chunk...)
	for {
		end := bytes.IndexByte(r.partial, '\n')
		if end < 0 {
			break
		}
		r.readLine(bytes.TrimSuffix(r.partial[:end], []byte("\r")))
		r.partial = r.partial[end+1:]
	}
	if len(r.partial) > maxSSELineBytes {
		r.partial = nil
	}
}

func (r *sseUsageReader) readLine(line []byte) {
	if len(line) == 0 {
		r.event = "" // a blank line ends the event
		return
	}
	if name, ok := bytes.CutPrefix(line, []byte("event:")); ok {
		r.event = string(bytes.TrimSpace(name))
		return
	}
	data, ok := bytes.CutPrefix(line, []byte("data:"))
	if !ok || (r.event != "message_start" && r.event != "message_delta") {
		return
	}

	var event struct {
		Message struct {
			Usage *usage `json:"usage"`
		} `json:"message"` // message_start
		Usage *usage `json:"usage"` // message_delta
	}
	if json.Unmarshal(data, &event) != nil {
		return
	}

	switch r.event {
	case "message_start":
		if event.Message.Usage != nil {
			r.usage = *event.Message.Usage
			r.found = true
		}
	case "message_delta":
		// Running totals: they replace earlier counts rather than add to them.
		if event.Usage != nil {
			r.usage.OutputTokens = event.Usage.OutputTokens
			if event.Usage.InputTokens > 0 {
				r.usage.InputTokens = event.Usage.InputTokens
			}
			r.found = true
		}
	}
}

// errorBody builds an error in the same shape Anthropic uses, so clients and
// SDKs handle gateway errors the same way as provider errors.
func errorBody(errorType, message string) []byte {
	body, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": errorType, "message": message},
	})
	return body
}
