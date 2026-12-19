package openai

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/TokenFlux/TokenRouter/internal/protocol/bridge"
	wire "github.com/TokenFlux/TokenRouter/internal/protocol/openai"
	"github.com/TokenFlux/TokenRouter/internal/upstream"
)

// recordingSink 记录 Responses 桥实际写给客户端的字节，供回归断言伪成功。
type recordingSink struct {
	data bytes.Buffer
}

func (s *recordingSink) Begin(upstream.OutputHead) error { return nil }
func (s *recordingSink) Emit(event upstream.OutputEvent) error {
	_, _ = s.data.Write(event.Data)
	return nil
}

type ccStreamHookRecorder struct {
	streamErrorCauses []error
	recordedCauses    []error
	emptyRequestIDs   []string
}

func newCCResponsesStreamTestOptionsWithHooks(hooks *ccStreamHookRecorder) RawResponseOptions {
	options := newCCResponsesStreamTestOptions()
	options.StreamErrorFailover = func(err error) error {
		hooks.streamErrorCauses = append(hooks.streamErrorCauses, err)
		// 与生产 failover 路径一样，只输出安全分类。
		return NewUpstreamStreamReadError(err)
	}
	options.RecordStreamError = func(err error) {
		hooks.recordedCauses = append(hooks.recordedCauses, err)
	}
	options.EmptyCompleted = func(requestID string) error {
		hooks.emptyRequestIDs = append(hooks.emptyRequestIDs, requestID)
		return NewUpstreamStreamReadError(ErrOpenAIUpstreamEmptyCompletion)
	}
	return options
}

func newCCResponsesStreamTestOptions() RawResponseOptions {
	return RawResponseOptions{
		Runtime: bridge.Runtime{Now: time.Now, ReadRandom: rand.Read},
		Scanner: func(r io.Reader) *bufio.Scanner {
			return NewCompatSSEScanner(r, 1<<20)
		},
		CC: func() CCResponseOptions {
			return CCResponseOptions{
				MaxLineSize:    1 << 20,
				ObserveChunk:   func([]byte) {},
				ObserveJSON:    func([]byte) {},
				ServiceTier:    func() string { return "" },
				ReadBody:       io.ReadAll,
				BodyLimitError: errors.New("body limit"),
				WriteError:     func(int, string, string) {},
			}
		},
		ReadBody:             io.ReadAll,
		BodyLimitError:       errors.New("body limit"),
		Headers:              func(dst, src http.Header) {},
		WriteError:           func(int, string, string) {},
		Observe:              func([]byte, string) {},
		ObserveSSE:           func(string) {},
		TransformLine:        func(line string) string { return line },
		TransformBody:        func(body []byte) []byte { return body },
		MissingUsage:         func(string, wire.ForwardUsage) error { return nil },
		ServiceTier:          func() string { return "" },
		ResolvedServiceTier:  func() *string { return nil },
		NormalizeServiceTier: func(tier string) string { return tier },
		CacheOutput:          func([]wire.ResponsesOutput) {},
		CacheEvents:          func([]wire.ResponsesStreamEvent) {},
	}
}

func ccStreamTestResponse(body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func sseData(payload string) string { return "data: " + payload + "\n\n" }

// streamEventTypes 提取 Responses SSE 的事件类型序列，并保留 [DONE] 哨兵。
func streamEventTypes(t *testing.T, out string) []string {
	t.Helper()
	var types []string
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
		if payload == "[DONE]" {
			types = append(types, "[DONE]")
			continue
		}
		var event struct {
			Type string `json:"type"`
		}
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			t.Fatalf("invalid Responses SSE payload %q: %v", payload, err)
		}
		types = append(types, event.Type)
	}
	return types
}

