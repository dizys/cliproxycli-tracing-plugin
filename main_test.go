package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

var base = time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC)

func resetPlugin(t *testing.T) {
	t.Helper()
	plugin = newPluginInstance()
}

func testConfig() config {
	cfg := defaultConfig()
	cfg.CaptureContent = true
	cfg.RequireComplete = true
	return cfg
}

// The whole point of this plugin over the one it replaces: a span must carry
// gen_ai.operation.name so PostHog classifies it as a generation.
func TestSpansCarryGenerationMarker(t *testing.T) {
	tr := &finishedTrace{
		TraceID: "trace-1", RequestID: "req-1", Outcome: "succeeded",
		StartedAt: base, CompletedAt: base.Add(time.Second),
		PromptJSON: []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
		Completion: []part{{Type: partText, Content: "hi there"}},
		Attempts: []usageRecord{{
			Provider: "claude", Model: "claude-opus-5-5",
			RequestedAt: base, Latency: time.Second,
			Detail: usageDetail{InputTokens: 10, OutputTokens: 3},
		}},
	}
	spans := buildTraceSpans(tr, testConfig(), base)

	var attempt *otlpSpan
	for i := range spans {
		if spans[i].Kind == spanKindClient {
			attempt = &spans[i]
		}
	}
	if attempt == nil {
		t.Fatal("no attempt span built")
	}
	keys := attrKeys(attempt.Attributes)
	if keys["gen_ai.operation.name"] != "chat" {
		t.Fatalf("gen_ai.operation.name = %q, want chat", keys["gen_ai.operation.name"])
	}
	if keys["gen_ai.provider.name"] != "claude" {
		t.Fatalf("gen_ai.provider.name = %q", keys["gen_ai.provider.name"])
	}
}

func TestTraceNameIsSharedByRootAndAttempts(t *testing.T) {
	tr := &finishedTrace{
		TraceID: "trace-name", RequestedModel: "requested-alias", Model: "selected-model",
		StartedAt: base, CompletedAt: base.Add(time.Second),
		Attempts: []usageRecord{
			{Provider: "claude", Model: "selected-model", RequestedAt: base, Failed: true},
			{Provider: "codex", Model: "fallback-model", RequestedAt: base},
		},
	}
	spans := buildTraceSpans(tr, testConfig(), base)
	want := "cpa.request requested-alias"
	if len(spans) != 3 || spans[0].Name != want {
		t.Fatalf("expected a request named %q and two attempts", want)
	}
	for _, span := range spans {
		if got := attrKeys(span.Attributes)["langfuse.trace.name"]; got != want {
			t.Errorf("span %q has trace name %q, want %q", span.Name, got, want)
		}
	}
}

// Both backends read content from different attributes, so one span has to
// carry all of them.
func TestSpansCarryContentForBothBackends(t *testing.T) {
	tr := &finishedTrace{
		TraceID: "trace-2", RequestID: "req-2", Outcome: "succeeded",
		StartedAt: base, CompletedAt: base.Add(time.Second),
		PromptJSON: []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
		Completion: []part{{Type: partText, Content: "hi there"}},
		Attempts:   []usageRecord{{Provider: "claude", Model: "m", RequestedAt: base, Latency: time.Second}},
	}
	spans := buildTraceSpans(tr, testConfig(), base)
	keys := attrKeys(spans[1].Attributes)

	for _, want := range []string{
		"gen_ai.input.messages",       // PostHog -> $ai_input
		"gen_ai.output.messages",      // PostHog -> $ai_output_choices
		"langfuse.observation.input",  // Langfuse native
		"langfuse.observation.output", // Langfuse native
		"gen_ai.prompt",               // Langfuse generic convention
		"gen_ai.completion",
	} {
		if keys[want] == "" {
			t.Fatalf("missing %q", want)
		}
	}
	if !strings.Contains(keys["gen_ai.input.messages"], "hello") {
		t.Fatalf("input messages lost the prompt: %q", keys["gen_ai.input.messages"])
	}
	if !strings.Contains(keys["gen_ai.output.messages"], "hi there") {
		t.Fatalf("output messages lost the completion: %q", keys["gen_ai.output.messages"])
	}
}

