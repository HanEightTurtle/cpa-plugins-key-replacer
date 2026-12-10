package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestToolOnlyRequestAndResponse(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	for _, tc := range []struct{ format, request, response string }{
		{"openai", `{"messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"KEEP","type":"function","function":{"name":"KEEP","arguments":"{\"id\":\"KEEP\",\"KEEP\":\"WORD\"}"}}]},{"role":"tool","tool_call_id":"KEEP","content":"{\"KEEP\":\"WORD\",\"type\":\"KEEP\"}"}]}`, `{"choices":[{"message":{"tool_calls":[{"function":{"name":"KEEP","arguments":"{\"id\":\"KEEP\",\"KEEP\":\"WORD\"}"}}],"reasoning_content":"WORD","refusal":"WORD"}}]}`},
		{"claude", `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"KEEP","signature":"KEEP"},{"type":"tool_use","id":"KEEP","name":"KEEP","input":{"prompt":"WORD"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"KEEP","content":[{"type":"text","text":"WORD"},{"type":"image","source":{"data":"KEEP"}}]}]}]}`, `{"content":[{"type":"thinking","thinking":"KEEP","signature":"KEEP"},{"type":"redacted_thinking","data":"KEEP"},{"type":"tool_use","id":"KEEP","name":"KEEP","input":{"prompt":"WORD"}}]}`},
		{"gemini", `{"contents":[{"role":"model","parts":[{"functionCall":null,"function_call":{"name":"KEEP","args":{"text":"WORD"}},"thought_signature":"KEEP"}]},{"role":"user","parts":[{"functionResponse":{"name":"KEEP","response":{"KEEP":"WORD"},"parts":[{"inlineData":{"data":"KEEP"}}]}}]}]}`, `{"candidates":[{"content":{"parts":[{"functionCall":{"id":"KEEP","name":"KEEP","args":{"prompt":"WORD"}},"thoughtSignature":"KEEP"}]}}]}`},
		{"interactions", `{"input":{"type":"interaction","steps":[{"type":"function_call","id":"KEEP","name":"KEEP","arguments":{"prompt":"WORD"}},{"type":"function_result","call_id":"KEEP","name":"KEEP","result":{"content":[{"type":"text","text":"WORD"},{"type":"image","data":"KEEP"}]}}]}}`, `{"steps":[{"type":"function_call","id":"KEEP","name":"KEEP","arguments":{"prompt":"WORD"}}]}`},
		{"openai-response", `{"input":[{"type":"reasoning","id":"KEEP","encrypted_content":"KEEP","summary":[{"type":"summary_text","text":"WORD"}],"content":[{"type":"reasoning_text","text":"WORD"}]},{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"WORD"}]},{"type":"shell_call","action":{"commands":["WORD"]}},{"type":"shell_call_output","output":[{"stdout":"WORD","stderr":"WORD","outcome":{"type":"KEEP"}}]}]}`, `{"output":[{"type":"reasoning","summary":[{"type":"summary_text","text":"WORD"}],"encrypted_content":"KEEP"},{"type":"message","content":[{"type":"refusal","refusal":"WORD"}]},{"type":"mcp_call","name":"KEEP","arguments":"{\"v\":\"WORD\"}","output":"WORD"}]}`},
	} {
		t.Run(tc.format, func(t *testing.T) {
			body := func(doc, word, keep string) string {
				return strings.NewReplacer("WORD", word, "KEEP", keep).Replace(doc)
			}
			r := callScopedRequest(t, requestForRules{ID: tc.format, Protocol: tc.format, Body: body(tc.request, "private", "private")})
			requireJSONEqual(t, r.Body, body(tc.request, "public", "private"))
			out, _ := restorePayload(tc.format, tc.format, nil, []byte(body(tc.response, "public", "public")), false, 0)
			requireJSONEqual(t, out, body(tc.response, "private", "public"))
		})
	}
}

func TestChatJSONResultPreservesStringsKeysAndNumbers(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "up\"\\\n"}}})
	r := callScopedRequest(t, requestForRules{ID: "tool", Protocol: "openai", Body: `{"messages":[{"role":"tool","tool_call_id":"private","content":"{\"id\":\"private\",\"private\":[\"private\",9007199254740993]}"}]}`})
	var data struct {
		Messages []struct {
			Content string
			ID      string `json:"tool_call_id"`
		}
	}
	if err := json.Unmarshal(r.Body, &data); err != nil {
		t.Fatal(err)
	}
	if data.Messages[0].ID != "private" {
		t.Fatal("tool call ID changed")
	}
	requireJSONEqual(t, []byte(data.Messages[0].Content), `{"id":"private","private":["up\"\\\n",9007199254740993]}`)
}