func TestResponsesBridge_UpstreamErrorEvent_DoesNotFakeCompletion(t *testing.T) {
	body := sseData(`{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`) +
		sseData(`{"error":{"message":"simulated upstream busy","type":"server_error","code":"server_busy"}}`) +
		sseData("[DONE]")
	sink := &recordingSink{}
	output := upstream.NewOutputContext(sink)

	result, err := ReadCCAsResponsesStreaming(output, ccStreamTestResponse(body), newCCResponsesStreamTestOptions(),
		"gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)

	if err == nil {
		t.Fatalf("upstream error event must not be swallowed; result=%+v output=%s", result, sink.data.String())
	}
	types := streamEventTypes(t, sink.data.String())
	for _, eventType := range types {
		if eventType == "response.completed" {
			t.Fatalf("upstream error must not terminate with response.com: %v", types)
		}
	}
	if strings.Contains(sink.data.String(), "simulated upstream busy") {
		t.Fatalf("raw upstream error message leaked to client: %s", sink.data.String())
	}
}

func TestResponsesBridge_RoleOnlyDone_DoesNotFakeCompletion(t *testing.T) {
	body := sseData(`{"id":"chatcmpl-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`) +
		sseData("[DONE]")
	sink := &recordingSink{}
	output := upstream.NewOutputContext(sink)

	_, err := ReadCCAsResponsesStreaming(output, ccStreamTestResponse(body), newCCResponsesStreamTestOptions(),
		"gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)

	if err == nil {
		t.Fatalf("role-only stream with no output or usage must not be reported as success: %s", sink.data.String())
	}
	for _, eventType := range streamEventTypes(t, sink.data.String()) {
		if eventType == "response.completed" {
			t.Fatalf("empty stream must not emit response.completed: %s", sink.data.String())
		}
	}
}

// streamEventPayloads 返回 Responses SSE 中除 [DONE] 外的事件对象。
func streamEventPayloads(t *testing.T, out string) []map[string]any {
	t.Helper()
	var events []map[string]any
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
		if payload == "[DONE]" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(payload), &event); err != nil {
			t.Fatalf("invalid Responses SSE payload %q: %v", payload, err)
		}
		events = append(events, event)
	}
	return events
}

func requireSafeStreamError(t *testing.T, err error, wantCode string) {
	t.Helper()
	code, message, ok := OpenAIUpstreamStreamReadErrorDetails(err)
	if !ok {
		t.Fatalf("expected typed upstream stream error, got %T: %v", err, err)
	}
	if code != wantCode {
		t.Fatalf("unexpected safe error code: got %q want %q (message=%q)", code, wantCode, message)
	}
	if strings.Contains(message, "simulated upstream busy") {
		t.Fatalf("safe client message leaked upstream text: %q", message)
	}
}

func TestResponsesBridge_UpstreamErrorEventUsesSafeCategory(t *testing.T) {
	body := sseData(`{"choices":[{"index":0,"delta":{"role":"assistant"}}]}`) +
		sseData(`{"error":{"message":"simulated upstream busy","type":"server_error","code":"server_busy"}}`) +
		sseData("[DONE]")
	sink := &recordingSink{}
	hooks := &ccStreamHookRecorder{}

	_, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), ccStreamTestResponse(body),
		newCCResponsesStreamTestOptionsWithHooks(hooks), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)

	requireSafeStreamError(t, err, OpenAIUpstreamStreamErrorCode)
	if len(hooks.streamErrorCauses) != 1 {
		t.Fatalf("expected one pre-output failover, got %d", len(hooks.streamErrorCauses))
	}
	if len(hooks.emptyRequestIDs) != 0 {
		t.Fatalf("stream error must not be classified as empty completion: %v", hooks.emptyRequestIDs)
	}
	if sink.data.Len() != 0 {
		t.Fatalf("no bytes may be committed before failover, got: %s", sink.data.String())
	}
}

func TestResponsesBridge_DoneOnlyStreamFailsOverAsEmpty(t *testing.T) {
	sink := &recordingSink{}
	hooks := &ccStreamHookRecorder{}

	_, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), ccStreamTestResponse(sseData("[DONE]")),
		newCCResponsesStreamTestOptionsWithHooks(hooks), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)

	requireSafeStreamError(t, err, OpenAIUpstreamEmptyCompletionCode)
	if len(hooks.emptyRequestIDs) != 1 {
		t.Fatalf("expected one empty-completion failover, got %d", len(hooks.emptyRequestIDs))
	}
	if sink.data.Len() != 0 {
		t.Fatalf("empty stream must not write success bytes: %s", sink.data.String())
	}
}

