package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func requireJSONEqual(t *testing.T, got []byte, want string) {
	t.Helper()
	actual, err := decodeJSONObject(got)
	if err != nil {
		t.Fatalf("got %s: %v", got, err)
	}
	expected, err := decodeJSONObject([]byte(want))
	if err != nil || !reflect.DeepEqual(actual, expected) {
		t.Fatalf("got %s\nwant %s (%v)", got, want, err)
	}
}

func responseChunk(t *testing.T, id, protocol string, index int, body string) pluginapi.StreamChunkInterceptResponse {
	t.Helper()
	raw, err := json.Marshal(pluginapi.StreamChunkInterceptRequest{
		RequestID: id, SourceFormat: protocol, ChunkIndex: index, Body: []byte(body),
		ResponseHeaders: http.Header{"Content-Type": {"text/event-stream"}, "Etag": {"old"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	out, err := interceptStreamChunk(raw)
	if err != nil {
		t.Fatal(err)
	}
	return decodeEnvelopeResult[pluginapi.StreamChunkInterceptResponse](t, out)
}

func TestMappingsUseProtocolTextAndPreserveEscapes(t *testing.T) {
	const requestWord, alias = "in\"\\\n<", "out\n\\\"&"
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{Request: requestWord, Upstream: alias}}})
	requestValue, _ := json.Marshal(requestWord)
	aliasValue, _ := json.Marshal(alias)
	// Only TEXT is a mapping target. KEEP appears in a key and in protocol data.
	for _, tc := range []struct{ protocol, request, response string }{
		{"openai", `{"model":KEEP,KEEP:7,"messages":[{"role":"user","content":[{"type":"text","text":TEXT},{"type":"image_url","image_url":{"url":KEEP}}],"tool_calls":[{"function":{"name":KEEP,"arguments":KEEP}}]}],"seed":9007199254740993}`, `{"id":KEEP,"choices":[{"message":{"content":TEXT,"tool_calls":[{"function":{"arguments":KEEP}}]}}]}`},
		{"openai-response", `{"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":TEXT}]},{"type":"function_call","arguments":KEEP},{"type":"input_file","file_data":KEEP}]}`, `{"id":KEEP,"output":[{"type":"message","content":[{"type":"output_text","text":TEXT}]},{"type":"function_call","arguments":KEEP}]}`},
		{"claude", `{"messages":[{"role":"user","content":[{"type":"text","text":TEXT},{"type":"tool_use","input":{"text":TEXT}}]}]}`, `{"model":KEEP,"content":[{"type":"text","text":TEXT},{"type":"tool_use","input":{"text":TEXT}}]}`},
		{"gemini", `{"contents":[{"parts":[{"text":TEXT},{"inlineData":{"data":KEEP}},{"functionCall":{"args":{"text":TEXT}}}]}]}`, `{"candidates":[{"content":{"parts":[{"text":TEXT},{"inlineData":{"data":KEEP}}]}}]}`},
		{"interactions", `{"input":[{"type":"user_input","content":[{"type":"text","text":TEXT}]},{"type":"function_call","arguments":{"text":TEXT}}]}`, `{"steps":[{"type":"model_output","content":[{"type":"text","text":TEXT}]},{"type":"function_call","arguments":{"text":TEXT}}]}`},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			with := func(template string, value, keep []byte) string {
				return strings.NewReplacer("TEXT", string(value), "KEEP", string(keep)).Replace(template)
			}
			req := callScopedRequest(t, requestForRules{ID: tc.protocol, Protocol: tc.protocol, Body: with(tc.request, requestValue, requestValue)})
			requireJSONEqual(t, req.Body, with(tc.request, aliasValue, requestValue))
			out, _ := restorePayload(tc.protocol, tc.protocol, nil, []byte(with(tc.response, aliasValue, aliasValue)), false, 0)
			requireJSONEqual(t, out, with(tc.response, requestValue, aliasValue))
		})
	}
}

