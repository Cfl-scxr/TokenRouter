package openai

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

const (
	// OpenAIUpstreamHTTP2StreamErrorCode 表示请求开始后上游 HTTP/2 响应流被重置。
	OpenAIUpstreamHTTP2StreamErrorCode = "upstream_http2_stream_error"
	OpenAIUpstreamStreamReadErrorCode  = "upstream_stream_read_error"
	// OpenAIUpstreamStreamTruncatedCode 表示上游 SSE 流在任何终止信号前干净关闭。
	// 干净 EOF 不携带传输错误；没有此分类时，截断生成会被误认为成功。
	OpenAIUpstreamStreamTruncatedCode = "upstream_stream_truncated"
	// OpenAIUpstreamStreamErrorCode 表示上游在 HTTP 200 SSE 流内显式下发了
	// 错误对象（例如 chat completions 的顶层 error 帧），而不是用 HTTP 状态码报错。
	// 这类错误必须进入失败终态，不能被当成正常结束。
	OpenAIUpstreamStreamErrorCode = "upstream_stream_error"
	// OpenAIUpstreamEmptyCompletionCode 表示上游流正常结束，但既没有可见输出，
	// 也没有工具调用或用量；不能记录为成功完成的空响应。
	OpenAIUpstreamEmptyCompletionCode = "upstream_empty_completion"
)

// ErrOpenAIUpstreamStreamTruncated 表示上游 SSE 流在任何终止信号前以 EOF 结束，且没有读取错误。
var ErrOpenAIUpstreamStreamTruncated = errors.New("upstream stream ended before any terminal chunk")

// ErrOpenAIUpstreamEmptyCompletion 表示上游流已正常结束，但没有可见输出、工具调用或用量。
var ErrOpenAIUpstreamEmptyCompletion = errors.New("upstream stream terminated without output or usage")

// UpstreamStreamErrorEvent 表示上游在 SSE 流内显式下发的错误对象。
// 原始错误报文只用于服务端日志定位；对客只暴露稳定的安全分类，避免泄露上游报文。
type UpstreamStreamErrorEvent struct {
	upstreamCode string
}

// NewUpstreamStreamErrorEvent 构造流内错误，并只保留受限字符集的上游错误码。
func NewUpstreamStreamErrorEvent(upstreamCode string) error {
	return &UpstreamStreamErrorEvent{upstreamCode: sanitizeUpstreamStreamErrorCode(upstreamCode)}
}

func (e *UpstreamStreamErrorEvent) Error() string {
	if e == nil || e.upstreamCode == "" {
		return "upstream stream reported an error event"
	}
	return "upstream stream reported an error event (code=" + e.upstreamCode + ")"
}

// UpstreamCode 返回已清洗的上游错误码，仅供服务端日志和诊断使用。
func (e *UpstreamStreamErrorEvent) UpstreamCode() string {
	if e == nil {
		return ""
	}
	return e.upstreamCode
}

// sanitizeUpstreamStreamErrorCode 只保留可安全写入日志的错误码字符，
// 防止把任意上游文本带入日志字段或对客消息。
func sanitizeUpstreamStreamErrorCode(code string) string {
	const maxLen = 64
	var b strings.Builder
	for _, r := range strings.TrimSpace(code) {
		if b.Len() >= maxLen {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
			b.WriteRune(r)
		}
	}
	return b.String()
}

type UpstreamStreamReadError struct {
	cause         error
	clientCode    string
	clientMessage string
}

func (e *UpstreamStreamReadError) Error() string {
	return fmt.Sprintf("stream usage incomplete: %v", e.cause)
}

func (e *UpstreamStreamReadError) Unwrap() error { return e.cause }

func NewUpstreamStreamReadError(err error) error {
	code, message := ClassifyUpstreamStreamReadError(err)
	return &UpstreamStreamReadError{
		cause:         err,
		clientCode:    code,
		clientMessage: message,
	}
}

// ShouldClassifyUpstreamStreamReadError 只把真实上游传输读取失败交给重试逻辑，
// 客户端取消、请求超时和本地响应体大小限制必须保留原始语义。
func ShouldClassifyUpstreamStreamReadError(err error, localBodyLimit error, contexts ...context.Context) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, localBodyLimit) {
		return false
	}
	for _, ctx := range contexts {
		if ctx != nil && ctx.Err() != nil {
			return false
		}
	}
	return true
}

// OpenAIUpstreamStreamReadErrorDetails 返回上游流读取失败对应的稳定、安全对客分类。
func OpenAIUpstreamStreamReadErrorDetails(err error) (code, message string, ok bool) {
	var streamErr *UpstreamStreamReadError
	if !errors.As(err, &streamErr) || streamErr == nil {
		return "", "", false
	}
	return streamErr.clientCode, streamErr.clientMessage, true
}

func ClassifyUpstreamStreamReadError(err error) (code, message string) {
	if err != nil {
		var streamEvent *UpstreamStreamErrorEvent
		if errors.As(err, &streamEvent) {
			return OpenAIUpstreamStreamErrorCode, "Upstream returned an error event in the response stream"
		}
		if errors.Is(err, ErrOpenAIUpstreamEmptyCompletion) {
			return OpenAIUpstreamEmptyCompletionCode, "Upstream returned an empty response stream"
		}
		if errors.Is(err, ErrOpenAIUpstreamStreamTruncated) {
			return OpenAIUpstreamStreamTruncatedCode, "Upstream response stream ended before completion"
		}
		lower := strings.ToLower(err.Error())
		// net/http 的 HTTP/2 流错误类型未导出，只匹配其稳定传输特征，
		// 绝不把包含 stream ID 等细节的原始错误返回客户端。
		if strings.Contains(lower, "stream error: stream id ") ||
			(strings.Contains(lower, "http2:") && strings.Contains(lower, "stream")) {
			return OpenAIUpstreamHTTP2StreamErrorCode, "Upstream HTTP/2 stream failed"
		}
	}
	return OpenAIUpstreamStreamReadErrorCode, "Upstream response stream was interrupted"
}
