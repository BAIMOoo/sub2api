package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestMuseEmberResponseChunks(t *testing.T) {
	cases := []struct{ name, raw, want string }{
		{"write_stdin", `{"session_id":14240.0,"chars":""}`, `{"session_id":14240,"chars":""}`},
		{"write_stdin", `{"session_id":14240.005}`, `{"session_id":14240.005}`},
		{"write_stdin", `{"session_id":-0.0,"yield_time_ms":0.0}`, `{"session_id":0,"yield_time_ms":0}`},
		{"wait_agent", `{"timeout_ms":1.5e2}`, `{"timeout_ms":150}`},
		{"multi_agent_v1.wait_agent", `{"timeout_ms":1.5e2}`, `{"timeout_ms":150}`},
		{"multi_agent_v1__wait_agent", `{"timeout_ms":1.5e2}`, `{"timeout_ms":150}`},
		{"exec_command", `{"cmd":"echo 14240.0","yield_time_ms":5000.0,"temperature":1.0}`, `{"cmd":"echo 14240.0","yield_time_ms":5000,"temperature":1.0}`},
		{"exec_command", `{"cmd":"a\\\"b\\\\c","x":{"yield_time_ms":3.0},"yield_time_ms":1e3}`, `{"cmd":"a\\\"b\\\\c","x":{"yield_time_ms":3.0},"yield_time_ms":1000}`},
		{"write_stdin", `{"session_id":1e30}`, `{"session_id":1e30}`},
		{"write_stdin", `{"session_id":9223372036854775808.0}`, `{"session_id":9223372036854775808.0}`},
		{"write_stdin", `{"session_id":-9223372036854775808.0,"yield_time_ms":9223372036854775807.0}`, `{"session_id":-9223372036854775808,"yield_time_ms":9223372036854775807}`},
		{"write_stdin", `{"session_id":-1.5e2,"yield_time_ms":0.25}`, `{"session_id":-150,"yield_time_ms":0.25}`},
		{"write_stdin", `{"session_id":[1.0],"yield_time_ms":null}`, `{"session_id":[1.0],"yield_time_ms":null}`},
	}
	for _, tc := range cases {
		for size := 1; size <= 2; size++ {
			t.Run(fmt.Sprintf("%s/%d/%s", tc.name, size, tc.raw), func(t *testing.T) {
				params := openAIMuseEmberToolIntegerParams("", tc.name)
				s := emberArgScanner{params: params}
				var got strings.Builder
				for i := 0; i < len(tc.raw); i += size {
					j := i + size
					if j > len(tc.raw) {
						j = len(tc.raw)
					}
					_, _ = got.WriteString(s.feed(tc.raw[i:j]))
					if len(s.number) > 64 {
						t.Fatal("unbounded number")
					}
				}
				if got.String() != tc.want {
					t.Fatalf("got %s want %s", got.String(), tc.want)
				}
				if v := emberArguments(tc.raw, params); v != tc.want {
					t.Fatalf("complete got %s want %s", v, tc.want)
				}
				item := map[string]any{"type": "function_call", "id": "a", "name": tc.name, "arguments": tc.raw}
				body, _ := json.Marshal(map[string]any{"output": []any{item}})
				var full struct{ Output []struct{ Arguments string } }
				result := emberResponse(body, false, nil)
				if err := json.Unmarshal(result, &full); err != nil || len(full.Output) != 1 || full.Output[0].Arguments != tc.want {
					t.Fatalf("complete output: %s", result)
				}
				outputDone, _ := json.Marshal(map[string]any{"type": "response.output_item.done", "item": item})
				var end struct{ Item struct{ Arguments string } }
				result = newEmberStream().event(outputDone)
				if err := json.Unmarshal(result, &end); err != nil || end.Item.Arguments != tc.want {
					t.Fatalf("item done: %s", result)
				}
				assertMuseEmberMatrix(t, tc.name, tc.raw, tc.want, size)
			})
		}
	}
}