func TestBinaryAndUnknownPayloadsPassThrough(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{Request: "before", Upstream: "after"}}})
	for _, protocol := range []string{"openai", "openai-speech"} {
		callScopedRequest(t, requestForRules{ID: protocol, Protocol: protocol, Body: `{"text":"before","messages":[{"content":"before"}]}`})
		for _, ct := range []string{"audio/mpeg", "VIDEO/mp4", "application/octet-stream; charset=binary"} {
			headers := http.Header{"Content-Type": {ct}}
			for _, stream := range []bool{true, false} {
				if out, _ := restorePayload(protocol, protocol, headers, []byte(`{"choices":[{"message":{"content":"after"}}]}`), stream, 0); out != nil {
					t.Fatalf("%s body was modified: %s", ct, out)
				}
			}
			if out := streamInitHeaders(pluginapi.StreamChunkInterceptRequest{RequestID: protocol, ResponseHeaders: headers}); len(out) > 0 {
				t.Fatalf("%s headers changed: %v", ct, out)
			}
		}
	}
	if out, _ := restorePayload("openai-speech", "", nil, []byte(`{"text":"after"}`), false, 0); out != nil {
		t.Fatal("missing binary header did not preserve speech response")
	}
	before := activeRequestCount()
	req := pluginapi.RequestInterceptRequest{RequestID: "multipart", SourceFormat: "openai", Headers: http.Header{"Content-Type": {"multipart/form-data; boundary=example"}}, Body: []byte("before")}
	if resp, err := processRequest(req); err != nil || len(resp.Body) != 0 || activeRequestCount() != before {
		t.Fatalf("multipart: %+v, %v", resp, err)
	}
}

func TestStreamDeltaContinuationWithoutWithholdingText(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"testin", "testout"}, {"private", "public"}}})
	callScopedRequest(t, requestForRules{ID: "chat", Protocol: "openai", Body: `{"messages":[{"role":"user","content":"testin private"}]}`})
	init := responseChunk(t, "chat", "openai", -1, "")
	assertClearsBodyHeaders(t, init.ClearHeaders)
	if init.DropChunk {
		t.Fatal("header init dropped")
	}
	frame := func(index, choice int, text string, want string) {
		t.Helper()
		body := fmt.Sprintf(`{"choices":[{"index":%d,"delta":{"content":%q}}]}`, choice, text)
		out := responseChunk(t, "chat", "openai", index, body)
		if out.DropChunk {
			t.Fatal("text withheld")
		}
		if want == text {
			if out.Body != nil {
				t.Fatalf("want original %q, got %s", text, out.Body)
			}
		} else {
			requireJSONEqual(t, out.Body, fmt.Sprintf(`{"choices":[{"index":%d,"delta":{"content":%q}}]}`, choice, want))
		}
	}
	frame(0, 0, "start te", "start te")
	frame(1, 1, "out", "out")
	frame(2, 0, "st", "st")
	frame(3, 0, "out", "in")
	frame(4, 0, "pub", "pub")
	frame(5, 0, "lic", "lic")
	frame(6, 0, "test", "test")
	responseChunk(t, "chat", "openai", 7, "data: [DONE]\n\n")
	frame(8, 0, "out", "out")
	frame(9, 0, "test", "test")
	frame(11, 0, "out", "out") // another interceptor dropped index 10
	frame(12, 0, "test", "test")
	complete(t, "chat") // EOF/cancellation after a prefix loses no bytes.
	if activeRequestCount() != 0 {
		t.Fatal("stream state retained after completion")
	}
}

func TestSSEWireAndProtocolDeltaChannels(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"testin", "testout"}}})
	callScopedRequest(t, requestForRules{ID: "claude", Protocol: "claude", Body: `{"messages":[{"content":"testin"}]}`})
	first := "event: content_block_delta\r\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"test\"}}\r\n\r\n"
	if out := responseChunk(t, "claude", "claude", 0, first); out.Body != nil || out.DropChunk {
		t.Fatalf("first frame: %+v", out)
	}
	second := ": testout\r\nid: testout\r\nevent: content_block_delta\r\ndata: {\"type\":\"content_block_delta\",\r\ndata: \"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"out\"}}\r\n\r\nevent: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n"
	out := responseChunk(t, "claude", "claude", 1, second)
	if out.DropChunk || !bytes.HasPrefix(out.Body, []byte(": testout\r\nid: testout\r\nevent: content_block_delta\r\ndata: ")) || !bytes.Contains(out.Body, []byte(`"text":"in"`)) || !bytes.HasSuffix(out.Body, []byte("\r\ndata: \r\n\r\nevent: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n")) {
		t.Fatalf("unexpected wire format: %q", out.Body)
	}
	responseChunk(t, "claude", "claude", 2, "event: content_block_delta\n")
	out = responseChunk(t, "claude", "claude", 3, "data: {\"index\":1,\"delta\":{\"type\":\"text_delta\",\"text\":\"testout\"}}\n")
	if !bytes.Contains(out.Body, []byte(`"text":"testin"`)) {
		t.Fatalf("event name delivered in a previous chunk: %q", out.Body)
	}
}

