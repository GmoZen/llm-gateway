package main

// Helpers for the JSON format of the Anthropic Messages API.

import "encoding/json"

// parseRequestFields reads the two request fields the gateway cares about.
// A body that isn't JSON yields empty values; the provider will reject it.
func parseRequestFields(body []byte) (model string, stream bool) {
	var fields struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(body, &fields)
	return fields.Model, fields.Stream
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

// errorBody builds an error in the same shape Anthropic uses, so clients and
// SDKs handle gateway errors the same way as provider errors.
func errorBody(errorType, message string) []byte {
	body, _ := json.Marshal(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": errorType, "message": message},
	})
	return body
}
