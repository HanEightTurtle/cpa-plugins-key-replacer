package main

import (
	"strings"
	"testing"
)

const fuzzResponsesStream = "event: response.created\n" +
	`data: {"type":"response.created","response":{"id":"r1"}}` + "\n\n" +
	"event: response.output_text.delta\n" +
	`data: {"type":"response.output_text.delta","delta":"public data"}` + "\n\n" +
	"event: response.completed\n" +
	`data: {"type":"response.completed","response":{"id":"r1","output_text":"public data"}}` + "\n\n" +
	"data: [DONE]"

// The SSE path re-frames arbitrary chunk boundaries. Splitting a stream must not
// change what the client receives.
func FuzzSplitDeliveryStable(f *testing.F) {
	f.Add([]byte{0})
	f.Add([]byte{1, 2, 3, 11, 12})
	f.Fuzz(func(t *testing.T, cuts []byte) {
		setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
		baseline := deliveredSSE(t, "fuzz-baseline", protocolOpenAIResponses, `{"input":"private"}`, []string{fuzzResponsesStream})
		var chunks []string
		start := 0
		for _, cut := range cuts {
			next := start + int(cut)%7
			if next >= len(fuzzResponsesStream) {
				break
			}
			chunks = append(chunks, fuzzResponsesStream[start:next])
			start = next
		}
		chunks = append(chunks, fuzzResponsesStream[start:])
		got := deliveredSSE(t, "fuzz-split", protocolOpenAIResponses, `{"input":"private"}`, chunks)
		if got != baseline {
			t.Fatalf("split delivery differs\nwant %q\n got %q", baseline, got)
		}
	})
}

// Framing is byte-level heuristics; it must never panic or spin on arbitrary
// fragments, including a fragment the host hands over in two pieces.
func FuzzFramingNoPanic(f *testing.F) {
	f.Add([]byte("data: {\"a\":1}\n\n"))
	f.Add([]byte("event: x\ndata:"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		stream := sseStream{}
		identity := func(data []byte, _ string) []byte { return data }
		half := len(raw) / 2
		_, _ = stream.chunk(raw[:half], identity, nil)
		_, _ = stream.chunk(raw[half:], identity, nil)
		if len(raw) > 1<<16 {
			return
		}
		_, _ = stream.chunk(raw, identity, nil)
	})
}

// A cross-chunk match may only withhold bytes that are a suffix of the input and
// can never move text backwards.
func FuzzReplaceDeltaKeepsSuffix(f *testing.F) {
	f.Add("privat", "e")
	f.Add("", "alias")
	f.Fuzz(func(t *testing.T, prior, text string) {
		if len(prior)+len(text) > 1<<12 {
			return
		}
		matcher := newMatcher([]compiledRule{{request: "private", upstream: "alias"}})
		out, tail := matcher.replaceDelta(prior, text, nil, true)
		if !strings.HasSuffix(prior+text, tail) {
			t.Fatalf("tail %q is not a suffix of %q", tail, prior+text)
		}
		if len(out) > len(prior)+len(text) {
			t.Fatalf("output %q is longer than its input", out)
		}
		if got := matcher.replace(prior+text, nil); got == "" && prior+text != "" {
			t.Fatalf("replace dropped the whole input %q", prior+text)
		}
	})
}