func TestBoundWebsocketRestoresOnlyMatchedTurn(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"first", "aliasA"}, {"second", "aliasB"}}})
	const id, protocol = "bound", "openai-response"
	req := requestForRules{ID: id, Protocol: protocol, Body: `{"model":"m","input":"first"}`}
	first := callScopedRequest(t, req)
	if !bytes.Contains(first.Body, []byte("aliasA")) {
		t.Fatalf("first: %s", first.Body)
	}
	next := req
	next.Body = `{"type":"response.append","event_id":"two","input":"second"}`
	configureForTest(t, pluginConfig{mappings: []replacementRule{{"second", "newAlias"}}})
	second := callScopedRequest(t, next)
	if !bytes.Contains(second.Body, []byte("aliasB")) {
		t.Fatalf("second: %s", second.Body)
	}
	if replay := callScopedRequest(t, req); !bytes.Equal(replay.Body, first.Body) {
		t.Fatalf("old replay: %s", replay.Body)
	}
	next.Body = string(second.Body)
	if replay := callScopedRequest(t, next); replay.Body != nil {
		t.Fatalf("transformed replay: %s", replay.Body)
	}

	responseChunk(t, id, protocol, 0, `{"type":"response.created","response":{"id":"r1"}}`)
	responseChunk(t, id, protocol, 1, `{"type":"response.output_item.added","response_id":"r1","item":{"id":"i1","type":"message"}}`)
	responseChunk(t, id, protocol, 2, `{"type":"response.created","response":{"id":"r2"}}`)
	for i, tc := range []struct{ scope, want string }{{`"item_id":"i1"`, "first aliasB"}, {`"response_id":"r2"`, "aliasA second"}} {
		template := `{"type":"response.output_text.delta",` + tc.scope + `,"delta":"%s"}`
		out := responseChunk(t, id, protocol, 3+i, fmt.Sprintf(template, "aliasA aliasB"))
		requireJSONEqual(t, out.Body, fmt.Sprintf(template, tc.want))
	}
	if out := responseChunk(t, id, protocol, 5, `{"type":"response.function_call_arguments.delta","response_id":"r1","delta":"aliasA"}`); out.Body != nil {
		t.Fatalf("tool arguments rewritten: %s", out.Body)
	}
	if out := responseChunk(t, id, protocol, 6, `{"type":"response.output_text.delta","delta":"aliasA aliasB"}`); out.Body != nil {
		t.Fatalf("ambiguous turn rewritten: %s", out.Body)
	}
	responseChunk(t, id, protocol, 7, `{"type":"response.output_item.added","response_id":"r1","item":{"id":"agent-call","type":"function_call","arguments":""}}`)
	callDone := responseChunk(t, id, protocol, 8, `{"type":"response.output_item.done","item":{"id":"agent-call","type":"function_call","name":"spawn_agent","arguments":"{\"message\":\"aliasA aliasB\"}"}}`)
	requireJSONEqual(t, callDone.Body, `{"type":"response.output_item.done","item":{"id":"agent-call","type":"function_call","name":"spawn_agent","arguments":"{\"message\":\"first aliasB\"}"}}`)
	oldDone := responseChunk(t, id, protocol, 9, `{"type":"response.completed","response":{"id":"r1","output":[{"type":"message","content":[{"type":"output_text","text":"aliasA aliasB"}]}]}}`)
	if !bytes.Contains(oldDone.Body, []byte("first aliasB")) {
		t.Fatalf("terminal snapshot: %s", oldDone.Body)
	}
	if got := currentStatistics().MaskOperations; got != 2 {
		t.Fatalf("mask count = %d", got)
	}
}