func TestResponsesBridge_RoleOnlyDoneFailsOverAsEmpty(t *testing.T) {
	body := sseData(`{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`) + sseData("[DONE]")
	sink := &recordingSink{}
	hooks := &ccStreamHookRecorder{}

	_, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), ccStreamTestResponse(body),
		newCCResponsesStreamTestOptionsWithHooks(hooks), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)

	requireSafeStreamError(t, err, OpenAIUpstreamEmptyCompletionCode)
	if len(hooks.emptyRequestIDs) != 1 {
		t.Fatalf("expected one empty-completion failover, got %d", len(hooks.emptyRequestIDs))
	}
	if sink.data.Len() != 0 {
		t.Fatalf("role-only stream must not write success bytes: %s", sink.data.String())
	}
}

func TestResponsesBridge_ZeroUsageOnlyFailsOverAsEmpty(t *testing.T) {
	// 只有角色帧和全 0 用量：用量没有结算信号，不能当作成功完成。
	body := sseData(`{"choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0,"total_tokens":0}}`) +
		sseData("[DONE]")
	sink := &recordingSink{}
	hooks := &ccStreamHookRecorder{}

	_, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), ccStreamTestResponse(body),
		newCCResponsesStreamTestOptionsWithHooks(hooks), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)

	requireSafeStreamError(t, err, OpenAIUpstreamEmptyCompletionCode)
	if len(hooks.emptyRequestIDs) != 1 {
		t.Fatalf("zero-usage-only stream must be treated as empty completion, got %d", len(hooks.emptyRequestIDs))
	}
	if sink.data.Len() != 0 {
		t.Fatalf("zero-usage empty stream must not write success bytes: %s", sink.data.String())
	}
}

func TestResponsesBridge_NonNullableErrorFieldIsNotStreamError(t *testing.T) {
	// 兼容上游在正常完成帧上带 "error": null，不能误判成流内错误。
	body := sseData(`{"choices":[{"index":0,"delta":{"content":"hi"}}],"error":null}`) +
		sseData(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`) +
		sseData("[DONE]")
	sink := &recordingSink{}
	hooks := &ccStreamHookRecorder{}

	_, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), ccStreamTestResponse(body),
		newCCResponsesStreamTestOptionsWithHooks(hooks), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)
	if err != nil {
		t.Fatalf(`"error": null must not be treated as a stream error: %v`, err)
	}
	if len(hooks.streamErrorCauses) != 0 {
		t.Fatalf(`"error": null must not trigger failover: %v`, hooks.streamErrorCauses)
	}
	types := streamEventTypes(t, sink.data.String())
	if !containsString(types, "response.completed") {
		t.Fatalf(`"error": null`+` stream must complete normally: %v`, types)
	}
}

func TestResponsesBridge_RoleOnlyEOFIsTruncated(t *testing.T) {
	body := sseData(`{"choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`)
	sink := &recordingSink{}
	hooks := &ccStreamHookRecorder{}

	_, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), ccStreamTestResponse(body),
		newCCResponsesStreamTestOptionsWithHooks(hooks), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)

	requireSafeStreamError(t, err, OpenAIUpstreamStreamTruncatedCode)
	if len(hooks.streamErrorCauses) != 1 || !errors.Is(hooks.streamErrorCauses[0], ErrOpenAIUpstreamStreamTruncated) {
		t.Fatalf("expected truncation cause, got %v", hooks.streamErrorCauses)
	}
	if sink.data.Len() != 0 {
		t.Fatalf("truncated empty stream must not write success bytes: %s", sink.data.String())
	}
}

