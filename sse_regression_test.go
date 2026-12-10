package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func TestResponsesSSEEmptyMetadataBoundaries(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	const empty = "event: response.metadata\ndata:"
	const completed = "data: {\"type\":\"response.completed\"}\n\n"
	const namedCompletion = "event: response.completed\n" + completed
	const lateName = "event: response.completed\n\n"
	const unnamed = `data: {"response":{"id":"r","output_text":"public","status":"completed"}}`
	const private = "event: response.metadata\ndata:\ndata: {\"marker\":\"private metadata\"}\n\n"

	check := func(name string, parts ...string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			got := deliveredSSE(t, t.Name(), protocolOpenAIResponses, `{"input":"private"}`, parts)
			var completions, metadata int
			rewriteSSE([]byte(got), "", func(data []byte, event string) []byte {
				payload := bytes.TrimSpace(data)
				if event == "response.metadata" {
					metadata++
				}
				if len(payload) > 0 && !json.Valid(payload) {
					t.Fatalf("invalid SSE data: %q in %q", payload, got)
				}
				if event == "response.completed" || ssePayloadType(payload) == "response.completed" {
					completions++
				}
				return nil
			})
			if completions != 1 || metadata != 1 {
				t.Fatalf("completion count %d, metadata count %d: %q", completions, metadata, got)
			}
			if strings.Contains(strings.Join(parts, ""), unnamed) && !strings.Contains(got, `"output_text":"private"`) {
				t.Fatalf("lost the restored snapshot: %q", got)
			}
		})
	}
	for cut := 1; cut <= len("event:"); cut++ {
		check(fmt.Sprintf("fragmented-event-%d", cut), empty, namedCompletion[:cut], namedCompletion[cut:])
		check(fmt.Sprintf("unnamed-data-event-%d", cut), empty, unnamed, lateName[:cut], lateName[cut:])
	}
	for cut := 1; cut <= len("data:"); cut++ {
		check(fmt.Sprintf("fragmented-data-%d", cut), empty, completed[:cut], completed[cut:])
	}
	for i, prefix := range []string{"\n", "\r\n", ": keepalive\n", "id: event-42\n", "retry: 1000\n", "x-extra: value\n"} {
		check(fmt.Sprintf("separator-%d", i), empty, prefix+namedCompletion)
		if colon := strings.IndexByte(prefix, ':'); colon >= 0 {
			for cut := 1; cut <= colon; cut++ {
				check(fmt.Sprintf("separator-%d-split-%d", i, cut), empty, prefix[:cut], prefix[cut:]+namedCompletion)
			}
		}
	}
	for i, field := range []string{"id: event-42", "retry: 1000", ": keepalive", "x-extra: value"} {
		for cut := 1; cut <= len(field); cut++ {
			check(fmt.Sprintf("unnamed-then-field-%d-%d", i, cut), empty, unnamed, field[:cut], field[cut:], lateName)
		}
	}
	for i, field := range []string{"", "id: event-42\n", ": keepalive\n"} {
		for cut := 1; cut <= len("event:"); cut++ {
			check(fmt.Sprintf("wire-header-%d-%d", i, cut), empty, unnamed+"\n", field, lateName[:cut], lateName[cut:])
			check(fmt.Sprintf("wire-mixed-%d-%d", i, cut), empty, unnamed+"\n"+field+lateName[:cut], lateName[cut:])
		}
	}
	for cut := 1; cut < len(private); cut++ {
		t.Run(fmt.Sprintf("private-wire-%d", cut), func(t *testing.T) {
			got := deliveredSSE(t, t.Name(), protocolOpenAIResponses, `{"input":"private"}`, []string{private[:cut], private[cut:], namedCompletion})
			if got != private+namedCompletion {
				t.Fatalf("private metadata lost its event name: %q", got)
			}
		})
	}
}

func TestResponsesSSERestoresDataBeforeEventAtEverySplit(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	const raw = `data: {"delta":"public"}`
	const restored = `data: {"delta":"private"}`
	const name = "event: response.output_text.delta"
	for _, newline := range []string{"\n", "\r\n"} {
		wire := raw + newline + name + newline + newline
		want := restored + newline + name + newline + newline
		for cut := 1; cut <= len(wire); cut++ {
			t.Run(fmt.Sprintf("%q-%d", newline, cut), func(t *testing.T) {
				chunks := []string{wire[:cut], wire[cut:]}
				if cut == len(wire) {
					chunks = strings.Split(wire, "")
				}
				got := deliveredSSE(t, t.Name(), protocolOpenAIResponses, `{"input":"private"}`, chunks)
				if got != want {
					t.Fatalf("delivered %q, want %q", got, want)
				}
			})
		}
	}
	if got := deliveredSSE(t, "scanner-late-delta", protocolOpenAIResponses, `{"input":"private"}`, []string{raw, name}); got != restored+"\n"+name+"\n\n" {
		t.Fatalf("Scanner late delta = %q", got)
	}
}