func TestResponsesRestoresCompleteToolArguments(t *testing.T) {
	const id, protocol = "tool-calls", "openai-response"
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}, {"local\"\n", "remote"}}})
	callScopedRequest(t, requestForRules{ID: id, Protocol: protocol, Body: `{"input":"private local\"\n"}`})

	const function = `{"id":"public","call_id":"public","type":"function_call","name":"request_user_input","arguments":ARGS}`
	originalArgs, _ := json.Marshal(`{"questions":[{"id":"public","header":"public","options":[{"description":"remote","label":"public"}],"question":"Use public? \u0072emote"}]}`)
	expectedArgs, _ := json.Marshal(`{"questions":[{"header":"private","id":"public","options":[{"description":"local\"\n","label":"private"}],"question":"Use private? local\"\n"}]}`)
	const custom = `{"id":"public","type":"custom_tool_call","name":"apply_patch","input":"CONTENT"}`
	frame := func(index int, original, expected string) {
		t.Helper()
		out := responseChunk(t, id, protocol, index, original)
		requireJSONEqual(t, out.Body, expected)
	}

	delta := responseChunk(t, id, protocol, 0, `{"type":"response.function_call_arguments.delta","delta":"{\"question\":\"pub"}`)
	requireJSONEqual(t, delta.Body, `{"type":"response.function_call_arguments.delta","delta":"{"}`)
	argumentsDone := `{"type":"response.function_call_arguments.done","item_id":"public","arguments":ARGS}`
	frame(1, strings.Replace(argumentsDone, "ARGS", string(originalArgs), 1), strings.Replace(argumentsDone, "ARGS", string(expectedArgs), 1))
	itemDone := `{"type":"response.output_item.done","item":` + function + `}`
	const ssePrefix = "event: response.output_item.done\ndata: "
	out := responseChunk(t, id, protocol, 2, ssePrefix+strings.Replace(itemDone, "ARGS", string(originalArgs), 1)+"\n\n")
	requireJSONEqual(t, bytes.TrimSuffix(bytes.TrimPrefix(out.Body, []byte(ssePrefix)), []byte("\n\n")), strings.Replace(itemDone, "ARGS", string(expectedArgs), 1))

	const customDelta = `{"type":"response.custom_tool_call_input.delta","item_id":"public","delta":"CONTENT"}`
	frame(3, strings.Replace(customDelta, "CONTENT", "use public", 1), strings.Replace(customDelta, "CONTENT", "use private", 1))
	const customDone = `{"type":"response.custom_tool_call_input.done","item_id":"public","input":"CONTENT"}`
	frame(4, strings.Replace(customDone, "CONTENT", "use public", 1), strings.Replace(customDone, "CONTENT", "use private", 1))
	snapshot := `{"output":[` + function + `,` + custom + `]}`
	original := strings.NewReplacer("ARGS", string(originalArgs), "CONTENT", "use public").Replace(snapshot)
	expected := strings.NewReplacer("ARGS", string(expectedArgs), "CONTENT", "use private").Replace(snapshot)
	snapshotBody, _ := restorePayload(id, protocol, nil, []byte(original), false, 0)
	requireJSONEqual(t, snapshotBody, expected)
	wrapped := `{"type":"response.completed","response":SNAPSHOT}`
	frame(5, strings.Replace(wrapped, "SNAPSHOT", original, 1), strings.Replace(wrapped, "SNAPSHOT", expected, 1))
}

