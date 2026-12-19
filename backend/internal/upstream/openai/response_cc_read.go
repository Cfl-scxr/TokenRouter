// CC 原生读取供 Responses/Messages 回退复用，回调只处理输出和观察。
package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	logger "github.com/TokenFlux/TokenRouter/internal/infra/telemetry/logging"
	wire "github.com/TokenFlux/TokenRouter/internal/protocol/openai"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// CCResponseOptions 保持每次读取独立的档位观察器及原响应体限制。
type CCResponseOptions struct {
	MaxLineSize               int
	ObserveChunk, ObserveJSON func([]byte)
	ServiceTier               func() string
	ReadBody                  func(io.Reader) ([]byte, error)
	BodyLimitError            error
	WriteError                func(int, string, string)
}

// CCStreamScanState 是 scanCCStream 返回的读取状态快照。
type CCStreamScanState struct {
	// Usage 为 include_usage chunk 中最近一次出现的用量（上游可能重复发送，
	// 总是保留最新值）；终态事件中的用量由调用方在 finalize 阶段自行覆盖。
	Usage wire.ForwardUsage
	// FirstTokenMs 为首个实际输出 chunk（排除 usage-only chunk）的到达时延。
	FirstTokenMs *int
	// ServiceTier 为 SSE chunk 中无歧义的上游实际档位。
	ServiceTier string
	// SawDone 表示上游发出了 [DONE] 哨兵。
	SawDone bool
	// SawData 表示上游至少发过一行有效 SSE data（含 [DONE]），用于区分
	// 真正空响应与“有帧但缺少终止信号”的截断。
	SawData bool
	// SawTerminal 表示上游给出过 [DONE] 之外的终止信号（finish_reason 或用量）。
	SawTerminal bool
	// SawError 表示上游在 SSE 流内显式下发了错误对象。
	SawError bool
	// UpstreamErrorCode 为已清洗的上游错误码，仅用于日志和诊断。
	UpstreamErrorCode string
	// Err 为 scanner 读错误或流内显式错误（客户端 context 取消会原样带出）。
	// 非 nil 时调用方必须跳过 finalize，避免把上游失败伪装成正常收尾。
	Err error
}

// ScanCCStream 保持 CC 分片顺序、原用量覆盖与读取失败处理。
func ScanCCStream(resp *http.Response, options CCResponseOptions, logPrefix, requestID string, startTime time.Time, emit func(*wire.ChatCompletionsChunk)) CCStreamScanState {
	var st CCStreamScanState

	scanner := NewCompatSSEScanner(resp.Body, options.MaxLineSize)
	for scanner.Scan() {
		line := scanner.Text()
		payload, ok := wire.ExtractSSEDataLine(line)
		if !ok {
			continue
		}
		payload = strings.TrimSpace(payload)
		if payload == "" {
			continue
		}
		st.SawData = true
		if payload == "[DONE]" {
			st.SawDone = true
			st.SawTerminal = true
			break
		}
		// HTTP 200 的 SSE 流内错误（如 {"error":{"code":"server_busy"}}）
		// 必须先于 chunk 反序列化识别：否则会被宽容解析成空 chunk 并吞掉。
		if streamErr, ok := extractCCStreamErrorPayload(payload); ok {
			st.SawError = true
			st.UpstreamErrorCode = streamErr.code
			st.Err = NewUpstreamStreamErrorEvent(streamErr.code)
			logger.L().Warn(logPrefix+": upstream reported an error event inside stream",
				zap.String("request_id", requestID),
				zap.String("upstream_error_code", streamErr.code),
			)
			break
		}
		options.ObserveChunk([]byte(payload))
		// 观察上游 CC chunk 回显的 model / service_tier（计费以回显为准）。
		// CC chunk 无 type 字段，按 untyped payload 观察（上游约束：只有终止
		// 事件与无类型 body 报告实际处理档位）。

		if u := wire.ExtractCCStreamUsage(payload); u != nil {
			st.Usage = *u
			st.SawTerminal = true
		}

		var chunk wire.ChatCompletionsChunk
		if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
			logger.L().Warn(logPrefix+": failed to parse chat stream chunk",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
			// 单个无法解析的 chunk 不应阻断后续合法事件；最终工具参数由
			// Responses 转换状态在收尾时单独校验。
			continue
		}
		if st.FirstTokenMs == nil && !wire.IsOpenAIChatUsageOnlyStreamChunk(payload) && wire.ChatChunkStartsResponsesOutput(&chunk) {
			ms := int(time.Since(startTime).Milliseconds())
			st.FirstTokenMs = &ms
		}
		for _, choice := range chunk.Choices {
			if choice.FinishReason != nil && strings.TrimSpace(*choice.FinishReason) != "" {
				st.SawTerminal = true
				break
			}
		}
		emit(&chunk)
	}
	st.ServiceTier = options.ServiceTier()

	if err := scanner.Err(); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.L().Warn(logPrefix+": stream read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
		st.Err = err
	}
	return st
}