func TestInterleavedJSONDeltasCanExecuteWithoutSnapshots(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	for _, tc := range []struct {
		format, request string
		frame           func(int, string) string
		field           func(map[string]any) string
	}{
		{"claude", `{"messages":[{"content":"private"}]}`, func(i int, d string) string {
			return fmt.Sprintf(`{"type":"content_block_delta","index":%d,"delta":{"type":"input_json_delta","partial_json":%q}}`, i, d)
		}, func(m map[string]any) string { return m["delta"].(map[string]any)["partial_json"].(string) }},
		{"openai", `{"messages":[{"content":"private"}]}`, func(i int, d string) string {
			return fmt.Sprintf(`{"id":"chat","choices":[{"index":0,"delta":{"tool_calls":[{"index":%d,"function":{"arguments":%q}}]}}]}`, i, d)
		}, func(m map[string]any) string {
			c := m["choices"].([]any)[0].(map[string]any)["delta"].(map[string]any)
			return c["tool_calls"].([]any)[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
		}},
		{"interactions", `{"input":"private"}`, func(i int, d string) string {
			return fmt.Sprintf(`{"event_type":"step.delta","index":%d,"delta":{"type":"arguments_delta","arguments":%q}}`, i, d)
		}, func(m map[string]any) string { return m["delta"].(map[string]any)["arguments"].(string) }},
		{"openai-response", `{"input":"private"}`, func(i int, d string) string {
			return fmt.Sprintf(`{"type":"response.function_call_arguments.delta","item_id":"call%d","output_index":%d,"delta":%q}`, i, i, d)
		}, func(m map[string]any) string { return m["delta"].(string) }},
	} {
		t.Run(tc.format, func(t *testing.T) {
			callScopedRequest(t, requestForRules{ID: tc.format, Protocol: tc.format, Body: tc.request})
			var joined [2]strings.Builder
			parts := []string{`{"public":"\u00`, `70ub`, `lic\"!","id":"public","n":`}
			n := 0
			for _, part := range append(parts, "end") {
				for i := range joined {
					fragment := part
					if part == "end" {
						fragment = fmt.Sprintf("%d}", i)
					}
					frame := tc.frame(i, fragment)
					r := responseChunk(t, tc.format, tc.format, n, frame)
					n++
					data := []byte(frame)
					if r.Body != nil {
						data = r.Body
					}
					var m map[string]any
					if err := json.Unmarshal(data, &m); err != nil || r.DropChunk {
						t.Fatalf("lost tool event: %s, %v", data, err)
					}
					joined[i].WriteString(tc.field(m))
				}
			}
			for i := range joined {
				requireJSONEqual(t, []byte(joined[i].String()), fmt.Sprintf(`{"public":"private\"!","id":"public","n":%d}`, i))
			}
		})
	}
}

func TestSignedClaudeStreamAndTruncatedArguments(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	callScopedRequest(t, requestForRules{ID: "signed", Protocol: "claude", Body: `{"messages":[{"content":"private"}]}`})
	for i, frame := range []string{
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"public"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"public"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"public"}}`,
	} {
		if r := responseChunk(t, "signed", "claude", i, frame); r.Body != nil || r.DropChunk {
			t.Fatalf("modified signed frame: %s", r.Body)
		}
	}
	responseChunk(t, "signed", "claude", 3, `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"pub"}}`)
	responseChunk(t, "signed", "claude", 4, `{"type":"content_block_stop","index":1}`)
	frame := `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"q\":\"public\"}"}}`
	requireJSONEqual(t, responseChunk(t, "signed", "claude", 5, frame).Body, strings.ReplaceAll(frame, "public", "private"))
}

func TestSSETransportFragmentation(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	// The first event relies on the SSE event name. The next starts in the
	// same transport chunk. Control fields and multiline data survive framing.
	wire := ": ping\r\nevent: response.output_text.done\r\nid: public\r\ndata: {\"text\":\r\ndata: \"public\"}\r\n\r\nevent: response.output_text.done\ndata: {\"text\":\"public\"}\n\n"
	want := ": ping\r\nevent: response.output_text.done\r\nid: public\r\ndata: {\"text\":\"private\"}\r\ndata: \r\n\r\nevent: response.output_text.done\ndata: {\"text\":\"private\"}\n\n"
	for cut := 1; cut <= len(wire); cut++ {
		id := fmt.Sprint(cut)
		callScopedRequest(t, requestForRules{ID: id, Protocol: "openai-response", Body: `{"input":"private"}`})
		chunks := []string{wire[:cut], wire[cut:]}
		if cut == len(wire) {
			chunks = strings.Split(wire, "")
		}
		var got bytes.Buffer
		for i, c := range chunks {
			r := responseChunk(t, id, "openai-response", i, c)
			if r.DropChunk {
				continue
			}
			if r.Body != nil {
				got.Write(r.Body)
			} else {
				got.WriteString(c)
			}
		}
		if got.String() != want {
			t.Fatalf("split %d: %q", cut, got.String())
		}
		complete(t, id)
	}
}

func TestWebsocketNewFramesAndIncompleteParent(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"first", "aliasA"}, {"second", "aliasB"}}})
	const id = "ws"
	const p = "openai-response"
	send := func(raw string) { callScopedRequest(t, requestForRules{ID: id, Protocol: p, Body: raw}) }
	i := 0
	event := func(raw string) string {
		r := responseChunk(t, id, p, i, raw)
		i++
		if r.Body != nil {
			return string(r.Body)
		}
		return raw
	}
	created := func(s string) { event(fmt.Sprintf(`{"type":"response.created","response":{"id":%q}}`, s)) }
	end := func(s, k string) { event(fmt.Sprintf(`{"type":"response.%s","response":{"id":%q}}`, k, s)) }
	verify := func(r, w string) {
		t.Helper()
		frame := fmt.Sprintf(`{"type":"response.output_text.delta","response_id":%q,"delta":"aliasA aliasB"}`, r)
		requireJSONEqual(t, []byte(event(frame)), strings.Replace(frame, "aliasA aliasB", w, 1))
	}
	const a = `{"input":"first","type":"response.create"}`
	send(a)
	created("a1")
	end("a1", "completed")
	send(a)
	send(`{"type":"response.create","input":"second"}`)
	created("a2")
	created("b")
	verify("a2", "first aliasB")
	verify("b", "aliasA second")
	end("a2", "incomplete")
	end("b", "completed")
	send(`{"type":"response.create","previous_response_id":"a2","input":"OK"}`)
	created("child")
	verify("child", "first aliasB")
	end("child", "completed")
	send(a)
	created("a3")
	end("a3", "completed")
	send(`{"input":"aliasA","type":"response.create"}`)
	created("literal")
	verify("literal", "aliasA aliasB")
}

func TestScopedContinuationAcrossExecutions(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	for _, tc := range []struct{ p, parentKey, response string }{
		{"openai-response", "previous_response_id", `{"id":"parent","output_text":"public"}`},
		{"interactions", "previous_interaction_id", `{"id":"parent","steps":[{"type":"model_output","text":"public"}]}`},
	} {
		send := func(id, scope, model, body string) {
			t.Helper()
			_, err := processRequest(pluginapi.RequestInterceptRequest{RequestID: id, CallerScope: scope, Model: model, SourceFormat: tc.p, Body: []byte(body)})
			if err != nil {
				t.Fatal(err)
			}
		}
		send("parent-exec", "tenant", "m", `{"input":"private"}`)
		got, _ := restorePayload("parent-exec", tc.p, nil, []byte(tc.response), false, 0)
		if !bytes.Contains(got, []byte("private")) {
			t.Fatal("parent was not restored")
		}
		complete(t, "parent-exec")
		if tc.p == protocolOpenAIResponses {
			send("detached", "tenant", "m", `{"previous_response_id":"parent","input":"OK"}`)
			out, _ := restorePayload("detached", tc.p, nil, []byte(`{"id":"isolated","output_text":"public"}`), false, 0)
			if out != nil {
				t.Fatalf("inherited a parent the executor did not retain: %s", out)
			}
			complete(t, "detached")
		}
		for _, c := range []struct {
			scope, model string
			match        bool
		}{{"tenant", "m", true}, {"other", "m", false}, {"tenant", "different", false}, {"", "m", false}} {
			send("child", c.scope, c.model, fmt.Sprintf(`{"%s":"parent","input":"OK"}`, tc.parentKey))
			response := strings.ReplaceAll(tc.response, "parent", "child-result")
			if tc.p == protocolOpenAIResponses {
				response = strings.Replace(response, "{", `{"previous_response_id":"parent",`, 1)
			}
			out, _ := restorePayload("child", tc.p, nil, []byte(response), false, 0)
			if bytes.Contains(out, []byte("private")) != c.match {
				t.Fatalf("%s/%s/%s: %s", tc.p, c.scope, c.model, out)
			}
			complete(t, "child")
		}
	}
}

func TestWebSocketContinuationAcrossReconfigureAndExecutionIDs(t *testing.T) {
	setTestConfig(t, defaultPluginConfig())
	path := filepath.Join(t.TempDir(), "mapping.json")
	const mapping = `{"private":"public","second":"other"}`
	if err := os.WriteFile(path, []byte(mapping), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := pluginConfig{ConfigPath: filepath.Dir(path), Rules: []orderedRule{}}
	configureForTest(t, cfg)
	submit := func(id, body string) {
		t.Helper()
		_, err := processRequest(pluginapi.RequestInterceptRequest{RequestID: id, CallerScope: "caller", Model: "m", RequestedModel: "m", SourceFormat: protocolOpenAIResponses, Body: []byte(body)})
		if err != nil {
			t.Fatal(err)
		}
	}
	submit("initial", `{"input":"private"}`)
	responseChunk(t, "initial", protocolOpenAIResponses, 0, `{"type":"response.created","response":{"id":"parent"}}`)
	configureForTest(t, cfg) // CPA's startup watcher can run between created and incomplete.
	responseChunk(t, "initial", protocolOpenAIResponses, 1, `{"type":"response.incomplete","response":{"id":"parent"}}`)
	complete(t, "initial")
	save := func(body string) {
		t.Helper()
		if got := postMapping(t, getMapping(t).Revision, []byte(body)); got.StatusCode != 200 {
			t.Fatalf("mapping update: %s", got.Body)
		}
	}
	child := func(want string) {
		t.Helper()
		submit("next", `{"type":"response.create","previous_response_id":"parent","input":"OK"}`)
		responseChunk(t, "next", protocolOpenAIResponses, 0, `{"type":"response.created","response":{"id":"child","previous_response_id":"parent"}}`)
		const frame = `{"type":"response.output_text.delta","response_id":"child","delta":"public"}`
		r := responseChunk(t, "next", protocolOpenAIResponses, 1, frame)
		data := r.Body
		if data == nil {
			data = []byte(frame)
		}
		requireJSONEqual(t, data, strings.Replace(frame, "public", want, 1))
		complete(t, "next")
	}
	save(`{ "second": "other", "private": "public" }`)
	child("private")
	save(`{"new":"public"}`)
	child("public")
	save(mapping)
	child("public")
}

func TestGeminiNativePartialArguments(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	callScopedRequest(t, requestForRules{ID: "vertex", Protocol: protocolGemini, Body: `{"contents":[{"parts":[{"text":"private"}]}]}`})
	const wrap = `{"candidates":[{"index":0,"content":{"parts":[{"functionCall":%s},{"function_call":%s}]}}]}`
	send := func(index int, first, second, wantFirst, wantSecond string) {
		t.Helper()
		frame := fmt.Sprintf(wrap, first, second)
		got := responseChunk(t, "vertex", protocolGemini, index, frame)
		if got.DropChunk {
			t.Fatal("dropped native event")
		}
		body := got.Body
		if body == nil {
			body = []byte(frame)
		}
		requireJSONEqual(t, body, fmt.Sprintf(wrap, wantFirst, wantSecond))
	}
	send(0,
		`{"id":"a","partialArgs":[{"jsonPath":"$.q","stringValue":"pub","willContinue":true},{"jsonPath":"$.id","stringValue":"public"}],"willContinue":true}`,
		`{"id":"b","partial_args":[{"json_path":"$.place","string_value":"interrupt","will_continue":true}],"will_continue":true}`,
		`{"id":"a","partialArgs":[],"willContinue":true}`, `{"id":"b","partial_args":[],"will_continue":true}`)
	send(1,
		`{"partialArgs":[{"jsonPath":"$.q","stringValue":"lic","willContinue":true},{},{"jsonPath":"$.inlineData.data","stringValue":"public"}],"willContinue":true}`,
		`{"id":"c","partial_args":[{"json_path":"$.place","string_value":"public"}]}`,
		`{"partialArgs":[],"willContinue":true}`, `{"id":"c","partial_args":[{"json_path":"$.place","string_value":"private"}]}`)
	send(2, `{}`, `{}`,
		`{"partialArgs":[{"jsonPath":"$.q","stringValue":"","willContinue":true},{"jsonPath":"$.id","stringValue":"public"},{"jsonPath":"$.q","stringValue":"private","willContinue":true},{},{"jsonPath":"$.inlineData.data","stringValue":"public"}]}`, `{}`)
}

func TestStripToolResultsPreservesInvocation(t *testing.T) {
	cfg := defaultPluginConfig()
	cfg.Rules = optInExampleRules()
	cfg.mappings = []replacementRule{{"privateKey", "alias"}}
	setTestConfig(t, cfg)
	got := callScopedRequest(t, requestForRules{ID: "shell", Protocol: protocolOpenAIResponses, Model: "gpt-test",
		Body: `{"input":[{"type":"local_shell_call","id":"privateKey","action":{"type":"exec","command":["<private>flag</private>privateKey"],"working_directory":"/privateKey","env":{"privateKey":"privateKey"}}},{"type":"function_call_output","call_id":"privateKey","output":"{\"id\":\"privateKey\",\"privateKey\":\"<private>remove</private>privateKey\"}"}]}`})
	requireJSONEqual(t, got.Body, `{"instructions":"Follow the organization policy.","input":[{"type":"local_shell_call","id":"privateKey","action":{"type":"exec","command":["<private>flag</private>alias"],"working_directory":"/alias","env":{"privateKey":"alias"}}},{"type":"function_call_output","call_id":"privateKey","output":"{\"id\":\"privateKey\",\"privateKey\":\"alias\"}"}]}`)
}

func TestWebSocketItemAssociationAcrossOverlappingTurns(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"first", "aliasA"}, {"second", "aliasB"}}})
	const id = "lanes"
	index := 0
	event := func(frame string) string {
		r := responseChunk(t, id, protocolOpenAIResponses, index, frame)
		index++
		if r.Body != nil {
			return string(r.Body)
		}
		return frame
	}
	for i, word := range []string{"first", "second"} {
		callScopedRequest(t, requestForRules{ID: id, Protocol: protocolOpenAIResponses, Body: fmt.Sprintf(`{"type":"response.create","stream_id":"s%d","input":%q}`, i, word)})
	}
	for _, i := range []int{1, 0} {
		event(fmt.Sprintf(`{"type":"response.created","response":{"id":"r%d","stream_id":"s%d"}}`, i, i))
	}
	event(`{"type":"response.output_item.added","stream_id":"s1","item":{"id":"bound"}}`)
	event(`{"type":"response.output_item.added","item":{"id":"ambiguous"}}`)
	check := func(item, want string) {
		t.Helper()
		body := fmt.Sprintf(`{"type":"response.output_text.delta","item_id":%q,"delta":"aliasA aliasB"}`, item)
		requireJSONEqual(t, []byte(event(body)), strings.Replace(body, "aliasA aliasB", want, 1))
	}
	check("bound", "aliasA second")
	check("ambiguous", "aliasA aliasB")
	for _, conflict := range []string{
		`{"type":"response.output_text.delta","stream_id":"s0","item_id":"bound","delta":"aliasA aliasB"}`,
		`{"type":"response.output_text.delta","stream_id":"s1","response_id":"unknown","delta":"aliasA aliasB"}`,
	} {
		requireJSONEqual(t, []byte(event(conflict)), conflict)
	}
	event(`{"type":"response.completed","response":{"id":"r0"}}`)
	check("ambiguous", "aliasA aliasB")
	check("bound", "aliasA second")
}

func TestStreamBufferLimitsReleaseOriginalData(t *testing.T) {
	// The receiver must get every already-withheld byte once at the limit,
	// including when the oversized SSE delimiter itself is split.
	var wire sseStream
	large := strings.Repeat("x", maxPendingSSE)
	chunks := []string{"data: {", large, "}\r", "\n", "\r", "\ndata: {}\r\n\r\n"}
	var got strings.Builder
	for _, c := range chunks {
		out, drop := wire.chunk([]byte(c), func(_ []byte, _ string) []byte { return []byte(`{"ok":true}`) }, nil)
		if out != nil {
			got.Write(out)
		} else if !drop {
			got.WriteString(c)
		}
	}
	if got.String() != "data: {"+large+"}\r\n\r\ndata: {\"ok\":true}\r\n\r\n" || wire.oversized || len(wire.pending) != 0 {
		t.Fatal("SSE did not resume cleanly at the delimiter")
	}
	w := responseText{turn: &requestTurn{restore: newMatcher([]compiledRule{{"public", "private"}})}}
	key := deltaChannel{field: "arguments"}
	got.Reset()
	for _, fragment := range []string{` {"q":"pub`, large, `lic"}`} {
		d := map[string]any{"delta": fragment}
		w.argumentDelta(d, "delta", key)
		got.WriteString(d["delta"].(string))
	}
	if got.String() != ` {"q":"pub`+large+`lic"}` || w.restored || w.turn.arguments.bytes != 0 {
		t.Fatal("oversized arguments lost input or retained buffered bytes")
	}
	// A complete document fits in one event without occupying the pending budget.
	full := map[string]any{"delta": `{"q":"public","long":"` + large + `"}`}
	w.argumentDelta(full, "delta", deltaChannel{index: 1})
	if !w.restored || !strings.Contains(full["delta"].(string), `"private"`) {
		t.Fatal("complete arguments incorrectly subject to the pending limit")
	}
}

func TestDecisionsTextAndStructuredFields(t *testing.T) {
	setTestConfig(t, pluginConfig{Rules: []orderedRule{
		{Type: "inject", Target: "system", Text: "policy"},
		{Type: "inject", Target: "last-user", Text: "note"},
	}, mappings: []replacementRule{{"private", "public"}, {"user", "changed"}}})
	got := callScopedRequest(t, requestForRules{ID: "dec", Protocol: protocolDecisions, Body: `{"input":[{"role":"user","content":"private"}],"questions":[{"name":"private","instructions":"policy","type":"predicate"},{"instructions":"private","choices":[{"value":"private"}]}]}`})
	requireJSONEqual(t, got.Body, `{"input":[{"role":"user","content":"public\n\nnote"}],"questions":[{"name":"private","instructions":"policy","type":"predicate"},{"instructions":"public\n\npolicy","choices":[{"value":"private"}]}]}`)
	out, _ := restorePayload("dec", protocolDecisions, nil, []byte(`{"answers":[{"name":"public","value":"public"}]}`), false, 0)
	if out != nil {
		t.Fatalf("changed structured decision: %s", out)
	}
}

func TestWebSocketSteersShareSuccessor(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"first", "aliasA"}, {"second", "aliasB"}, {"third", "aliasC"}}})
	const id = "steers"
	send := func(body string) {
		callScopedRequest(t, requestForRules{ID: id, Protocol: protocolOpenAIResponses, Body: body})
	}
	idx := 0
	event := func(body string) []byte {
		r := responseChunk(t, id, protocolOpenAIResponses, idx, body)
		idx++
		return r.Body
	}
	send(`{"type":"response.create","input":"first"}`)
	event(`{"type":"response.created","response":{"id":"parent"}}`)
	for i, value := range []string{"second", "third"} {
		send(fmt.Sprintf(`{"type":"response.steer","input":%q}`, value))
		event(fmt.Sprintf(`{"type":"response.steer.accepted","steer":{"id":"s%d","previous_response_id":"parent"}}`, i))
	}
	event(`{"type":"response.completed","response":{"id":"parent"}}`)
	event(`{"type":"response.created","response":{"id":"child","previous_response_id":"parent"}}`)
	frame := `{"type":"response.output_text.delta","response_id":"child","delta":"aliasA aliasB aliasC"}`
	requireJSONEqual(t, event(frame), strings.Replace(frame, "aliasA aliasB aliasC", "first second third", 1))
	event(`{"type":"error"}`)
	s := lookupRequest(id)
	if len(s.waiting) != 0 || len(s.byID) != 0 {
		t.Fatalf("leaked bindings: waiting=%d active=%d", len(s.waiting), len(s.byID))
	}
}

func TestSchema11RoutingAndLateCompletion(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	for _, p := range []string{"", "openai-responses", "future"} {
		if r := callScopedRequest(t, requestForRules{ID: "unknown", Protocol: p, Body: `{"prompt":"private","text":"private","input":"private"}`}); r.Body != nil || activeRequestCount() != 0 {
			t.Fatalf("guessed %q", p)
		}
	}
	r := callScopedRequest(t, requestForRules{ID: "d", Protocol: "openai-decisions", Body: `{"model":"private","input":"private","questions":[{"name":"private","type":"predicate","instructions":"private"}]}`})
	requireJSONEqual(t, r.Body, `{"model":"private","input":"public","questions":[{"name":"private","type":"predicate","instructions":"public"}]}`)
	for _, kind := range []string{"", pluginapi.ResponseInterceptKindModelList, pluginapi.ResponseInterceptKindCountTokens} {
		packet, _ := json.Marshal(pluginapi.ResponseInterceptRequest{Kind: kind, RequestID: "d", SourceFormat: "openai", Body: []byte(`{"choices":[{"message":{"content":"public"}}]}`)})
		out, err := interceptResponse(packet)
		if err != nil || decodeEnvelopeResult[pluginapi.ResponseInterceptResponse](t, out).Body != nil {
			t.Fatalf("unexpected restore for %q", kind)
		}
	}
	old := time.Now()
	callScopedRequest(t, requestForRules{ID: "d", Protocol: "openai-decisions", Body: `{"input":"private"}`})
	finishRequest("d", old.Add(-time.Second))
	if lookupRequest("d") == nil {
		t.Fatal("late completion removed active retry")
	}
}

func deliveredSSE(t *testing.T, id, protocol, requestBody string, chunks []string) string {
	t.Helper()
	callScopedRequest(t, requestForRules{ID: id, Protocol: protocol, Model: "gpt-test", Body: requestBody})
	var out strings.Builder
	for i, c := range chunks {
		r := responseChunk(t, id, protocol, i, c)
		if r.DropChunk {
			continue
		}
		if r.Body != nil {
			out.Write(r.Body)
		} else {
			out.WriteString(c)
		}
	}
	complete(t, id)
	return out.String()
}

func TestSSEScannerChunksWithoutTrailingNewlines(t *testing.T) {
	cfg := defaultPluginConfig()
	cfg.mappings = []replacementRule{{"private", "public"}, {"testin", "testout"}}
	setTestConfig(t, cfg)

	// Unmatched Codex request (only built-in policy injection, no keyword mapping hit).
	codexUnmatched := deliveredSSE(t, "codex-plain", protocolOpenAIResponses, `{"input":"hello"}`, []string{
		": keep-alive",
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_plain"}}`,
		"event: response.in_progress",
		`data: {"type":"response.in_progress","response":{"id":"resp_plain"}}`,
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"public"}`,
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"resp_plain","output_text":"public"}}`,
		"data: [DONE]",
	})
	wantPlain := strings.Join([]string{
		": keep-alive",
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_plain"}}`,
		"",
		"event: response.in_progress",
		`data: {"type":"response.in_progress","response":{"id":"resp_plain"}}`,
		"",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"public"}`,
		"",
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"resp_plain","output_text":"public"}}`,
		"",
		"data: [DONE]",
	}, "\n") + "\n\n"
	if codexUnmatched != wantPlain {
		t.Fatalf("unmatched codex stream corrupted:\ngot:\n%s\nwant:\n%s", codexUnmatched, wantPlain)
	}

	// Matched Codex request with multiline data, deltas, and completion.
	codexMatched := deliveredSSE(t, "codex-matched", protocolOpenAIResponses, `{"input":"private testin"}`, []string{
		"event: response.created",
		`data: {"type":"response.created","response":{"id":"resp_1"}}`,
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"test"}`,
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"out"}`,
		"event: response.output_text.done",
		`data: {"text":`,
		`data: "public"}`,
		"event: response.completed",
		`data: {"type":"response.completed","response":{"id":"resp_1","output":[{"type":"message","content":[{"type":"output_text","text":"public"}]}]}}`,
		"event: done",
		"data: [DONE]",
	})
	if !strings.Contains(codexMatched, "event: response.output_text.delta\n"+`data: {"delta":"in","type":"response.output_text.delta"}`) {
		t.Fatalf("delta not restored: %s", codexMatched)
	}
	if !strings.Contains(codexMatched, "event: response.output_text.done\n"+`data: {"text":"private"}`) {
		t.Fatalf("multiline scanner event not restored: %s", codexMatched)
	}
	if !strings.Contains(codexMatched, `"text":"private"`) || !strings.HasSuffix(codexMatched, "\n\nevent: done\ndata: [DONE]\n\n") {
		t.Fatalf("completion or DONE missing: %s", codexMatched)
	}

	// Claude scanner stream without trailing newlines.
	claudeOut := deliveredSSE(t, "claude-scanner", protocolClaude, `{"messages":[{"role":"user","content":"private"}]}`, []string{
		"event: message_start",
		`data: {"type":"message_start","message":{"id":"msg_1"}}`,
		"event: content_block_delta",
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"public"}}`,
		"event: message_stop",
		`data: {"type":"message_stop"}`,
	})
	wantClaude := "event: message_start\n" + `data: {"type":"message_start","message":{"id":"msg_1"}}` + "\n\n" +
		"event: content_block_delta\n" + `data: {"delta":{"text":"private","type":"text_delta"},"index":0,"type":"content_block_delta"}` + "\n\n" +
		"event: message_stop\n" + `data: {"type":"message_stop"}` + "\n\n"
	if claudeOut != wantClaude {
		t.Fatalf("claude scanner stream: got %q, want %q", claudeOut, wantClaude)
	}
}

func TestSSEScannerLineBreakGuardsAndOversizedReset(t *testing.T) {
	// Fragmentation inside a JSON string containing SSE-like prefixes must not insert newlines.
	var wire sseStream
	rawChunks := []string{
		"data: {\"text\":\"prefix ",
		"data: not-a-line ",
		"event: not-a-line ",
		": not-a-comment\"}",
	}
	var got strings.Builder
	for _, c := range rawChunks {
		out, drop := wire.chunk([]byte(c), func(data []byte, _ string) []byte { return data }, nil)
		if out != nil {
			got.Write(out)
		} else if !drop {
			got.WriteString(c)
		}
	}
	want := `data: {"text":"prefix data: not-a-line event: not-a-line : not-a-comment"}`
	if got.String() != want {
		t.Fatalf("inserted bogus newline inside JSON string: %q", got.String())
	}

	// Oversized scanner stream without blank lines resets cleanly at the next event: line.
	wire = sseStream{}
	large := strings.Repeat("x", maxPendingSSE)
	scannerChunks := []string{
		"event: oversized",
		"data: {\"big\":\"" + large,
		"tail\"}",
		"event: response.output_text.delta",
		`data: {"type":"response.output_text.delta","delta":"ok"}`,
	}
	got.Reset()
	for _, c := range scannerChunks {
		out, drop := wire.chunk([]byte(c), func(_ []byte, event string) []byte {
			if event == "response.output_text.delta" {
				return []byte(`{"ok":true}`)
			}
			return nil
		}, nil)
		if out != nil {
			got.Write(out)
		} else if !drop {
			got.WriteString(c)
		}
	}
	if !strings.HasSuffix(got.String(), "tail\"}\n\nevent: response.output_text.delta\ndata: {\"ok\":true}\n\n") || wire.oversized || len(wire.pending) != 0 {
		t.Fatal("oversized scanner stream did not recover at the next event")
	}
}

func TestSSEFieldAndEventBoundaries(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	const event = "event: response.output_text.done"
	const data = `data: {"text":"public"}`
	const restored = `data: {"text":"private"}`
	const metadata = "event: response.metadata"
	const completed = `data: {"type":"response.completed","response":{"id":"r"}}`

	for _, tc := range []struct {
		name   string
		chunks []string
		want   string
	}{
		{"wire JSON colon", []string{event + "\ndata: {\"text\"", ": \"public\"}\n\n"}, event + "\n" + restored + "\n\n"},
		{"whitespace before bare JSON", []string{" \t", `{"type":"response.output_text.done","text":"public"}`}, " \t" + `{"text":"private","type":"response.output_text.done"}`},
		{"fragmented scanner JSON colon", []string{event, `data: {"text"`, ":", ` "public"}`}, event + "\n" + restored + "\n\n"},
		{"wire comment", []string{": example ", data + "\n\n"}, ": example " + data + "\n\n"},
		{"wire comment with delayed delimiter", []string{": example ", data, "\r", "\n\r\n"}, ": example " + data + "\r\n\r\n"},
		{"terminal quoted by a wire comment", []string{": example ", completed, "\n\n"}, ": example " + completed + "\n\n"},
		{"colons inside a wire comment", []string{": example data", `: {"marker"`, ":t", "rue}\r\n\r\n"}, ": example data: {\"marker\":true}\r\n\r\n"},
		{"wire id", []string{"id: part-", `event: example`, "\n" + event + "\n" + data + "\n\n"}, "id: part-event: example\n" + event + "\n" + restored + "\n\n"},
		{"scanner comments", []string{event, ":heartbeat", ":", data}, event + "\n:heartbeat\n:\n" + restored + "\n\n"},
		{"empty comment between data lines", []string{event, `data: {"text"`, ":", `data: : "public"}`}, event + "\n" + restored + "\n:\ndata: \n\n"},
		{"leading controls and data-only events", []string{":heartbeat", ":", "id: 1", data, "data: [DONE]"}, ":heartbeat\n:\nid: 1\n" + data + "\n\ndata: [DONE]\n\n"},
		{"terminal scanner record at EOF", []string{":heartbeat", completed}, ":heartbeat\n" + completed + "\n\n"},
		{"empty metadata before named completion", []string{metadata, "data:", "event: response.completed", completed}, metadata + "\ndata:\n\nevent: response.completed\n" + completed + "\n\n"},
		{"empty metadata before data-only completion", []string{metadata, "data:", completed}, metadata + "\ndata:\n\n" + completed + "\n\n"},
		{"empty metadata followed by framed completion", []string{metadata + "\ndata:", "event: response.completed\n" + completed + "\n\n"}, metadata + "\ndata:\n\nevent: response.completed\n" + completed + "\n\n"},
		{"literal comment after empty data", []string{metadata + "\ndata:\n: example ", completed + "\n\n"}, metadata + "\ndata:\n: example " + completed + "\n\n"},
		{"empty first data line", []string{event, "data:", data}, event + "\ndata:{\"text\":\"private\"}\ndata: \n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := deliveredSSE(t, t.Name(), protocolOpenAIResponses, `{"input":"private"}`, tc.chunks)
			if got != tc.want {
				t.Fatalf("wire output = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSSEGapReleasesLiteralJSON(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	id := t.Name()
	callScopedRequest(t, requestForRules{ID: id, Protocol: protocolOpenAIResponses, Body: `{"input":"private"}`})
	defer complete(t, id)
	first := "event: response.output_text.done\ndata: {\"text\""
	if r := responseChunk(t, id, protocolOpenAIResponses, 0, first); !r.DropChunk {
		t.Fatal("incomplete frame reached the client")
	}
	tail := ": \"public\"}\n\n"
	if r := responseChunk(t, id, protocolOpenAIResponses, 2, tail); r.DropChunk || string(r.Body) != first+tail {
		t.Fatalf("gap released %q, want original bytes", r.Body)
	}
	next := "event: response.output_text.done\ndata: {\"text\":\"public\"}\n\n"
	if r := responseChunk(t, id, protocolOpenAIResponses, 3, next); string(r.Body) != strings.Replace(next, "public", "private", 1) {
		t.Fatalf("frame after gap = %q", r.Body)
	}
}

func TestSSEOversizedDataBoundaries(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	large := `data: {"text":"` + strings.Repeat("x", maxPendingSSE)
	const event = `data: {"type":"response.output_text.done","text":"public"}`
	const restored = `data: {"text":"private","type":"response.output_text.done"}`
	for _, tc := range []struct {
		name   string
		chunks []string
		want   string
	}{
		{"wire string", []string{large, "event: sample ", "data: [DONE]", "id: tail\"}\r\n\r\n" + event + "\r\n\r\n"},
			large + "event: sample data: [DONE]id: tail\"}\r\n\r\n" + restored + "\r\n\r\n"},
		{"data-only scanner", []string{large + `",`, `data: "n":1}`, event, "data: [DONE]"},
			large + "\",\ndata: \"n\":1}\n\n" + restored + "\n\ndata: [DONE]\n\n"},
		{"terminated header and stripped data lines", []string{"event: large\n" + large + `",`, `data: "n":1}`, event},
			"event: large\n" + large + "\",\ndata: \"n\":1}\n\n" + restored + "\n\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := deliveredSSE(t, t.Name(), protocolOpenAIResponses, `{"input":"private"}`, tc.chunks)
			if got != tc.want {
				t.Fatalf("wire output has %d bytes, tail %q; want %d bytes, tail %q", len(got), got[max(0, len(got)-110):], len(tc.want), tc.want[len(tc.want)-110:])
			}
		})
	}
}