// Content must never leave when capture is off, even though the interceptors
// are wired.
func TestNoContentWhenCaptureDisabled(t *testing.T) {
	cfg := defaultConfig()
	if cfg.CaptureContent {
		t.Fatal("capture_content must default to false")
	}
	tr := &finishedTrace{
		TraceID: "trace-3", RequestID: "req-3", Outcome: "succeeded",
		StartedAt: base, CompletedAt: base.Add(time.Second),
		PromptJSON: []byte(`{"messages":[{"role":"user","content":"secret"}]}`),
		Completion: []part{{Type: partText, Content: "secret answer"}},
		Attempts:   []usageRecord{{Provider: "claude", Model: "m", RequestedAt: base, Latency: time.Second}},
	}
	spans := buildTraceSpans(tr, cfg, base)
	for _, span := range spans {
		for _, kv := range span.Attributes {
			if strings.Contains(kv.Key, "input.messages") || strings.Contains(kv.Key, "prompt") ||
				strings.Contains(kv.Key, "completion") || strings.Contains(kv.Key, "langfuse.observation.input") {
				t.Fatalf("content attribute %q present with capture disabled", kv.Key)
			}
			if kv.Value.StringValue != nil && (strings.Contains(*kv.Value.StringValue, "secret")) {
				t.Fatalf("secret leaked into %q", kv.Key)
			}
		}
	}
}

// messagesText flattens a message list to text for assertions.
func messagesText(msgs []chatMessage) string {
	var b strings.Builder
	for _, m := range msgs {
		b.WriteString(m.Role)
		b.WriteString(": ")
		for _, p := range m.Parts {
			b.WriteString(p.Content)
			b.WriteString(p.Name)
			b.WriteString(string(p.Arguments))
			b.WriteString(" ")
		}
		b.WriteString("\n")
	}
	return b.String()
}

func TestParsePromptMessageShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"openai chat", `{"messages":[{"role":"user","content":"hello"}]}`, "hello"},
		{"anthropic", `{"system":"be nice","messages":[{"role":"user","content":"hi"}]}`, "hi"},
		{"responses string input", `{"input":"plain prompt"}`, "plain prompt"},
		{"responses array input", `{"input":[{"role":"user","content":"arr"}]}`, "arr"},
		{"legacy prompt", `{"prompt":"legacy"}`, "legacy"},
		{"parts array", `{"messages":[{"role":"user","content":[{"type":"text","text":"part text"}]}]}`, "part text"},
		{"content key", `{"messages":[{"role":"user","content":[{"type":"text","content":"semconv"}]}]}`, "semconv"},
	}
	for _, tc := range cases {
		joined := messagesText(promptMessages([]byte(tc.body)))
		if !strings.Contains(joined, tc.want) {
			t.Fatalf("%s: got %q, want it to contain %q", tc.name, joined, tc.want)
		}
	}
}

// An unrecognised body must still be preserved rather than silently dropped.
func TestParsePromptKeepsUnknownBody(t *testing.T) {
	msgs := promptMessages([]byte(`{"weird":true}`))
	if len(msgs) != 1 || !strings.Contains(messagesText(msgs), "weird") {
		t.Fatalf("unrecognised body was dropped: %#v", msgs)
	}
}