func TestResponsesSSERetainsToolArgumentsAcrossOversizedEvents(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}, {"testin", "testout"}}})
	large := strings.Repeat("x", maxPendingSSE)
	const arg = "response.function_call_arguments.delta"
	const text = "response.output_text.delta"
	for _, oversizedKind := range []string{text, arg} {
		t.Run(oversizedKind, func(t *testing.T) {
			id := t.Name()
			sequence := 0
			frame := func(kind string, slot int, value string) string {
				key := "delta"
				if strings.HasSuffix(kind, ".done") {
					key = "arguments"
				}
				sequence++
				return fmt.Sprintf("data: {\"type\":%q,\"output_index\":%d,\"sequence_number\":%d,%q:%q}\n\n", kind, slot, sequence, key, value)
			}
			start := frame(text, 7, "test")
			openA := frame(arg, 0, `{"q":"hel`)
			openB := frame(arg, 1, `{"q":"pub`)
			overflowSlot := 7
			if oversizedKind == arg {
				overflowSlot = 0
			}
			overflow := frame(oversizedKind, overflowSlot, large)
			at := strings.Index(overflow, "xxxx") + maxPendingSSE
			chunks := []string{
				start, openA, openB, overflow[:at], overflow[at:] + frame(arg, 0, `lo"}`),
				frame(arg, 1, `lic"}`), frame(text, 7, "out"),
				frame("response.function_call_arguments.done", 0, `{"q":"public"}`),
				frame(arg, 2, `{"q":"pub`), frame(arg, 2, `lic"}`),
			}
			got := deliveredSSE(t, id, protocolOpenAIResponses, `{"input":"private testin"}`, chunks)
			var arguments [3]string
			var outputText, done string
			var seen int
			rewriteSSE([]byte(got), "", func(data []byte, event string) []byte {
				var frame struct {
					Type      string
					Slot      int `json:"output_index"`
					Sequence  int `json:"sequence_number"`
					Delta     string
					Arguments string
				}
				if err := json.Unmarshal(data, &frame); err != nil {
					t.Fatalf("invalid JSON frame: %v", err)
				}
				seen++
				if frame.Sequence != seen {
					t.Fatalf("sequence %d arrived in position %d", frame.Sequence, seen)
				}
				switch frame.Type {
				case arg:
					arguments[frame.Slot] += frame.Delta
				case text:
					outputText += frame.Delta
				case "response.function_call_arguments.done":
					done = frame.Arguments
				}
				return nil
			})
			if seen != sequence {
				t.Fatalf("delivered %d events, want %d", seen, sequence)
			}
			wantA := "hello"
			wantText := "testout"
			if oversizedKind == arg {
				wantA = "hel" + large + "lo"
			} else {
				wantText = "test" + large + "out"
			}
			for slot, value := range []string{wantA, "public", "private"} {
				var decoded map[string]string
				if err := json.Unmarshal([]byte(arguments[slot]), &decoded); err != nil || decoded["q"] != value {
					t.Fatalf("slot %d lost or rewrote argument bytes: got %d bytes, err=%v", slot, len(arguments[slot]), err)
				}
			}
			if outputText != wantText || done != `{"q":"private"}` {
				t.Fatalf("restoration across overflow: text length %d, done %q", len(outputText), done)
			}
		})
	}
}

func TestResponsesSSEDiscardsQueuedArgumentsOnDisconnect(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	const id = "disconnect-sse"
	const protocol = protocolOpenAIResponses
	const start = "data: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":0,\"delta\":\"{\\\"q\\\":\\\"pub\"}\n\n"
	callScopedRequest(t, requestForRules{ID: id, Protocol: protocol, Body: `{"input":"private"}`})
	if delivered := responseChunk(t, id, protocol, 0, start); !delivered.DropChunk {
		t.Fatalf("delivered provisional data before disconnect: %q", delivered.Body)
	}
	complete(t, id)
	const full = "data: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":0,\"delta\":\"{\\\"q\\\":\\\"public\\\"}\"}\n\n"
	got := deliveredSSE(t, id, protocol, `{"input":"private"}`, []string{full})
	if strings.Count(got, "data:") != 1 || !strings.Contains(got, "private") {
		t.Fatalf("new execution inherited disconnected arguments: %q", got)
	}
}

func TestResponsesSSEArgumentsDoneKeepsSnapshotAndReleasesSlot(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	const delta = "data: {\"type\":\"response.function_call_arguments.delta\",\"output_index\":0,\"delta\":"
	const done = "data: {\"type\":\"response.function_call_arguments.done\",\"output_index\":0,\"arguments\":"
	frames := []string{
		delta + `"{\"q\":\"pub"}` + "\n\n",
		done + `"{\"q\":\"public\"}"}` + "\n\n",
		delta + `"{\"q\":\"pub"}` + "\n\n",
		delta + `"lic\"}"}` + "\n\n",
	}
	got := deliveredSSE(t, t.Name(), protocolOpenAIResponses, `{"input":"private"}`, frames)
	var deltas []string
	var snapshot string
	rewriteSSE([]byte(got), "", func(payload []byte, _ string) []byte {
		var frame struct{ Type, Delta, Arguments string }
		if err := json.Unmarshal(payload, &frame); err != nil {
			t.Fatal(err)
		}
		if frame.Type == "response.function_call_arguments.done" {
			snapshot = frame.Arguments
		} else {
			deltas = append(deltas, frame.Delta)
		}
		return nil
	})
	if len(deltas) != 3 || deltas[0] != `{"q":"pub` {
		t.Fatalf("lost the preceding partial delta: %q", deltas)
	}
	for _, document := range []string{snapshot, deltas[1] + deltas[2]} {
		requireJSONEqual(t, []byte(document), `{"q":"private"}`)
	}
}

