package main

import "testing"

func TestParseUsage(t *testing.T) {
	got, ok := parseUsage([]byte(`{"usage":{"input_tokens":12,"output_tokens":34}}`))
	if !ok || got.InputTokens != 12 || got.OutputTokens != 34 {
		t.Errorf("got %+v, %v", got, ok)
	}
	if _, ok := parseUsage([]byte(`{"input_tokens":5}`)); ok {
		t.Error("a body without a usage object should report ok=false")
	}
}

func TestSSEUsageReader(t *testing.T) {
	stream := "event: message_start\n" +
		`data: {"type":"message_start","message":{"usage":{"input_tokens":25,"output_tokens":1}}}` + "\n\n" +
		// Text that looks like a usage event must not be mistaken for one.
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","delta":{"text":"event: message_delta, usage: 999"}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","usage":{"output_tokens":10}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","usage":{"output_tokens":15}}` + "\n\n"

	// Feed one byte at a time: the hardest way the stream could be split.
	var reader sseUsageReader
	for i := range len(stream) {
		reader.feed([]byte{stream[i]})
	}

	if !reader.found {
		t.Fatal("no usage found")
	}
	want := usage{InputTokens: 25, OutputTokens: 15} // message_delta counts are running totals
	if reader.usage != want {
		t.Errorf("usage = %+v, want %+v", reader.usage, want)
	}
}