func TestDeltaExtractionPerDialect(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"openai", `data: {"choices":[{"delta":{"content":"abc"}}]}` + "\n\n", "abc"},
		{"anthropic", `data: {"type":"content_block_delta","delta":{"type":"text_delta","text":"xyz"}}`, "xyz"},
		{"gemini", `data: {"candidates":[{"content":{"parts":[{"text":"gg"}]}}]}`, "gg"},
		{"responses api", `data: {"type":"response.output_text.delta","delta":"rr"}`, "rr"},
		{"role only", `data: {"choices":[{"delta":{"role":"assistant"}}]}`, ""},
		{"usage only", `data: {"usage":{"prompt_tokens":1}}`, ""},
		{"done", `data: [DONE]`, ""},
	}
	for _, tc := range cases {
		if got := extractDelta([]byte(tc.body)).Text; got != tc.want {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestCompletionExtractionPerDialect(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"openai", `{"choices":[{"message":{"content":"hey"}}]}`, "hey"},
		{"anthropic", `{"content":[{"type":"text","text":"yo"}]}`, "yo"},
		{"gemini", `{"candidates":[{"content":{"parts":[{"text":"gm"}]}}]}`, "gm"},
		{"responses", `{"output":[{"content":[{"text":"resp"}]}]}`, "resp"},
	}
	for _, tc := range cases {
		if got := renderParts(completionParts([]byte(tc.body))); !strings.Contains(got, tc.want) {
			t.Fatalf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// require_complete must reject half-finished exchanges.
func TestRequireCompleteFiltersUnfinished(t *testing.T) {
	resetPlugin(t)
	cfg := testConfig()
	plugin.config.set(cfg)
	plugin.exp.configure(cfg)

	plugin.store.begin("req-x", base, func(p *pending) {
		p.requestID = "req-x"
		p.setPrompt([]byte(`{"messages":[{"role":"user","content":"q"}]}`), "request")
	})
	raw, _ := handleComplete(mustJSON(t, requestCompletion{
		RequestID: "req-x", TraceID: "trace-x", Outcome: "canceled",
		StartedAt: base, CompletedAt: base.Add(time.Second),
	}))
	if raw == nil {
		t.Fatal("handleComplete returned nothing")
	}
	if traces := plugin.store.drain(); len(traces) != 0 {
		t.Fatalf("canceled request was exported: %d traces", len(traces))
	}
}

func TestCompleteRequestIsExported(t *testing.T) {
	resetPlugin(t)
	cfg := testConfig()
	plugin.config.set(cfg)
	plugin.exp.configure(cfg)

	plugin.store.begin("req-y", base, func(p *pending) {
		p.requestID = "req-y"
		p.setPrompt([]byte(`{"messages":[{"role":"user","content":"q"}]}`), "request")
	})
	plugin.store.appendTo("req-y", base, streamDelta{Text: "answer"}, "stream")
	_, _ = handleComplete(mustJSON(t, requestCompletion{
		RequestID: "req-y", TraceID: "trace-y", Outcome: "succeeded",
		StartedAt: base, CompletedAt: base.Add(time.Second),
	}))

	traces := plugin.store.drain()
	if len(traces) != 1 {
		t.Fatalf("got %d traces, want 1", len(traces))
	}
	if got := renderParts(traces[0].Completion); got != "answer" {
		t.Fatalf("completion = %q", got)
	}
}

func TestSamplingIsPerTrace(t *testing.T) {
	if !sampled("t", "r", 1) {
		t.Fatal("rate 1 must keep everything")
	}
	if sampled("t", "r", 0) {
		t.Fatal("rate 0 must drop everything")
	}
	a := sampled("trace-abc", "req-1", 0.5)
	b := sampled("trace-abc", "req-2", 0.5)
	if a != b {
		t.Fatal("sampling must be decided per trace, not per request id")
	}
}

func TestContentTruncationIsRecorded(t *testing.T) {
	p := &pending{}
	big := strings.Repeat("x", maxStoredCompletionBytes+100)
	p.appendDelta(streamDelta{Text: big}, "stream")
	if !p.completionTruncated {
		t.Fatal("oversized completion was not marked truncated")
	}
	if len(p.text) != maxStoredCompletionBytes {
		t.Fatalf("stored %d bytes, want %d", len(p.text), maxStoredCompletionBytes)
	}
}

func TestConfigDefaults(t *testing.T) {
	cfg, warnings, err := parseConfig(nil)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if len(warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", warnings)
	}
	if cfg.CaptureContent {
		t.Fatal("capture_content must default to false")
	}
	if cfg.active() {
		t.Fatal("export must be inactive with no endpoint")
	}
}

func TestConfigHeadersRejectControlChars(t *testing.T) {
	cfg, warnings, err := parseConfig([]byte("headers:\n  Authorization: \"Bearer a\\nb\"\n"))
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if _, ok := cfg.Headers["Authorization"]; ok {
		t.Fatal("header with a newline was accepted")
	}
	if len(warnings) == 0 {
		t.Fatal("expected a warning")
	}
}

// PostHog's tool extractor reads `message.parts[]` for parts with type
// tool_call and a name. This mirrors that walk so the assertion is against the
// contract the backend actually implements, not our own shape.
func posthogToolNames(msgs []chatMessage) []string {
	var names []string
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.Type == partToolCall && p.Name != "" {
				names = append(names, p.Name)
			}
		}
	}
	return names
}

func findPart(parts []part, typ string) *part {
	for i := range parts {
		if parts[i].Type == typ {
			return &parts[i]
		}
	}
	return nil
}

// An agent transcript is mostly tool traffic. A tool call must become a
// structured tool_call part: a flattened string renders as prose but is
// invisible to PostHog's extractor, so it never reaches the Tools view.
func TestToolCallsBecomeStructuredParts(t *testing.T) {
	body := `{"messages":[
      {"role":"assistant","content":[
        {"type":"text","text":"Let me look."},
        {"type":"tool_use","id":"toolu_1","name":"read_file","input":{"path":"/etc/hosts","limit":50}}
      ]},
      {"role":"user","content":[
        {"type":"tool_result","tool_use_id":"toolu_1","content":"127.0.0.1 localhost"}
      ]},
      {"role":"assistant","content":[
        {"type":"thinking","thinking":"The file lists loopback."}
      ]}
    ]}`
	msgs := promptMessages([]byte(body))

	names := posthogToolNames(msgs)
	if len(names) != 1 || names[0] != "read_file" {
		t.Fatalf("tool names = %v, want [read_file]", names)
	}

	var call *part
	for _, m := range msgs {
		if p := findPart(m.Parts, partToolCall); p != nil {
			call = p
		}
	}
	if call == nil {
		t.Fatal("no tool_call part")
	}
	if call.ID != "toolu_1" {
		t.Fatalf("tool call id = %q", call.ID)
	}
	// The arguments must be the provider's object, not a quoted string, or a
	// consumer has to parse twice.
	if !strings.Contains(string(call.Arguments), `"/etc/hosts"`) {
		t.Fatalf("tool arguments lost: %s", call.Arguments)
	}

	var result *part
	for _, m := range msgs {
		if p := findPart(m.Parts, partToolCallResp); p != nil {
			result = p
		}
	}
	if result == nil {
		t.Fatal("no tool_call_response part")
	}
	if !strings.Contains(string(result.Response), "127.0.0.1 localhost") {
		t.Fatalf("tool result lost: %s", result.Response)
	}

	var reasoning *part
	for _, m := range msgs {
		if p := findPart(m.Parts, partReasoning); p != nil {
			reasoning = p
		}
	}
	if reasoning == nil || !strings.Contains(reasoning.Content, "loopback") {
		t.Fatalf("reasoning lost: %#v", reasoning)
	}

	// No part may be a bare label standing in for discarded content.
	all := messagesText(msgs)
	if strings.Contains(all, "[tool_use]") || strings.Contains(all, "[tool_result]") {
		t.Fatalf("a part was labelled instead of kept: %s", all)
	}
}

// A streamed tool call arrives as a name and then argument fragments, keyed by
// index. It must be reassembled into one complete call, not left as fragments.
func TestStreamedToolCallIsReassembled(t *testing.T) {
	chunks := []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":""}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"city\":"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}}]}`,
	}
	p := &pending{}
	for _, chunk := range chunks {
		d := extractDelta([]byte(chunk))
		p.appendDelta(d, "stream")
	}
	parts := p.completionSnapshot()

	if len(parts) != 1 {
		t.Fatalf("got %d parts, want 1 tool call: %#v", len(parts), parts)
	}
	if parts[0].Type != partToolCall || parts[0].Name != "get_weather" {
		t.Fatalf("part = %#v", parts[0])
	}
	if string(parts[0].Arguments) != `{"city":"Paris"}` {
		t.Fatalf("arguments = %s, want joined JSON", parts[0].Arguments)
	}
}

// Anthropic streams tool input and reasoning as their own delta types.
func TestAnthropicToolAndReasoningDeltas(t *testing.T) {
	p := &pending{}
	for _, chunk := range []string{
		`data: {"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hmm"}}`,
		`data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"q\":"}}`,
		`data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"\"x\"}"}}`,
	} {
		p.appendDelta(extractDelta([]byte(chunk)), "stream")
	}
	parts := p.completionSnapshot()

	reasoning := findPart(parts, partReasoning)
	if reasoning == nil || !strings.Contains(reasoning.Content, "hmm") {
		t.Fatalf("reasoning dropped: %#v", parts)
	}
	call := findPart(parts, partToolCall)
	if call == nil || string(call.Arguments) != `{"q":"x"}` {
		t.Fatalf("tool input not reassembled: %#v", call)
	}
}

// Non-streaming responses carry tool_calls on the message, not in content.
func TestNonStreamingToolCallsAreStructured(t *testing.T) {
	body := `{"choices":[{"message":{"content":null,"tool_calls":[
      {"id":"call_1","type":"function","function":{"name":"search","arguments":"{\"q\":\"hedgehogs\"}"}}
    ]}}]}`
	parts := completionParts([]byte(body))
	if len(parts) != 1 || parts[0].Type != partToolCall || parts[0].Name != "search" {
		t.Fatalf("parts = %#v", parts)
	}
	if !strings.Contains(string(parts[0].Arguments), "hedgehogs") {
		t.Fatalf("arguments = %s", parts[0].Arguments)
	}
}

// The declared tool catalog must reach gen_ai.tool.definitions, which PostHog
// maps to $ai_tools.
func TestToolDefinitionsAreCaptured(t *testing.T) {
	body := `{"tools":[{"type":"function","function":{"name":"read_file","parameters":{"type":"object"}}}],
	          "messages":[{"role":"user","content":"hi"}]}`
	defs := toolDefinitions([]byte(body))
	if len(defs) == 0 {
		t.Fatal("tool definitions dropped")
	}
	if !strings.Contains(string(defs), "read_file") {
		t.Fatalf("definitions = %s", defs)
	}
	// A request with no tools must not invent the attribute.
	if got := toolDefinitions([]byte(`{"messages":[{"role":"user","content":"hi"}]}`)); got != nil {
		t.Fatalf("definitions emitted without tools: %s", got)
	}
}

// The session id must be emitted under the name PostHog groups on, because a
// custom key is stored but never grouped.
func TestSessionIdUsesSemconvKey(t *testing.T) {
	tr := &finishedTrace{
		TraceID: "t", RequestID: "r", Outcome: "succeeded", SessionID: "claude:abc",
		StartedAt: base, CompletedAt: base.Add(time.Second),
		PromptJSON: []byte(`{"messages":[{"role":"user","content":"hi"}]}`),
		Attempts:   []usageRecord{{Provider: "claude", Model: "m", RequestedAt: base, Latency: time.Second}},
	}
	spans := buildTraceSpans(tr, testConfig(), base)
	for i, span := range spans {
		if got := attrKeys(span.Attributes)["gen_ai.conversation.id"]; got != "claude:abc" {
			t.Fatalf("span %d gen_ai.conversation.id = %q", i, got)
		}
	}
}

func TestPlainTextIsUnchanged(t *testing.T) {
	msgs := promptMessages([]byte(`{"messages":[{"role":"user","content":"just text"}]}`))
	if len(msgs) != 1 || len(msgs[0].Parts) != 1 {
		t.Fatalf("plain text was mangled: %#v", msgs)
	}
	if msgs[0].Parts[0].Type != partText || msgs[0].Parts[0].Content != "just text" {
		t.Fatalf("part = %#v", msgs[0].Parts[0])
	}
	// A text block keeps its text with no type prefix.
	parts := promptMessages([]byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`))
	if parts[0].Parts[0].Content != "hi" {
		t.Fatalf("text part = %q, want it verbatim", parts[0].Parts[0].Content)
	}
}