func TestResponsesSSEContinuationAcrossLifecycleSplits(t *testing.T) {
	setTestConfig(t, pluginConfig{mappings: []replacementRule{{"private", "public"}}})
	const protocol = protocolOpenAIResponses
	send := func(t *testing.T, id, caller, body string) pluginapi.RequestInterceptResponse {
		t.Helper()
		reply, err := processRequest(pluginapi.RequestInterceptRequest{
			RequestID: id, SourceFormat: protocol, CallerScope: caller,
			Model: "model", RequestedModel: "model", Body: []byte(body),
		})
		if err != nil {
			t.Fatal(err)
		}
		return reply
	}
	chunks := func(style, event, response string) []string {
		data := `data: {"response":` + response + "}"
		name := "event: " + event
		switch style {
		case "typed":
			return []string{fmt.Sprintf("data: {\"type\":%q,\"response\":%s}\n\n", event, response)}
		case "single":
			return []string{data + "\n" + name + "\n\n"}
		case "scanner":
			return []string{data, name}
		case "lf":
			return []string{data + "\n", name + "\n\n"}
		case "crlf":
			return []string{data + "\r\n", name + "\r\n\r\n"}
		case "fragmented":
			return []string{data + "\r", "\n", "ev", name[2:] + "\r\n", "\r\n"}
		case "eof":
			return []string{data}
		case "next-frame":
			return []string{data, "\n\n" + name + "\n\n"}
		default:
			panic("unknown test packet style")
		}
	}
	check := func(t *testing.T, start, end, kind, caller, want string) {
		t.Helper()
		parent := t.Name() + "/request"
		parentID := t.Name() + "/response"
		masked := send(t, parent, "caller", `{"input":"private"}`)
		requireJSONEqual(t, masked.Body, `{"input":"public"}`)
		first := chunks(start, "response.created", fmt.Sprintf(`{"id":%q,"status":"in_progress"}`, parentID))
		status := kind
		if kind == "done" {
			status = "completed"
		}
		last := chunks(end, "response."+kind, fmt.Sprintf(`{"id":%q,"status":%q,"output_text":"public"}`, parentID, status))
		var delivered strings.Builder
		for index, chunk := range append(first, last...) {
			result := responseChunk(t, parent, protocol, index, chunk)
			if !result.DropChunk {
				if result.Body == nil {
					delivered.WriteString(chunk)
				} else {
					delivered.Write(result.Body)
				}
			}
			if end == "eof" && index == len(first) &&
				(result.DropChunk || !bytes.Contains(result.Body, []byte(`"output_text":"private"`))) {
				t.Fatalf("snapshot was not restored in its first callback: %q", result.Body)
			}
		}
		complete(t, parent)
		if !strings.Contains(delivered.String(), `"output_text":"private"`) {
			t.Fatalf("parent snapshot not restored: %q", delivered.String())
		}
		child := t.Name() + "/child"
		send(t, child, caller, fmt.Sprintf(`{"previous_response_id":%q,"input":"OK"}`, parentID))
		defer complete(t, child)
		original := []byte(fmt.Sprintf(`{"id":"child","previous_response_id":%q,"output_text":"public"}`, parentID))
		restored, _ := restorePayload(child, protocol, nil, original, false, 0)
		if restored == nil {
			restored = original
		}
		requireJSONEqual(t, restored, fmt.Sprintf(`{"id":"child","previous_response_id":%q,"output_text":%q}`, parentID, want))
	}
	styles := []string{"typed", "single", "scanner", "lf", "crlf", "fragmented"}
	for _, kind := range []string{"completed", "done", "incomplete", "failed"} {
		for _, start := range styles {
			for _, end := range styles {
				t.Run(strings.Join([]string{kind, start, end}, "/"), func(t *testing.T) {
					want := "private"
					if kind == "failed" {
						want = "public"
					}
					check(t, start, end, kind, "caller", want)
				})
			}
		}
	}
	t.Run("caller-isolation", func(t *testing.T) {
		check(t, "scanner", "crlf", "completed", "other-caller", "public")
	})
	for _, end := range []string{"eof", "next-frame"} {
		t.Run(end, func(t *testing.T) {
			check(t, "typed", end, "completed", "caller", "public")
		})
	}
}