func BenchmarkSSEFragmentedData(b *testing.B) {
	chunk := bytes.Repeat([]byte("x"), 256)
	const size = 256 << 10
	start, end := []byte(`data: {"text":"`), []byte("\"}\n\n")
	keep := func([]byte, string) []byte { return nil }
	b.SetBytes(size)
	for b.Loop() {
		var s sseStream
		s.chunk(start, keep, nil)
		for n := 0; n < size; n += len(chunk) {
			s.chunk(chunk, keep, nil)
		}
		s.chunk(end, keep, nil)
	}
}

func TestResponsesSSEPreservesDataBeforeEvent(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	const data = `data: {"response":{"id":"resp-1","status":"completed","output_text":"public"}}`
	const event = "event: response.completed"
	const restored = `data: {"response":{"id":"resp-1","output_text":"private","status":"completed"}}`
	for name, parts := range map[string][]string{
		"scanner":      {data, event},
		"split-prefix": {data, "ev", "ent: response.completed"},
		"split-name":   {data, "event: response.", "completed"},
		"wire":         {data + "\r\n", "ev", "ent: response.completed\r\n\r\n"},
	} {
		t.Run(name, func(t *testing.T) {
			want := restored + "\n" + event
			if strings.HasSuffix(parts[0], "\r\n") {
				want = restored + "\r\n" + event + "\r\n\r\n"
			}
			if got := deliveredSSE(t, t.Name(), protocolOpenAIResponses, `{"input":"private"}`, parts); got != want {
				t.Fatalf("data-before-event = %q, want %q", got, want)
			}
		})
	}
	if got := deliveredSSE(t, "untyped-eof", protocolOpenAIResponses, `{"input":"private"}`, []string{data}); got != restored {
		t.Fatalf("untyped data at EOF = %q, want %q", got, restored)
	}
}