func TestConfigFieldsAreDeclared(t *testing.T) {
	keys := map[string]bool{}
	for _, f := range configFields() {
		keys[f.Name] = true
	}
	for _, want := range []string{"endpoint", "headers", "capture_content", "require_complete", "sample_rate"} {
		if !keys[want] {
			t.Fatalf("config field %q not declared", want)
		}
	}
}

// The host calls plugin.shutdown during its dlopen preflight, before any
// register, so the loop never started and its channels are nil. Closing a nil
// channel panics, and a panic inside dlopen makes the plugin fail to load.
func TestShutdownBeforeRegisterIsSafe(t *testing.T) {
	resetPlugin(t)
	// No startLoop: simulate the preflight probe.
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("shutdown panicked before register: %v", r)
		}
	}()
	plugin.shutdown()
	// A second shutdown from the real unload must also be safe.
	plugin.shutdown()
}

// The same preflight calls quiesce before any config exists.
func TestQuiesceBeforeRegisterIsSafe(t *testing.T) {
	resetPlugin(t)
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("quiesce panicked before register: %v", r)
		}
	}()
	if _, err := handleMethod(methodPluginQuiesce, nil); err != nil {
		t.Fatalf("quiesce: %v", err)
	}
}

// Register then shutdown is the normal unload path and must not hang.
func TestShutdownAfterRegisterCompletes(t *testing.T) {
	resetPlugin(t)
	if _, err := handleMethod(methodPluginRegister, []byte(`{"schema_version":6}`)); err != nil {
		t.Fatalf("register: %v", err)
	}
	done := make(chan struct{})
	go func() {
		plugin.shutdown()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown after register did not complete")
	}
}