func TestResponsesBridge_PartialOutputThenErrorReportsFailedTerminal(t *testing.T) {
	body := sseData(`{"choices":[{"index":0,"delta":{"role":"assistant"}}]}`) +
		sseData(`{"choices":[{"index":0,"delta":{"content":"Hello"}}]}`) +
		sseData(`{"error":{"message":"simulated upstream busy","type":"server_error","code":"server_busy"}}`)
	sink := &recordingSink{}
	hooks := &ccStreamHookRecorder{}

	_, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), ccStreamTestResponse(body),
		newCCResponsesStreamTestOptionsWithHooks(hooks), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)

	requireSafeStreamError(t, err, OpenAIUpstreamStreamErrorCode)
	if len(hooks.streamErrorCauses) != 0 {
		t.Fatalf("already-started stream must not fail over: %v", hooks.streamErrorCauses)
	}
	if len(hooks.recordedCauses) != 1 {
		t.Fatalf("expected stream error to be recorded for ops, got %d", len(hooks.recordedCauses))
	}
	types := streamEventTypes(t, sink.data.String())
	if !containsString(types, "response.output_text.delta") {
		t.Fatalf("partial text must be delivered before the failure: %v", types)
	}
	if containsString(types, "response.completed") || containsString(types, "[DONE]") {
		t.Fatalf("failed stream must not look successful: %v", types)
	}
	if strings.Contains(sink.data.String(), "simulated upstream busy") {
		t.Fatalf("raw upstream message leaked: %s", sink.data.String())
	}
}

func TestResponsesBridge_NormalTextCompletes(t *testing.T) {
	body := sseData(`{"choices":[{"index":0,"delta":{"role":"assistant"}}]}`) +
		sseData(`{"choices":[{"index":0,"delta":{"content":"Hel"}}]}`) +
		sseData(`{"choices":[{"index":0,"delta":{"content":"lo"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`) +
		sseData("[DONE]")
	sink := &recordingSink{}
	hooks := &ccStreamHookRecorder{}

	result, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), ccStreamTestResponse(body),
		newCCResponsesStreamTestOptionsWithHooks(hooks), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)
	if err != nil {
		t.Fatalf("normal text stream must succeed: %v", err)
	}
	if len(hooks.streamErrorCauses)+len(hooks.emptyRequestIDs)+len(hooks.recordedCauses) != 0 {
		t.Fatalf("normal text must not trigger failure hooks")
	}
	if result == nil || result.Usage.OutputTokens != 2 {
		t.Fatalf("usage must be preserved, got %+v", result)
	}
	types := streamEventTypes(t, sink.data.String())
	if !containsString(types, "response.completed") || !containsString(types, "[DONE]") {
		t.Fatalf("normal stream must terminate successfully: %v", types)
	}
	if containsString(types, "response.failed") {
		t.Fatalf("normal stream must not emit failure: %v", types)
	}
}

func TestResponsesBridge_ToolArgumentDeltasAreNotDuplicated(t *testing.T) {
	body := sseData(`{"choices":[{"index":0,"delta":{"role":"assistant"}}]}`) +
		sseData(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`) +
		sseData(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Paris\"}"}}]}}]}`) +
		sseData(`{"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`) +
		sseData("[DONE]")
	sink := &recordingSink{}
	hooks := &ccStreamHookRecorder{}

	_, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), ccStreamTestResponse(body),
		newCCResponsesStreamTestOptionsWithHooks(hooks), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)
	if err != nil {
		t.Fatalf("tool call stream must succeed: %v", err)
	}

	var argumentDeltas strings.Builder
	for _, event := range streamEventPayloads(t, sink.data.String()) {
		if event["type"] == "response.function_call_arguments.delta" {
			argumentDeltas.WriteString(event["delta"].(string))
		}
	}
	if argumentDeltas.String() != `{"city":"Paris"}` {
		t.Fatalf("tool arguments were duplicated or reordered: %q", argumentDeltas.String())
	}
	if !containsString(streamEventTypes(t, sink.data.String()), "response.completed") {
		t.Fatalf("tool stream must complete")
	}
}