func TestResponsesContinuationRestoresParentAndRemasksToolHistory(t *testing.T) {
	const id, protocol = "tool-history", "openai-response"
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}, {"first", "second"}}})
	request := func(body string) pluginapi.RequestInterceptResponse {
		t.Helper()
		return callScopedRequest(t, requestForRules{ID: id, Protocol: protocol, Body: body})
	}
	request(`{"type":"response.create","input":"private"}`)
	responseChunk(t, id, protocol, 0, `{"type":"response.created","response":{"id":"r1"}}`)
	responseChunk(t, id, protocol, 1, `{"type":"response.completed","response":{"id":"r1"}}`)

	const next = `{"type":"response.create","previous_response_id":"r1","input":[{"type":"function_call_output","call_id":"first","output":"{\"answers\":{\"first\":{\"answers\":[\"first\"]}}}"}]}`
	const nextMasked = `{"type":"response.create","previous_response_id":"r1","input":[{"type":"function_call_output","call_id":"first","output":"{\"answers\":{\"first\":{\"answers\":[\"second\"]}}}"}]}`
	requireJSONEqual(t, request(next).Body, nextMasked)
	responseChunk(t, id, protocol, 2, `{"type":"response.created","response":{"id":"r2"}}`)
	const call = `{"type":"response.output_item.done","item":{"id":"tool","type":"function_call","arguments":"{\"message\":\"public second\"}"}}`
	const restored = `{"type":"response.output_item.done","item":{"id":"tool","type":"function_call","arguments":"{\"message\":\"private first\"}"}}`
	requireJSONEqual(t, responseChunk(t, id, protocol, 3, call).Body, restored)
	responseChunk(t, id, protocol, 4, `{"type":"response.completed","response":{"id":"r2"}}`)

	if out := request(`{"type":"response.create","previous_response_id":"r2","input":[{"type":"function_call_output","call_id":"tool","output":"OK"}]}`); out.Body != nil {
		t.Fatalf("unmatched follow-up was rewritten: %s", out.Body)
	}
	responseChunk(t, id, protocol, 5, `{"type":"response.created","response":{"id":"r3"}}`)
	requireJSONEqual(t, responseChunk(t, id, protocol, 6, call).Body, restored)
	responseChunk(t, id, protocol, 7, `{"type":"response.completed","response":{"id":"r3"}}`)

	const replay = `{"type":"response.create","input":[{"type":"function_call","call_id":"private","arguments":"{\"message\":\"private\"}"},{"type":"custom_tool_call","call_id":"first","input":"first"}]}`
	const replayMasked = `{"type":"response.create","input":[{"type":"function_call","call_id":"private","arguments":"{\"message\":\"public\"}"},{"type":"custom_tool_call","call_id":"first","input":"second"}]}`
	requireJSONEqual(t, request(replay).Body, replayMasked)
	responseChunk(t, id, protocol, 8, `{"type":"response.created","response":{"id":"r4"}}`)
	responseChunk(t, id, protocol, 9, `{"type":"response.completed","response":{"id":"r4"}}`)

	request(`{"type":"response.create","input":"unrelated"}`)
	responseChunk(t, id, protocol, 10, `{"type":"response.created","response":{"id":"r5"}}`)
	if out := responseChunk(t, id, protocol, 11, call); out.Body != nil {
		t.Fatalf("unlinked response restored earlier mappings: %s", out.Body)
	}
}

func TestActiveCapacityPreservesLiveRecovery(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"first", "alias"}}})
	callRequestInterceptor(t, "live", `{"input":"first"}`)
	now := time.Now()
	state.mu.Lock()
	for i := 1; i < maxActiveRequests; i++ {
		s := &requestState{config: state.config.Load()}
		s.lastSeen.Store(now.UnixNano())
		state.active[fmt.Sprint(i)] = s
	}
	state.nextSweep = now.Add(time.Minute)
	state.mu.Unlock()
	atLimit := callRequestInterceptor(t, "overflow", `{"input":"first"}`)
	if atLimit.Terminate || atLimit.StatusCode != 0 || atLimit.Body != nil {
		t.Fatalf("at limit should pass through untouched: %+v", atLimit)
	}
	if out := callRequestInterceptor(t, "unchanged", `{"input":"other"}`); out.Terminate || out.Body != nil {
		t.Fatalf("no change at limit: %+v", out)
	}
	state.mu.Lock()
	state.active["1"].lastSeen.Store(now.Add(-2 * requestIdleTTL).UnixNano())
	state.nextSweep = time.Time{}
	state.mu.Unlock()
	if out := callRequestInterceptor(t, "admitted", `{"input":"first"}`); out.Body == nil || out.Terminate {
		t.Fatalf("sweep: %+v", out)
	}
	if out := callResponseInterceptor(t, "live", `{"output_text":"alias"}`); string(out.Body) != `{"output_text":"first"}` {
		t.Fatal("active plan evicted")
	}
}

