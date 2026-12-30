package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Only local labels and classification results may cross the provider boundary.
// Bodies, request IDs, transport errors and redirect URLs can all echo credentials.
func providerError(prefix string, status int, detail string) *LlmError {
	code := ErrorForStatus(status, detail)
	hint := "模型服务返回异常，请检查 API 地址、模型 ID 和权限"
	switch code {
	case CodeAuth:
		hint = "API Key 无效、已过期或没有权限，请检查密钥及其来源"
	case CodeQuotaExceeded:
		hint = "额度不足，请检查余额"
	case CodeRateLimit:
		hint = "请求过于频繁，请稍后重试"
	case CodeContextWindowExceeded:
		hint = "上下文过长，请压缩对话或新建会话"
	case CodeInvalidRequest:
		hint = "请求被拒绝，请检查模型和输入格式"
	case CodeServer:
		hint = "模型服务暂不可用，请稍后重试"
	}
	if status == 404 {
		hint = "模型或接口不存在，请核对 API 地址和模型 ID"
	}
	if status != 0 {
		prefix += fmt.Sprintf(": HTTP %d", status)
	}
	return &LlmError{Failure: LlmFailure{Code: code, Status: status, Message: prefix + " [" + code + "] " + hint}}
}

func CheckResponse(prefix string, resp *http.Response) error {
	if resp.StatusCode == 200 && !strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "application/json") {
		return nil
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	e := providerError(prefix, resp.StatusCode, string(msg))
	if secs, err := strconv.ParseFloat(resp.Header.Get("retry-after"), 64); err == nil && secs > 0 {
		e.Failure.ProviderRetryAfterMs = int64(secs * 1000)
	}
	return e
}

func StreamFailure(prefix, event, data string) error {
	var v struct {
		Type     string
		Error    json.RawMessage
		Response struct {
			Status string
			Error  json.RawMessage
		}
	}
	if event == "error" || event == "response.failed" {
		return providerError(prefix, 0, data)
	}
	if !strings.Contains(data, "error") && !strings.Contains(data, "failed") && !strings.Contains(data, "\\u") {
		return nil
	}
	if json.Unmarshal([]byte(data), &v) == nil && (v.Type == "error" || v.Type == "response.failed" || v.Response.Status == "failed" || present(v.Error) || present(v.Response.Error)) {
		return providerError(prefix, 0, data)
	}
	return nil
}
func present(v json.RawMessage) bool { return len(v) > 0 && string(v) != "null" }
func TransportFailure(prefix string, err error) error {
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return NewLlmError(CodeTimeout, prefix+" 请求超时，请检查网络")
	}
	return NewLlmError(CodeNetwork, prefix+" 网络连接失败，请检查 API 地址、代理和服务状态")
}
