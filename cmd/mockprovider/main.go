// A fake LLM provider that speaks just enough of the Anthropic Messages API
// for local testing: no API key, no cost. Every reply echoes the prompt and
// reports token usage.
//
//	FAIL_STATUS=503 go run ./cmd/mockprovider   # fail every request, to watch Envoy fail over
package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"
)

func main() {
	listenAddr := "127.0.0.1:9000" // must match the provider_mock cluster in envoy/envoy.yaml
	failStatus, _ := strconv.Atoi(os.Getenv("FAIL_STATUS"))

	http.HandleFunc("POST /v1/messages", func(writer http.ResponseWriter, request *http.Request) {
		if failStatus != 0 {
			log.Printf("failing request with %d (FAIL_STATUS)", failStatus)
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(failStatus)
			fmt.Fprintf(writer, `{"type":"error","error":{"type":"api_error","message":"mock provider set to fail with %d"}}`, failStatus)
			return
		}

		var body struct {
			Model    string `json:"model"`
			Stream   bool   `json:"stream"`
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(request.Body).Decode(&body); err != nil || len(body.Messages) == 0 {
			http.Error(writer, `{"type":"error","error":{"type":"invalid_request_error","message":"bad request"}}`, http.StatusBadRequest)
			return
		}

		prompt := body.Messages[len(body.Messages)-1].Content
		reply := "mock reply to: " + prompt
		inputTokens, outputTokens := max(1, len(prompt)/4), max(1, len(reply)/4) // ~4 characters per token
		log.Printf("model=%s stream=%t tokens=%d in/%d out", body.Model, body.Stream, inputTokens, outputTokens)

		if body.Stream {
			streamReply(writer, reply, inputTokens, outputTokens)
			return
		}

		writer.Header().Set("Content-Type", "application/json")
		json.NewEncoder(writer).Encode(map[string]any{
			"id":          "msg_mock",
			"type":        "message",
			"role":        "assistant",
			"model":       body.Model,
			"content":     []map[string]string{{"type": "text", "text": reply}},
			"stop_reason": "end_turn",
			"usage":       map[string]int{"input_tokens": inputTokens, "output_tokens": outputTokens},
		})
	})

	log.Printf("mock provider listening on %s", listenAddr)
	log.Fatal(http.ListenAndServe(listenAddr, nil))
}

// streamReply sends the reply as server-sent events, one word at a time,
// roughly like the real API does with "stream": true.
func streamReply(writer http.ResponseWriter, reply string, inputTokens, outputTokens int) {
	writer.Header().Set("Content-Type", "text/event-stream")
	flusher := writer.(http.Flusher)

	send := func(event string, data any) {
		encoded, _ := json.Marshal(data)
		fmt.Fprintf(writer, "event: %s\ndata: %s\n\n", event, encoded)
		flusher.Flush()
	}

	send("message_start", map[string]any{"type": "message_start",
		"message": map[string]any{"id": "msg_mock", "usage": map[string]int{"input_tokens": inputTokens}}})
	for _, word := range splitWords(reply) {
		send("content_block_delta", map[string]any{"type": "content_block_delta",
			"delta": map[string]string{"type": "text_delta", "text": word}})
		time.Sleep(100 * time.Millisecond) // so you can watch it arrive
	}
	send("message_delta", map[string]any{"type": "message_delta", "usage": map[string]int{"output_tokens": outputTokens}})
	send("message_stop", map[string]string{"type": "message_stop"})
}

func splitWords(s string) []string {
	var words []string
	start := 0
	for i, r := range s {
		if r == ' ' {
			words = append(words, s[start:i+1])
			start = i + 1
		}
	}
	return append(words, s[start:])
}
