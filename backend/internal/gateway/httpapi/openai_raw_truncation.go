package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	forwardcore "github.com/TokenFlux/TokenRouter/internal/gateway/forward"

	gatewayprovider "github.com/TokenFlux/TokenRouter/internal/gateway/provider"
	"github.com/TokenFlux/TokenRouter/internal/ops"
	"github.com/TokenFlux/TokenRouter/internal/routing/capability"
	"github.com/TokenFlux/TokenRouter/internal/upstream/openai"
	"github.com/gin-gonic/gin"
)

const (
	// openAIRawStreamTruncatedUpstreamMessage 是 raw CC 直转路径上游截断的 Ops 消息。
	openAIRawStreamTruncatedUpstreamMessage = "Upstream Chat Completions stream ended before any terminal chunk"
	// openAIRawStreamErrorUpstreamMessage 是上游 HTTP 200 SSE 流内显式 error 帧的 Ops 消息。
	openAIRawStreamErrorUpstreamMessage = "Upstream Chat Completions stream reported an error event"
)

// NewOpenAIRawTruncationFailure 处理"上游截断且尚未向客户端写出任何
// 字节"的情况：响应头还没提交，可以透明换号重试，客户端不会看到半截流。
func NewOpenAIRawTruncationFailure(
	c *gin.Context,
	account *gatewayprovider.ExecutionAccount,
	upstreamRequestID string,
	cause error,
) *forwardcore.UpstreamFailoverError {
	RecordOpenAIRawTruncation(c, account, upstreamRequestID, cause, "failover")
	return newOpenAIRawStreamFailoverError(upstreamRequestID, cause)
}

// NewOpenAIRawStreamErrorFailure 处理上游 HTTP 200 SSE 流内显式 error 帧且
// 尚未向客户端写出语义字节的情况：与截断一样按既有预算透明换号。
// 响应体只携带安全错误类别，不包含上游原始报文。
func NewOpenAIRawStreamErrorFailure(
	c *gin.Context,
	account *gatewayprovider.ExecutionAccount,
	upstreamRequestID string,
	cause error,
) *forwardcore.UpstreamFailoverError {
	RecordOpenAIRawStreamError(c, account, upstreamRequestID, cause, "failover")
	return newOpenAIRawStreamFailoverError(upstreamRequestID, cause)
}

func newOpenAIRawStreamFailoverError(upstreamRequestID string, cause error) *forwardcore.UpstreamFailoverError {
	headers := http.Header{}
	if id := strings.TrimSpace(upstreamRequestID); id != "" {
		headers.Set("x-request-id", id)
	}
	return &forwardcore.UpstreamFailoverError{
		StatusCode:      http.StatusBadGateway,
		ResponseBody:    openAIRawStreamTruncatedErrorBody(cause),
		ResponseHeaders: headers,
	}
}

// RecordOpenAIRawTruncation 把上游截断记入 ops 上下文，使其在错误日志与
// 账号健康度中可见——这正是此前"HTTP 200 假成功"丢掉的信息。
func RecordOpenAIRawTruncation(
	c *gin.Context,
	account *gatewayprovider.ExecutionAccount,
	upstreamRequestID string,
	cause error,
	kind string,
) {
	recordOpenAIRawStreamFailure(c, account, upstreamRequestID, openAIRawStreamTruncatedMessage(cause), kind)
}

// RecordOpenAIRawStreamError 把上游 SSE 流内显式 error 帧记入 Ops，
// 使账号健康度和错误日志能区分“流内错误”与“传输截断”。
func RecordOpenAIRawStreamError(
	c *gin.Context,
	account *gatewayprovider.ExecutionAccount,
	upstreamRequestID string,
	cause error,
	kind string,
) {
	message := openAIRawStreamErrorUpstreamMessage
	var streamEvent *openai.UpstreamStreamErrorEvent
	if errors.As(cause, &streamEvent) && streamEvent.UpstreamCode() != "" {
		// 只拼接已清洗的错误码；上游 message 永不进入 Ops 或对客响应。
		message += " (code=" + streamEvent.UpstreamCode() + ")"
	}
	recordOpenAIRawStreamFailure(c, account, upstreamRequestID, message, kind)
}

func recordOpenAIRawStreamFailure(
	c *gin.Context,
	account *gatewayprovider.ExecutionAccount,
	upstreamRequestID string,
	message string,
	kind string,
) {
	if c == nil {
		return
	}
	platform := capability.PlatformOpenAI
	accountID := int64(0)
	accountName := ""
	if account != nil {
		platform = account.Record.Platform
		accountID = account.Record.ID
		accountName = account.Record.Name
	}
	SetOpsUpstreamError(c, http.StatusBadGateway, message, "")
	AppendOpsUpstreamError(c, ops.OpsUpstreamErrorEvent{
		Platform:           platform,
		AccountID:          accountID,
		AccountName:        accountName,
		UpstreamStatusCode: http.StatusBadGateway,
		UpstreamRequestID:  strings.TrimSpace(upstreamRequestID),
		Kind:               kind,
		Message:            message,
	})
}

// openAIRawStreamTruncatedMessage 拼出 Ops 消息：干净 EOF 没有底层错误可带，
// 传输层错误（connection reset / http2 stream error）则保留原因以便定位。
func openAIRawStreamTruncatedMessage(cause error) string {
	if cause == nil || errors.Is(cause, openai.ErrOpenAIUpstreamStreamTruncated) {
		return openAIRawStreamTruncatedUpstreamMessage
	}
	return openAIRawStreamTruncatedUpstreamMessage + ": " + cause.Error()
}

// openAIRawStreamTruncatedErrorBody 构造 failover 错误体，code/message 与
// 写出后走 openAIUpstreamStreamReadError 的客户端分类保持一致。
func openAIRawStreamTruncatedErrorBody(cause error) []byte {
	code, message := openai.ClassifyUpstreamStreamReadError(cause)
	body, err := json.Marshal(map[string]any{
		"error": map[string]any{
			"type":    "upstream_error",
			"code":    code,
			"message": message,
		},
	})
	if err != nil {
		return []byte(`{"error":{"type":"upstream_error","code":"` + openai.OpenAIUpstreamStreamTruncatedCode +
			`","message":"Upstream response stream ended before completion"}}`)
	}
	return body
}