func BenchmarkMuseEmberResponseStream(b *testing.B) {
	for _, size := range []int{1024, 1024 * 1024} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			input := `{"cmd":"` + strings.Repeat("x", size) + `","yield_time_ms":5000.0}`
			params := openAIMuseEmberToolIntegerParams("", "exec_command")
			b.SetBytes(int64(len(input)))
			b.ReportAllocs()
			for n := 0; n < b.N; n++ {
				s := emberArgScanner{params: params}
				for i := 0; i < len(input); i += 8192 {
					end := i + 8192
					if end > len(input) {
						end = len(input)
					}
					s.feed(input[i:end])
				}
			}
			b.StopTimer()
			runtime.GC()
			var memory runtime.MemStats
			runtime.ReadMemStats(&memory)
			b.ReportMetric(float64(memory.HeapAlloc), "retained-heap-B")
		})
	}
}

func TestMuseEmberResponseThreeExitsAndScope(t *testing.T) {
	const arguments = `{"session_id":14240.0,"chars":""}`
	item := map[string]any{"type": "function_call", "id": "call_1", "call_id": "call_1", "name": "write_stdin", "arguments": arguments}
	response := map[string]any{"id": "resp_1", "object": "response", "status": "completed", "model": "muse-ember-1.1", "created_at": 123, "output": []any{item}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}
	body, _ := json.Marshal(response)
	events := []map[string]any{
		{"type": "response.output_item.added", "sequence_number": 0, "output_index": 0, "item": item},
		{"type": "response.function_call_arguments.delta", "sequence_number": 1, "item_id": "call_1", "output_index": 0, "delta": `{"session_id":14240`},
		{"type": "response.function_call_arguments.delta", "sequence_number": 2, "item_id": "call_1", "output_index": 0, "delta": `.0`},
		{"type": "response.function_call_arguments.delta", "sequence_number": 3, "item_id": "call_1", "output_index": 0, "delta": `,"chars":""}`},
		{"type": "response.function_call_arguments.done", "sequence_number": 4, "item_id": "call_1", "output_index": 0, "arguments": arguments},
		{"type": "response.output_item.done", "sequence_number": 5, "output_index": 0, "item": item},
		{"type": "response.completed", "sequence_number": 6, "response": response},
	}
	var source strings.Builder
	for _, event := range events {
		raw, _ := json.Marshal(event)
		_, _ = source.WriteString("data: ")
		_, _ = source.Write(raw)
		_, _ = source.WriteString("\n\n")
	}
	for _, tc := range []struct {
		name, model string
		account     *Account
		normalized  bool
	}{
		{"target", "muse-ember-1.1", museEmberTestAccount("https://openrouter.ai"), true},
		{"other", "gpt-5", museEmberTestAccount("https://openrouter.ai"), false},
		{"fixed", "muse-ember-1.1", &Account{Platform: PlatformOpenAI, Type: AccountTypeOAuth}, false},
	} {
		for _, exit := range []string{"stream", "json", "sse-json"} {
			t.Run(tc.name+"/"+exit, func(t *testing.T) {
				c, rec := newCompactBridgeTestContext(t, false)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
				SetOpenAIClientTransport(c, OpenAIClientTransportHTTP)
				svc := newCompactBridgeTestService()
				resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body)))}
				var err error
				switch exit {
				case "stream":
					resp.Header.Set("Content-Type", "text/event-stream")
					resp.Body = io.NopCloser(strings.NewReader(source.String()))
					_, err = svc.handleStreamingResponse(context.Background(), resp, c, tc.account, time.Now(), tc.model, tc.model)
				case "json":
					_, err = svc.handleNonStreamingResponse(context.Background(), resp, c, tc.account, tc.model, tc.model)
				case "sse-json":
					resp.Header.Set("Content-Type", "text/event-stream")
					_, err = svc.handleSSEToJSON(resp, c, tc.account, []byte(source.String()), tc.model, tc.model)
				}
				if err != nil {
					t.Fatal(err)
				}
				want := arguments
				if tc.normalized {
					want = `{"session_id":14240,"chars":""}`
				}
				if exit != "stream" {
					var decoded struct{ Output []struct{ Arguments string } }
					if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil || len(decoded.Output) == 0 || decoded.Output[0].Arguments != want {
						t.Fatalf("response %s error %v", rec.Body.String(), err)
					}
					if !tc.normalized && string(body) != rec.Body.String() {
						t.Fatalf("unchanged response bytes differ: %s", rec.Body.String())
					}
					return
				}
				if !tc.normalized {
					payloads := sseDataPayloads(rec.Body.String())
					if len(payloads) != len(events) {
						t.Fatalf("event count %d", len(payloads))
					}
					for i, event := range events {
						original, _ := json.Marshal(event)
						if payloads[i] != string(original) {
							t.Fatalf("event %d changed: %s", i, payloads[i])
						}
					}
				}
				var deltas strings.Builder
				seen := 0
				for _, line := range strings.Split(rec.Body.String(), "\n") {
					if !strings.HasPrefix(line, "data: ") {
						continue
					}
					var event struct {
						Type, Delta, Arguments string
						SequenceNumber         int `json:"sequence_number"`
						Item                   struct{ Arguments string }
						Response               struct{ Output []struct{ Arguments string } }
					}
					if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &event) != nil {
						continue
					}
					switch event.Type {
					case "response.function_call_arguments.delta":
						_, _ = deltas.WriteString(event.Delta)
						seen++
						if event.SequenceNumber == 2 && tc.normalized && event.Delta != "" {
							t.Fatalf("empty frame lost: %q", event.Delta)
						}
					case "response.function_call_arguments.done":
						if event.Arguments != want {
							t.Fatalf("done %s", event.Arguments)
						}
					case "response.output_item.done":
						if event.Item.Arguments != want {
							t.Fatalf("item %s", event.Item.Arguments)
						}
					case "response.completed":
						if len(event.Response.Output) == 0 || event.Response.Output[0].Arguments != want {
							t.Fatalf("terminal %s", line)
						}
					}
				}
				if seen != 3 || deltas.String() != want {
					t.Fatalf("delta frames %d value %s", seen, deltas.String())
				}
			})
		}
	}
}