func TestResponsesBridge_LengthFinishRemainsIncomplete(t *testing.T) {
	body := sseData(`{"choices":[{"index":0,"delta":{"content":"partial"}}]}`) +
		sseData(`{"choices":[{"index":0,"delta":{},"finish_reason":"length"}]}`) +
		sseData("[DONE]")
	sink := &recordingSink{}

	_, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), ccStreamTestResponse(body),
		newCCResponsesStreamTestOptionsWithHooks(&ccStreamHookRecorder{}), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)
	if err != nil {
		t.Fatalf("length finish is a legitimate incomplete terminal: %v", err)
	}
	completed := false
	for _, event := range streamEventPayloads(t, sink.data.String()) {
		if event["type"] != "response.completed" {
			continue
		}
		completed = true
		response := event["response"].(map[string]any)
		if response["status"] != "incomplete" {
			t.Fatalf("length finish must stay incomplete, got %v", response["status"])
		}
		if details, ok := response["incomplete_details"].(map[string]any); !ok || details["reason"] != "max_output_tokens" {
			t.Fatalf("length finish must report max_output_tokens: %v", response["incomplete_details"])
		}
	}
	if !completed {
		t.Fatalf("length stream must emit a terminal response.completed event")
	}
}

func TestResponsesBridge_ReasoningOnlyCompletes(t *testing.T) {
	body := sseData(`{"choices":[{"index":0,"delta":{"reasoning_content":"think"}}]}`) +
		sseData(`{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`) +
		sseData("[DONE]")
	sink := &recordingSink{}
	hooks := &ccStreamHookRecorder{}

	_, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), ccStreamTestResponse(body),
		newCCResponsesStreamTestOptionsWithHooks(hooks), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)
	if err != nil {
		t.Fatalf("reasoning-only stream must succeed: %v", err)
	}
	if len(hooks.emptyRequestIDs) != 0 {
		t.Fatalf("reasoning output must not be treated as empty")
	}
	types := streamEventTypes(t, sink.data.String())
	if !containsString(types, "response.reasoning_summary_text.delta") || !containsString(types, "response.completed") {
		t.Fatalf("reasoning lifecycle must be preserved: %v", types)
	}
}

// failingReader 模拟上游在若干完整 SSE 帧之后断网。
type failingReader struct {
	data []byte
	err  error
}

func (r *failingReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestResponsesBridge_NetworkErrorBeforeOutputFailsOver(t *testing.T) {
	body := sseData(`{"choices":[{"index":0,"delta":{"role":"assistant"}}]}`)
	resp := ccStreamTestResponse("")
	resp.Body = io.NopCloser(&failingReader{data: []byte(body), err: errors.New("connection reset by peer")})
	sink := &recordingSink{}
	hooks := &ccStreamHookRecorder{}

	_, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), resp,
		newCCResponsesStreamTestOptionsWithHooks(hooks), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)

	requireSafeStreamError(t, err, OpenAIUpstreamStreamReadErrorCode)
	if len(hooks.streamErrorCauses) != 1 {
		t.Fatalf("pre-output network error must fail over, got %v", hooks.streamErrorCauses)
	}
	if sink.data.Len() != 0 {
		t.Fatalf("pre-output network error must not write success bytes: %s", sink.data.String())
	}
}

func TestResponsesBridge_ClientCancellationIsNotUpstreamFailure(t *testing.T) {
	body := sseData(`{"choices":[{"index":0,"delta":{"content":"partial"}}]}`)
	resp := ccStreamTestResponse("")
	resp.Body = io.NopCloser(&failingReader{data: []byte(body), err: context.Canceled})
	sink := &recordingSink{}
	hooks := &ccStreamHookRecorder{}

	_, err := ReadCCAsResponsesStreaming(upstream.NewOutputContext(sink), resp,
		newCCResponsesStreamTestOptionsWithHooks(hooks), "gpt-test", "gpt-upstream", nil, time.Now(), nil, nil, false, nil)
	if err != nil {
		t.Fatalf("client cancellation must not be reported as upstream failure: %v", err)
	}
	if len(hooks.streamErrorCauses)+len(hooks.recordedCauses)+len(hooks.emptyRequestIDs) != 0 {
		t.Fatalf("client cancellation must not trigger failover or ops failure")
	}
	types := streamEventTypes(t, sink.data.String())
	if containsString(types, "response.completed") {
		t.Fatalf("cancelled stream must not emit success terminal: %v", types)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