// --- export size -----------------------------------------------------------
// A backend rejects an oversized export request whole, so every span in it is
// lost. These pin the two guards that keep a batch under the limit: content is
// carried once per trace rather than once per span, and the batch is split on
// bytes as well as span count.

func TestContentIsNotDuplicatedAcrossAttemptSpans(t *testing.T) {
	tr := &finishedTrace{
		TraceID: "t", RequestID: "r", Outcome: "succeeded",
		StartedAt: base, CompletedAt: base.Add(time.Second),
		PromptJSON: []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
		Completion: []part{{Type: partText, Content: "hi"}},
		Attempts: []usageRecord{
			{Provider: "claude", Model: "m", RequestedAt: base, Latency: time.Second, Failed: true},
			{Provider: "claude", Model: "m", RequestedAt: base, Latency: time.Second},
			{Provider: "claude", Model: "m", RequestedAt: base, Latency: time.Second},
		},
	}
	spans := buildTraceSpans(tr, testConfig(), base)

	withContent := 0
	for _, span := range spans {
		if attrKeys(span.Attributes)["gen_ai.input.messages"] != "" {
			withContent++
		}
	}
	if withContent != 1 {
		t.Fatalf("content appears on %d spans, want exactly 1", withContent)
	}
}

// With no usage record there is no attempt span, so the root must take the
// content rather than losing it.
func TestContentFallsBackToRootWithoutAttempts(t *testing.T) {
	tr := &finishedTrace{
		TraceID: "t2", RequestID: "r2", Outcome: "succeeded",
		StartedAt: base, CompletedAt: base.Add(time.Second),
		PromptJSON: []byte(`{"messages":[{"role":"user","content":"hello"}]}`),
		Completion: []part{{Type: partText, Content: "hi"}},
	}
	spans := buildTraceSpans(tr, testConfig(), base)
	if got := attrKeys(spans[0].Attributes)["gen_ai.input.messages"]; got == "" {
		t.Fatal("content lost when a trace has no attempts")
	}
}