func TestMuseEmberResponseBounds(t *testing.T) {
	s := newEmberStream()
	for i := 0; i < 300; i++ {
		e := fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":{"id":"id%d","type":"function_call","name":"write_stdin"}}`, i, i)
		s.event([]byte(e))
		if len(s.active) > 256 || len(s.failOpenIDs) > 256 {
			t.Fatal("unbounded calls")
		}
	}
	if !s.failOpenAllCompleted {
		t.Fatal("missing overload flag")
	}
	s.event([]byte(`{"type":"response.output_item.added","output_index":301,"item":{"id":"new","type":"function_call","name":"write_stdin"}}`))
	for _, event := range []string{
		`{"type":"response.function_call_arguments.delta","item_id":"new","output_index":301,"delta":"{\"session_id\":14240.0}"}`,
		`{"type":"response.function_call_arguments.done","item_id":"new","output_index":301,"arguments":"{\"session_id\":14240.0}"}`,
		`{"type":"response.output_item.done","output_index":301,"item":{"id":"new","type":"function_call","name":"write_stdin","arguments":"{\"session_id\":14240.0}"}}`,
		`{"type":"response.function_call_arguments.delta","item_id":"id256","output_index":256,"delta":"{\"session_id\":14240.0}"}`,
		`{"type":"response.function_call_arguments.done","item_id":"id256","output_index":256,"arguments":"{\"session_id\":14240.0}"}`,
		`{"type":"response.output_item.done","output_index":256,"item":{"id":"id256","type":"function_call","name":"write_stdin","arguments":"{\"session_id\":14240.0}"}}`,
		`{"type":"response.completed","response":{"output":[{"id":"id256","type":"function_call","name":"write_stdin","arguments":"{\"session_id\":14240.0}"}]}}`,
	} {
		if got := s.event([]byte(event)); string(got) != event {
			t.Fatalf("overloaded call changed: %s", got)
		}
	}
	p := openAIMuseEmberToolIntegerParams("", "exec_command")
	scan := emberArgScanner{params: p}
	raw := `{"cmd":"` + strings.Repeat("x", 1<<20) + `","yield_time_ms":14240.` + strings.Repeat("0", 100) + `}`
	var out strings.Builder
	for i := 0; i < len(raw); i += 23 {
		end := i + 23
		if end > len(raw) {
			end = len(raw)
		}
		_, _ = out.WriteString(scan.feed(raw[i:end]))
		if len(scan.number) > 64 {
			t.Fatal("unbounded token")
		}
	}
	if out.String() != raw || !scan.aborted {
		t.Fatal("long token was not passed through")
	}
	longNumber := "14240." + strings.Repeat("0", 100)
	complete := `{"yield_time_ms":` + longNumber + `,"max_output_tokens":1.0}`
	want := `{"yield_time_ms":` + longNumber + `,"max_output_tokens":1}`
	if got := emberArguments(complete, p); got != want {
		t.Fatalf("complete scan after oversized number: %s", got)
	}
	duplicates := newEmberStream()
	for i := 0; i < 600; i++ {
		e := fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":{"id":"same","type":"function_call","name":"write_stdin"}}`, i)
		duplicates.event([]byte(e))
		if len(duplicates.active) > 256 || len(duplicates.indices) > 256 || len(duplicates.failOpenIDs) > 256 {
			t.Fatal("duplicate calls left unbounded state")
		}
	}
}