func TestConcurrentRequestsAndReconfigure(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"alpha", "bravo"}}})
	var group sync.WaitGroup
	for i := 0; i < 16; i++ {
		group.Go(func() {
			for j := 0; j < 10; j++ {
				id := fmt.Sprintf("worker-%d-%d", i, j)
				req := callRequestInterceptor(t, id, `{"input":"alpha"}`)
				var doc struct{ Input string }
				if err := json.Unmarshal(req.Body, &doc); err != nil {
					t.Error(err)
					return
				}
				resp := callResponseInterceptor(t, id, fmt.Sprintf(`{"output_text":%q}`, doc.Input))
				if string(resp.Body) != `{"output_text":"alpha"}` {
					t.Errorf("incorrect in-flight restore: %s", resp.Body)
					return
				}
				complete(t, id)
			}
		})
	}
	for i := 0; i < 12; i++ {
		configureForTest(t, pluginConfig{Rules: []orderedRule{}, mappings: []replacementRule{{"alpha", fmt.Sprintf("alias-%d", i)}}})
	}
	group.Wait()
	if activeRequestCount() != 0 {
		t.Fatal("requests retained after completion")
	}
}

func BenchmarkKeywordMatcherNoMatch(b *testing.B) {
	text := strings.Repeat("x", 64<<10)
	for _, count := range []int{0, 1, 100, 1000} {
		rules := make([]compiledRule, count)
		for i := range rules {
			rules[i] = compiledRule{fmt.Sprintf("term%04d", i), fmt.Sprintf("name%04d", i)}
		}
		m := newMatcher(rules)
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				m.replace(text, nil)
			}
		})
	}
}

func TestWebsocketRejectedTurnDoesNotConsumeNextPlan(t *testing.T) {
	setTestConfig(t, pluginConfig{Rules: []orderedRule{{Type: "inject", Text: "POLICY"}}, mappings: []replacementRule{{"old", "aliasA"}, {"bad", "aliasB"}, {"next", "aliasC"}}})
	const id, protocol = "rejections", "openai-response"
	send := func(body string) []byte {
		return callScopedRequest(t, requestForRules{ID: id, Protocol: protocol, Body: body}).Body
	}
	send(`{"input":"old","instructions":"base"}`)
	responseChunk(t, id, protocol, 0, `{"type":"response.created","response":{"id":"r1"}}`)
	if steer := send(`{"type":"response.steer","previous_response_id":"r1","event_id":"s","input":"bad"}`); !bytes.Contains(steer, []byte("aliasB")) || bytes.Contains(steer, []byte("instructions")) {
		t.Fatalf("steer fields: %s", steer)
	}
	responseChunk(t, id, protocol, 1, `{"type":"response.steer.accepted","steer":{"id":"steer1","previous_response_id":"r1"}}`)
	responseChunk(t, id, protocol, 2, `{"type":"response.steer.failed","response_id":"r1","steer":{"id":"steer1","previous_response_id":"r1"}}`)
	send(`{"type":"response.create","input":"bad","event_id":"reject"}`)
	appendBody := send(`{"type":"response.append","input":"next","previous_response_id":"r1"}`)
	if bytes.Contains(appendBody, []byte("instructions")) || !bytes.Contains(appendBody, []byte("aliasC")) {
		t.Fatalf("append should inherit parent instructions: %s", appendBody)
	}
	responseChunk(t, id, protocol, 3, `{"type":"response.failed","response":{"id":"never-started"}}`)
	responseChunk(t, id, protocol, 4, `{"type":"response.created","response":{"id":"r2","previous_response_id":"r1"}}`)
	frame := `{"type":"response.output_text.delta","response_id":"r2","delta":"aliasA aliasB aliasC"}`
	out := responseChunk(t, id, protocol, 5, frame)
	requireJSONEqual(t, out.Body, strings.Replace(frame, "aliasA aliasB aliasC", "old aliasB next", 1))
}

func TestMatcherLongestNonCascadingAndHitSet(t *testing.T) {
	rules := []compiledRule{{"abacus", "X"}, {"ab", "Z"}, {"a", "Q"}, {"aba", "ab"}, {"abcdef", "L"}, {"世界", "S"}, {"世纪", "T"}}
	m := newMatcher(rules)
	var hits []string
	out := m.replace("a ab aba abacus abcdef 世界世纪ab!", func(r compiledRule) { hits = append(hits, r.request) })
	if want := "Q Z ab X L STZ!"; out != want {
		t.Fatalf("got %q, want %q", out, want)
	}
	if want := []string{"a", "ab", "aba", "abacus", "abcdef", "世界", "世纪", "ab"}; !reflect.DeepEqual(hits, want) {
		t.Fatalf("hits %v", hits)
	}
}