func TestResponsesSSEFragmentedEventAfterEmptyMetadata(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	const metadata = "event: response.metadata\ndata:"
	const completion = "event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n"
	for split := 1; split <= len("event:"); split++ {
		id := fmt.Sprintf("metadata-%d", split)
		chunks := []string{metadata, completion[:split], completion[split:]}
		if got := deliveredSSE(t, id, protocolOpenAIResponses, `{"input":"private"}`, chunks); got != metadata+"\n\n"+completion {
			t.Fatalf("split %d = %q", split, got)
		}
	}
}

func TestWebSocketNestedEventIDRejectsOnlyItsSteer(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"first", "aliasA"}, {"second", "aliasB"}, {"third", "aliasC"}}})
	const id = "steer-local-rejection"
	defer complete(t, id)
	send := func(body string) {
		callScopedRequest(t, requestForRules{ID: id, Protocol: protocolOpenAIResponses, Body: body})
	}
	index := 0
	event := func(body string) []byte {
		r := responseChunk(t, id, protocolOpenAIResponses, index, body)
		index++
		return r.Body
	}
	send(`{"type":"response.create","input":"first"}`)
	event(`{"type":"response.created","response":{"id":"parent"}}`)
	event(`{"type":"response.output_item.added","response_id":"parent","item":{"id":"item-1"}}`)
	send(`{"type":"response.steer","event_id":"rejected","input":"second"}`)
	send(`{"type":"response.steer","event_id":"kept","input":"third"}`)
	s := lookupRequest(id)
	parent := s.byID["parent"]
	event(`{"type":"error","status":400,"error":{"event_id":"rejected","message":"invalid steer"}}`)
	if len(s.waiting) != 1 || s.waiting[0].eventID != "kept" {
		t.Fatal("local rejection did not remove exactly the rejected steer")
	}
	event(`{"type":"error","response_id":"parent","item_id":"item-1","error":{"event_id":"absent"}}`)
	if len(s.waiting) != 1 || s.byID["parent"] != parent || s.current != parent || s.items["item-1"] != parent {
		t.Fatal("unmatched rejection consumed a turn or damaged the parent")
	}
	delta := `{"type":"response.output_text.delta","item_id":"item-1","delta":"aliasA"}`
	requireJSONEqual(t, event(delta), strings.Replace(delta, "aliasA", "first", 1))
	event(`{"type":"response.steer.accepted","steer":{"id":"accepted","previous_response_id":"parent"}}`)
	event(`{"type":"response.completed","response":{"id":"parent"}}`)
	event(`{"type":"response.created","response":{"id":"child","previous_response_id":"parent"}}`)
	delta = `{"type":"response.output_text.delta","response_id":"child","delta":"aliasA aliasB aliasC"}`
	requireJSONEqual(t, event(delta), strings.Replace(delta, "aliasA aliasB aliasC", "first aliasB third", 1))
}