// A long conversation must be clipped to the per-trace budget, and clipping
// must drop the oldest turns rather than the newest: the most recent exchange
// is the one being traced.
func TestLongPromptIsClippedFromTheFront(t *testing.T) {
	cfg := testConfig()
	cfg.MaxTraceContentBytes = 1000
	cfg.MaxContentChars = 1 << 20

	body := `{"messages":[`
	for i := 0; i < 40; i++ {
		if i > 0 {
			body += ","
		}
		body += `{"role":"user","content":"` + strings.Repeat("a", 100) + `"},{"role":"assistant","content":"` + strings.Repeat("b", 100) + `"}`
	}
	body += `,{"role":"user","content":"THE-NEWEST-TURN"}]}`

	msgs := trimPrompt(promptMessages([]byte(body)), cfg)
	if len(msgs) == 0 {
		t.Fatal("clipping dropped every message")
	}
	total := 0
	for _, m := range msgs {
		for _, p := range m.Parts {
			total += len(p.Content)
		}
	}
	if total > cfg.MaxTraceContentBytes+200 { // one message may exceed the cap alone
		t.Fatalf("clipped prompt is %d bytes, budget %d", total, cfg.MaxTraceContentBytes)
	}
	if !strings.Contains(messagesText(msgs[len(msgs)-1:]), "THE-NEWEST-TURN") {
		t.Fatal("clipping dropped the newest turn instead of the oldest")
	}
	if !strings.Contains(messagesText(msgs[:1]), "earlier messages omitted") {
		t.Fatal("clipping did not mark the removed prefix")
	}
}

func TestCompletionIsClipped(t *testing.T) {
	cfg := testConfig()
	cfg.MaxTraceContentBytes = 100
	out := trimCompletion([]part{{Type: partText, Content: strings.Repeat("x", 500)}}, cfg)
	if len(out) != 1 {
		t.Fatalf("got %d parts", len(out))
	}
	if len(out[0].Content) > 200 {
		t.Fatalf("completion not clipped: %d bytes", len(out[0].Content))
	}
	if !strings.Contains(out[0].Content, "truncated") {
		t.Fatal("clipped completion is not marked")
	}
}

