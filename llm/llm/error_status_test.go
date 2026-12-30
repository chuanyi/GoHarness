package llm

import "testing"

func TestErrorForStatus(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		// Regression: a malformed message order is a rejected request, not a
		// context overflow (it was mislabeled CONTEXT_WINDOW_EXCEEDED).
		{"deepseek tool_calls order", 400, `{"error":{"message":"An assistant message with 'tool_calls' must be followed by tool messages responding to each 'tool_call_id'. (insufficient tool messages following tool_calls message)","type":"invalid_request_error","param":null,"code":"invalid_request_error"}}`, CodeInvalidRequest},
		{"bare 400", 400, "", CodeInvalidRequest},
		{"bare 413", 413, "", CodeInvalidRequest},
		{"openai context_length_exceeded", 400, `{"error":{"code":"context_length_exceeded","message":"This model's maximum context length is 128000 tokens."}}`, CodeContextWindowExceeded},
		{"deepseek max context", 400, `This model's maximum context length is 131072 tokens. However, you requested 140000 tokens`, CodeContextWindowExceeded},
		{"prompt too long", 400, `prompt is too long for the model context window`, CodeContextWindowExceeded},
		{"input exceeds context", 400, `input length exceeds the model's context window`, CodeContextWindowExceeded},
		{"413 too large", 413, `request too large for the model context`, CodeContextWindowExceeded},
		{"auth", 401, "", CodeAuth},
		{"forbidden", 403, "", CodeAuth},
		{"402", 402, "", CodeQuotaExceeded},
		{"insufficient balance 400", 400, `Insufficient Balance`, CodeQuotaExceeded},
		{"quota on 429", 429, `You exceeded your current quota`, CodeQuotaExceeded},
		{"rate limit", 429, `slow down`, CodeRateLimit},
		{"server", 503, "", CodeServer},
		{"server 500", 500, "", CodeServer},
		{"other 4xx", 404, "", CodeProvider},
	}
	for _, c := range cases {
		if got := ErrorForStatus(c.status, c.body); got != c.want {
			t.Errorf("%s: ErrorForStatus(%d) = %s, want %s", c.name, c.status, got, c.want)
		}
	}
}