// LogCCStreamMissingDoneSentinel 保持 CC 分片顺序、原用量覆盖与读取失败处理。
func LogCCStreamMissingDoneSentinel(logPrefix, requestID string) {
	logger.L().Debug(logPrefix+": upstream stream ended without done sentinel",
		zap.String("request_id", requestID),
	)
}

// ReadCCJSONResponse 保持 CC 分片顺序、原用量覆盖与读取失败处理。
func ReadCCJSONResponse(resp *http.Response, options CCResponseOptions) (*wire.ChatCompletionsResponse, wire.ForwardUsage, error) {
	respBody, err := options.ReadBody(resp.Body)
	if err != nil {
		if !errors.Is(err, options.BodyLimitError) {
			options.WriteError(http.StatusBadGateway, "api_error", "Failed to read upstream response")
		}
		return nil, wire.ForwardUsage{}, fmt.Errorf("read upstream body: %w", err)
	}

	var ccResp wire.ChatCompletionsResponse
	if err := json.Unmarshal(respBody, &ccResp); err != nil {
		options.WriteError(http.StatusBadGateway, "api_error", "Failed to parse upstream response")
		return nil, wire.ForwardUsage{}, fmt.Errorf("parse chat completions response: %w", err)
	}
	options.ObserveJSON(respBody)
	// 观察上游 CC JSON 回显的 model / service_tier（计费以回显为准）。
	// CC JSON 无 type 字段，按 untyped payload 观察（上游约束）。

	usage := wire.ForwardUsage{}
	if parsed, ok := wire.ExtractOpenAIUsageFromJSONBytes(respBody); ok {
		usage = parsed
	}
	return &ccResp, usage, nil
}

// ccStreamErrorPayload 是从 SSE data 中提取出的流内错误摘要。
type ccStreamErrorPayload struct {
	code string
}

// extractCCStreamErrorPayload 识别 chat completions SSE 流中的顶层 error 对象。
// 只返回错误码，绝不把上游 message 带入对客响应或日志字段。
func extractCCStreamErrorPayload(payload string) (ccStreamErrorPayload, bool) {
	root := gjson.Parse(payload)
	// 只把对象形态的顶层 error 视为流内错误；"error": null、字符串或
	// 缺省都不应误判为上游报错。
	if errField := root.Get("error"); errField.IsObject() {
		code := errField.Get("code").String()
		if code == "" {
			code = errField.Get("type").String()
		}
		return ccStreamErrorPayload{code: code}, true
	}
	// 少数兼容上游使用 {"type":"error","code":"..."} 且不带 choices。
	if strings.EqualFold(strings.TrimSpace(root.Get("type").String()), "error") &&
		!root.Get("choices").Exists() {
		return ccStreamErrorPayload{code: root.Get("code").String()}, true
	}
	return ccStreamErrorPayload{}, false
}