// No batch that leaves the plugin may exceed the backend's body limit. PostHog
// rejects a body over 4 MiB with a 413 and discards every span in the request,
// so the split is checked against the real encoded size, escaping included.
func TestBatchesStayUnderBackendLimit(t *testing.T) {
	cfg := testConfig()
	cfg.MaxBatchBytes = 1 << 20

	var spans []otlpSpan
	for i := 0; i < 40; i++ {
		var a attrs
		// Quotes and newlines encode larger than their raw bytes, which is the
		// case an estimate gets wrong.
		a.str("gen_ai.input.messages", strings.Repeat(`"line"
`, 8000))
		spans = append(spans, otlpSpan{TraceID: "t", SpanID: "s", Name: "s", Attributes: a})
	}

	batches := splitBatches(cfg, spans)
	if len(batches) < 2 {
		t.Fatalf("%d spans of ~96 KiB produced %d batch(es); the byte cap was not applied", len(spans), len(batches))
	}

	total := 0
	for i, batch := range batches {
		total += len(batch.spans)
		body := batch.body(cfg)
		if len(body) > cfg.MaxBatchBytes {
			t.Fatalf("batch %d encodes to %d bytes, over the %d budget", i, len(body), cfg.MaxBatchBytes)
		}
		// The splice must produce valid JSON, or the backend sees a broken body.
		var decoded otlpRequest
		if err := json.Unmarshal(body, &decoded); err != nil {
			t.Fatalf("batch %d is not valid JSON: %v", i, err)
		}
		if got := len(decoded.ResourceSpans[0].ScopeSpans[0].Spans); got != len(batch.spans) {
			t.Fatalf("batch %d has %d spans after encoding, want %d", i, got, len(batch.spans))
		}
	}
	if total != len(spans) {
		t.Fatalf("split kept %d of %d spans", total, len(spans))
	}
}

// A single span larger than the whole budget is still sent, alone: dropping it
// would lose the trace, and only the backend can refuse it.
func TestOversizedSingleSpanIsStillSent(t *testing.T) {
	cfg := testConfig()
	cfg.MaxBatchBytes = 64 << 10

	var a attrs
	a.str("k", strings.Repeat("x", 500*1024))
	batches := splitBatches(cfg, []otlpSpan{{Name: "s", Attributes: a}})

	if len(batches) != 1 || len(batches[0].spans) != 1 {
		t.Fatalf("oversized span was dropped: %d batches", len(batches))
	}
}

// A transient failure must not drop the spans; they are retried.
func TestTransientFailureIsRequeued(t *testing.T) {
	resetPlugin(t)

	var a attrs
	a.str("k", "v")
	spans := []otlpSpan{{Name: "s", Attributes: a}}
	plugin.exp.requeue(spans)

	if got := plugin.exp.takeQueued(); len(got) != 1 {
		t.Fatalf("requeued %d spans, want 1", len(got))
	}
	if got := plugin.exp.takeQueued(); len(got) != 0 {
		t.Fatalf("queue not cleared: %d", len(got))
	}
}

// The retry queue is bounded so a permanently failing endpoint cannot grow
// memory without limit.
func TestRetryQueueIsBounded(t *testing.T) {
	e := newExporter()
	e.requeue(make([]otlpSpan, maxQueuedSpans+50))
	if got := len(e.takeQueued()); got > maxQueuedSpans {
		t.Fatalf("queue grew to %d, cap is %d", got, maxQueuedSpans)
	}
}