func TestMuseEmberResponseEvents(t *testing.T) {
	s := newEmberStream()
	add := `{"type":"response.output_item.added","output_index":0,"item":{"id":"id","type":"function_call","name":"write_stdin"}}`
	s.event([]byte(add))
	var all strings.Builder
	for _, p := range []string{`{"session_id":14240`, `.0`, `}`} {
		raw, _ := json.Marshal(map[string]any{"type": "response.function_call_arguments.delta", "item_id": "id", "output_index": 0, "delta": p})
		var v struct{ Delta string }
		if err := json.Unmarshal(s.event(raw), &v); err != nil {
			t.Fatal(err)
		}
		_, _ = all.WriteString(v.Delta)
	}
	if all.String() != `{"session_id":14240}` {
		t.Fatalf("deltas %s", all.String())
	}
	done := []byte(`{"type":"response.function_call_arguments.done","item_id":"id","output_index":0,"arguments":"{\"session_id\":14240.0}"}`)
	var parsed struct{ Arguments string }
	if err := json.Unmarshal(s.event(done), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Arguments != all.String() || len(s.active) != 0 {
		t.Fatalf("done %s", parsed.Arguments)
	}
	item := []byte(`{"type":"response.output_item.done","item":{"id":"id","type":"function_call","name":"write_stdin","arguments":"{\"session_id\":14240.0}"}}`)
	if !strings.Contains(string(s.event(item)), `14240}`) {
		t.Fatalf("item %s", s.event(item))
	}
	full := []byte(`{"response":{"output":[{"id":"id","type":"function_call","name":"write_stdin","arguments":"{\"session_id\":14240.0}"}]}}`)
	if !strings.Contains(string(emberResponse(full, true, nil)), `14240}`) {
		t.Fatal("missing completed normalization")
	}
	untracked := newEmberStream()
	untracked.event([]byte(`{"type":"response.function_call_arguments.delta","item_id":"id","delta":"{\"session_id\":14240.0}"}`))
	if got := untracked.event(item); string(got) != string(item) {
		t.Fatalf("untracked call changed: %s", got)
	}
	completed := append([]byte(`{"type":"response.completed",`), full[1:]...)
	if got := untracked.event(completed); string(got) != string(completed) {
		t.Fatalf("untracked terminal changed: %s", got)
	}
	fallback := newEmberStream()
	fallback.event([]byte(`{"type":"response.output_item.added","output_index":7,"item":{"type":"function_call","name":"write_stdin"}}`))
	frame := []byte(`{"type":"response.function_call_arguments.delta","output_index":7,"delta":"{\"session_id\":1.0}"}`)
	var fragment struct{ Delta string }
	if err := json.Unmarshal(fallback.event(frame), &fragment); err != nil || fragment.Delta != `{"session_id":1}` {
		t.Fatalf("index fallback: %q (%v)", fragment.Delta, err)
	}
	fallback.event([]byte(`{"type":"response.function_call_arguments.done","output_index":7,"arguments":"{\"session_id\":1.0}"}`))
	if len(fallback.active) != 0 || len(fallback.indices) != 0 {
		t.Fatal("index fallback did not release state")
	}
}

func TestMuseEmberResponseMixedCalls(t *testing.T) {
	for _, tc := range []struct {
		name, id           string
		indexOnly, reverse bool
		count              int
	}{
		{"index-only", "patch", true, false, 1}, {"long-id", strings.Repeat("x", 200), false, false, 1},
		{"reverse", "patch", true, true, 1}, {"serial", "patch", false, false, 260},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newEmberStream()
			run := func(v map[string]any) map[string]any {
				raw, _ := json.Marshal(v)
				out := s.event(raw)
				var got map[string]any
				if err := json.Unmarshal(out, &got); err != nil {
					t.Fatal(err)
				}
				return got
			}
			patch := func() {
				for i := 0; i < tc.count; i++ {
					id := fmt.Sprintf("%s%d", tc.id, i)
					item := map[string]any{"id": id, "type": "function_call", "name": "apply_patch", "arguments": `{"input":"ok"}`}
					run(map[string]any{"type": "response.output_item.added", "output_index": 0, "item": item})
					for _, pair := range [][2]string{{"delta", "delta"}, {"done", "arguments"}} {
						typ, field := pair[0], pair[1]
						event := map[string]any{"type": "response.function_call_arguments." + typ, "output_index": 0, field: `{"input":"ok"}`}
						if !tc.indexOnly {
							event["item_id"] = id
						}
						if run(event)[field] != event[field] {
							t.Fatal("patch arguments changed")
						}
					}
					run(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item})
				}
				if len(s.ignored) != 0 || len(s.failOpenIDs) != 0 || s.failOpenAllCompleted {
					t.Fatal("patch polluted stream state")
				}
			}
			item := map[string]any{"id": "target", "type": "function_call", "name": "write_stdin", "arguments": `{"session_id":14240.0}`}
			target := func() {
				run(map[string]any{"type": "response.output_item.added", "output_index": 1, "item": item})
				for _, pair := range [][2]string{{"delta", "delta"}, {"done", "arguments"}} {
					typ, field := pair[0], pair[1]
					got := run(map[string]any{"type": "response.function_call_arguments." + typ, "output_index": 1, "item_id": "target", field: item["arguments"]})
					if got[field] != `{"session_id":14240}` {
						t.Fatalf("%s: %v", typ, got)
					}
				}
				got := run(map[string]any{"type": "response.output_item.done", "output_index": 1, "item": item})
				gotItem, ok := got["item"].(map[string]any)
				if !ok || gotItem["arguments"] != `{"session_id":14240}` {
					t.Fatalf("item: %v", got)
				}
			}
			order := []func(){patch, target}
			if tc.reverse {
				order[0], order[1] = order[1], order[0]
			}
			for _, call := range order {
				call()
			}
			got := run(map[string]any{"type": "response.completed", "response": map[string]any{"output": []any{item}}})
			gotResponse, ok := got["response"].(map[string]any)
			if !ok {
				t.Fatalf("completed: %v", got)
			}
			gotOutput, ok := gotResponse["output"].([]any)
			if !ok || len(gotOutput) != 1 {
				t.Fatalf("completed: %v", got)
			}
			gotCall, ok := gotOutput[0].(map[string]any)
			if !ok || gotCall["arguments"] != `{"session_id":14240}` {
				t.Fatalf("completed: %v", got)
			}
		})
	}
	item := []byte(`{"output":[{"type":"function_call","namespace":"multi_agent_v1","name":"wait_agent","arguments":"{\"timeout_ms\":1.0,\"text\":\"<>&\"}"}]}`)
	if got := string(emberResponse(item, false, nil)); !strings.Contains(got, `1,\"text\":\"<>&`) {
		t.Fatalf("namespace or HTML escaping: %s", got)
	}
}
func assertMuseEmberMatrix(t *testing.T, name, raw, want string, size int) {
	t.Helper()
	item := map[string]any{"type": "function_call", "id": "matrix", "call_id": "matrix", "name": name, "arguments": raw}
	response := map[string]any{"id": "resp_matrix", "object": "response", "status": "completed", "model": "muse-ember-1.1", "created_at": 123, "output": []any{item}, "usage": map[string]any{"input_tokens": 1, "output_tokens": 1}}
	var source strings.Builder
	add := func(event any) {
		b, _ := json.Marshal(event)
		_, _ = source.WriteString("data: ")
		_, _ = source.Write(b)
		_, _ = source.WriteString("\n\n")
	}
	add(map[string]any{"type": "response.output_item.added", "output_index": 0, "item": item})
	for i := 0; i < len(raw); i += size {
		end := i + size
		if end > len(raw) {
			end = len(raw)
		}
		add(map[string]any{"type": "response.function_call_arguments.delta", "item_id": "matrix", "output_index": 0, "delta": raw[i:end]})
	}
	add(map[string]any{"type": "response.function_call_arguments.done", "item_id": "matrix", "output_index": 0, "arguments": raw})
	add(map[string]any{"type": "response.output_item.done", "output_index": 0, "item": item})
	add(map[string]any{"type": "response.completed", "response": response})
	account := museEmberTestAccount("https://openrouter.ai")
	for _, exit := range []string{"stream", "json", "sse-json"} {
		c, rec := newCompactBridgeTestContext(t, false)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
		svc := newCompactBridgeTestService()
		body, _ := json.Marshal(response)
		upstream := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(body)))}
		var err error
		switch exit {
		case "stream":
			upstream.Header.Set("Content-Type", "text/event-stream")
			upstream.Body = io.NopCloser(strings.NewReader(source.String()))
			_, err = svc.handleStreamingResponse(context.Background(), upstream, c, account, time.Now(), "muse-ember-1.1", "muse-ember-1.1")
		case "json":
			_, err = svc.handleNonStreamingResponse(context.Background(), upstream, c, account, "muse-ember-1.1", "muse-ember-1.1")
		case "sse-json":
			upstream.Header.Set("Content-Type", "text/event-stream")
			_, err = svc.handleSSEToJSON(upstream, c, account, []byte(source.String()), "muse-ember-1.1", "muse-ember-1.1")
		}
		if err != nil {
			t.Fatalf("%s: %v", exit, err)
		}
		if exit != "stream" {
			var parsed struct{ Output []struct{ Arguments string } }
			if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil || len(parsed.Output) != 1 || parsed.Output[0].Arguments != want {
				t.Fatalf("%s: %s (%v)", exit, rec.Body.String(), err)
			}
			continue
		}
		var concat strings.Builder
		done, itemDone, completed := false, false, false
		for _, payload := range sseDataPayloads(rec.Body.String()) {
			var event struct {
				Type, Delta, Arguments string
				Item                   struct{ Arguments string }
				Response               struct{ Output []struct{ Arguments string } }
			}
			if json.Unmarshal([]byte(payload), &event) != nil {
				continue
			}
			switch event.Type {
			case "response.function_call_arguments.delta":
				_, _ = concat.WriteString(event.Delta)
			case "response.function_call_arguments.done":
				done = event.Arguments == want
			case "response.output_item.done":
				itemDone = event.Item.Arguments == want
			case "response.completed":
				completed = len(event.Response.Output) == 1 && event.Response.Output[0].Arguments == want
			}
		}
		if concat.String() != want || !done || !itemDone || !completed {
			t.Fatalf("stream: delta %q done=%v item=%v completed=%v", concat.String(), done, itemDone, completed)
		}
	}
}