// A 413 is the one rejection a smaller batch survives. Before this, the whole
// batch was dropped and every trace in it was lost; live PostHog rejected 386
// exports this way.
func TestOversizedBatchIsSplitRatherThanDropped(t *testing.T) {
	var posts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		posts++
		body, _ := io.ReadAll(req.Body)
		if len(body) > 4096 {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"error":"maximum event size exceeded"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	resetPlugin(t)
	cfg := testConfig()
	cfg.Endpoint = srv.URL
	cfg.ExportTimeout = 5 * time.Second
	plugin.config.set(cfg)
	plugin.exp.configure(cfg)

	var spans []otlpSpan
	for i := 0; i < 32; i++ {
		var a attrs
		a.str("gen_ai.input.messages", strings.Repeat("q", 300))
		spans = append(spans, otlpSpan{TraceID: "t", SpanID: "s", Name: "s", Attributes: a})
	}
	plugin.exportBatch(context.Background(), cfg, spans)

	if posts < 2 {
		t.Fatalf("oversized batch was sent %d time(s); it was dropped instead of split", posts)
	}
	if got := plugin.exp.takeQueued(); len(got) != 0 {
		t.Fatalf("%d spans landed in the retry queue; a 413 is not transient", len(got))
	}
}

// A 503 must be retried, not dropped: a backend restart should not lose the
// traces that happened during it.
func TestServerErrorIsRequeued(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	resetPlugin(t)
	cfg := testConfig()
	cfg.Endpoint = srv.URL
	cfg.ExportTimeout = 5 * time.Second
	plugin.config.set(cfg)
	plugin.exp.configure(cfg)

	var a attrs
	a.str("k", "v")
	plugin.exportBatch(context.Background(), cfg, []otlpSpan{{Name: "s", Attributes: a}})

	if got := plugin.exp.takeQueued(); len(got) != 1 {
		t.Fatalf("%d spans requeued after a 503, want 1", len(got))
	}
}

// --- helpers --------------------------------------------------------------

func attrKeys(list []otlpKeyValue) map[string]string {
	out := map[string]string{}
	for _, kv := range list {
		switch {
		case kv.Value.StringValue != nil:
			out[kv.Key] = *kv.Value.StringValue
		case kv.Value.IntValue != nil:
			out[kv.Key] = *kv.Value.IntValue
		}
	}
	return out
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return raw
}

// A single pasted file can exceed the per-trace cap on its own. It must be
// clipped, or the span it lives in is larger than the backend will accept.
func TestSingleOversizedMessageIsClipped(t *testing.T) {
	cfg := testConfig()
	cfg.MaxTraceContentBytes = 1000
	cfg.MaxContentChars = 1 << 20

	msgs := trimPrompt([]chatMessage{{Role: "user", Parts: []part{{Type: partText, Content: strings.Repeat("x", 50000)}}}}, cfg)
	if len(msgs) != 1 {
		t.Fatalf("got %d messages", len(msgs))
	}
	if n := len(messagesText(msgs)); n > 1200 {
		t.Fatalf("single message kept %d bytes, cap is %d", n, cfg.MaxTraceContentBytes)
	}
}

// Anthropic announces a tool call's name and id in a content_block_start and
// then streams the arguments with neither. Both halves must join into one named
// call, or PostHog's extractor sees a nameless tool_call and skips it.
func TestAnthropicStreamedToolCallIsNamed(t *testing.T) {
	p := &pending{}
	for _, chunk := range []string{
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"read_file","input":{}}}`,
		`data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"path\":"}}`,
		`data: {"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"\"/etc/hosts\"}"}}`,
	} {
		p.appendDelta(extractDelta([]byte(chunk)), "stream")
	}
	parts := p.completionSnapshot()

	if len(parts) != 1 {
		t.Fatalf("got %d parts, want 1: %#v", len(parts), parts)
	}
	if parts[0].Name != "read_file" || parts[0].ID != "toolu_1" {
		t.Fatalf("tool call was not named: %#v", parts[0])
	}
	if string(parts[0].Arguments) != `{"path":"/etc/hosts"}` {
		t.Fatalf("arguments = %s", parts[0].Arguments)
	}
}

// OpenAI interleaves parallel calls by index, so two calls must stay separate.
func TestOpenAIParallelToolCallsStaySeparate(t *testing.T) {
	p := &pending{}
	for _, chunk := range []string{
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c0","function":{"name":"read_file","arguments":""}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c1","function":{"name":"list_dir","arguments":""}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"p\":\"a\"}"}}]}}]}`,
		`data: {"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"{\"p\":\"b\"}"}}]}}]}`,
	} {
		p.appendDelta(extractDelta([]byte(chunk)), "stream")
	}
	parts := p.completionSnapshot()

	if len(parts) != 2 {
		t.Fatalf("got %d parts, want 2: %#v", len(parts), parts)
	}
	byName := map[string]string{}
	for _, pt := range parts {
		byName[pt.Name] = string(pt.Arguments)
	}
	if byName["read_file"] != `{"p":"a"}` || byName["list_dir"] != `{"p":"b"}` {
		t.Fatalf("calls got crossed: %#v", byName)
	}
}

// A real Claude stream announces text and thinking blocks too; those must not
// be mistaken for tool calls.
func TestAnthropicTextAndThinkingBlockStart(t *testing.T) {
	p := &pending{}
	for _, chunk := range []string{
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`data: {"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hmm"}}`,
		`data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"t1","name":"x","input":{}}}`,
	} {
		p.appendDelta(extractDelta([]byte(chunk)), "stream")
	}
	parts := p.completionSnapshot()
	if len(parts) != 2 {
		t.Fatalf("got %d parts, want reasoning + tool call: %#v", len(parts), parts)
	}
	if parts[0].Type != partReasoning || parts[1].Type != partToolCall {
		t.Fatalf("parts = %#v", parts)
	}
}
