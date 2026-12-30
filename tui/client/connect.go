package client

import (
	"context"
	"errors"
	"go-harness/core/credentials"
	gateway "go-harness/host/typert/gateway"
	"go-harness/llm/llm"
	"go-harness/llm/openaicompat"
	"gocordis/cordis"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	official    = "deepseek-official"
	compatNS    = "llm-pi-ai"
	defaultNS   = "agent-default-model"
	ConnectCost = "测试会向上述地址发送一次简短请求，可能产生费用"
)

type localVault interface {
	credentials.Provider
	ManagedPath() string
	Create(credentials.Ref, string) error
}
type target interface{ ConnectionTarget() (string, string) }
type Setup struct {
	rpc   *InProc
	rt    *llm.LlmRuntime
	vault localVault
	mu    sync.Mutex
}

// NewLocal keeps draft credentials and test requests outside the wire API.
func NewLocal(g *gateway.Gateway, ctx *cordis.Context) *InProc {
	t := NewInProc(g)
	rt, _ := cordis.GetAs[*llm.LlmRuntime](ctx, "llm")
	provider, _ := credentials.Of(ctx)
	v, _ := provider.(localVault)
	if v != nil && rt != nil {
		t.setup = &Setup{rpc: t, rt: rt, vault: v}
	}
	return t
}
func LocalSetup(t Transport) *Setup {
	if p, ok := t.(*InProc); ok {
		return p.setup
	}
	return nil
}

type Connection struct {
	Compatible, Anonymous bool
	Address, Model        string
	Key                   string `json:"-"`
}
type Destination struct{ Address, Model, Source, Ref string }

func (s *Setup) Path() string { return s.vault.ManagedPath() }
func (s *Setup) NeedsConnection(def ModelRef) bool {
	if s == nil {
		return false
	}
	a, ok := s.rt.Resolve(def.Provider)
	if !ok || def.Model == "" {
		return true
	}
	c, ok := a.(interface{ CheckCredential() error })
	return ok && c.CheckCredential() != nil
}
func (s *Setup) Destination(d Connection) Destination {
	if d.Compatible {
		return Destination{Address: strings.TrimRight(strings.TrimSpace(d.Address), "/"), Model: strings.TrimSpace(d.Model)}
	}
	a, _ := s.rt.Resolve(official)
	v, ok := a.(target)
	if !ok {
		return Destination{}
	}
	addr, ref := v.ConnectionTarget()
	if u, err := url.Parse(addr); err != nil || u.User != nil || strings.ContainsAny(addr, "?#") {
		addr = "地址含敏感参数，请检查启动配置"
	}
	info := s.vault.Describe(credentials.Ref(ref))
	return Destination{Address: addr, Model: "deepseek-flash", Ref: ref, Source: info.Source}
}
func (v Destination) Origin() string {
	switch v.Source {
	case "env":
		return "当前使用启动环境 " + v.Ref + "，请修改或移除该变量并重启"
	case "file":
		return "当前使用托管密钥，保存新值将替换它"
	case "project-env":
		return "当前使用项目 .env，保存后优先使用托管密钥"
	case "user-env":
		return "当前使用用户 .env，保存后优先使用托管密钥"
	}
	return ""
}
func (v Destination) Validate(d Connection) error {
	if !d.Compatible && v.Ref == "" {
		return errors.New("DeepSeek 未启用，请检查插件或选择兼容服务")
	}
	u, e := url.Parse(v.Address)
	if e != nil || u.Hostname() == "" || u.User != nil || u.Scheme != "http" && u.Scheme != "https" || strings.ContainsAny(v.Address, "?#\\ \r\n\t") || strings.HasSuffix(strings.ToLower(u.Path), "/chat/completions") {
		return errors.New("请填写 http(s) 服务基址，不含账号、查询参数或 /chat/completions")
	}
	if port := u.Port(); port != "" {
		n, e := strconv.Atoi(port)
		if e != nil || n < 1 || n > 65535 {
			return errors.New("请检查 API 地址端口")
		}
	}
	if v.Model == "" || strings.IndexFunc(v.Model, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return errors.New("请填写不含空格的模型 ID")
	}
	if v.Source == "env" {
		return errors.New(v.Origin())
	}
	if d.Compatible && d.Anonymous {
		return nil
	}
	if strings.TrimSpace(d.Key) == "" || strings.IndexFunc(strings.TrimSpace(d.Key), unicode.IsControl) >= 0 {
		return errors.New("请填写有效 API Key")
	}
	return nil
}

func (s *Setup) Test(ctx context.Context, d Connection) error {
	v := s.Destination(d)
	if err := v.Validate(d); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	key := strings.TrimSpace(d.Key)
	if d.Compatible && d.Anonymous {
		key = ""
	}
	req := openaicompat.Request{BaseURL: v.Address, APIKey: key, ErrPrefix: "连接测试", Options: llm.GenerateOptions{Model: v.Model, Messages: []llm.Message{llm.NewUserMessage("Reply OK")}, MaxTokens: 16, Signal: ctx}}
	if !d.Compatible {
		// As in the official adapter, "none" reserves the small probe budget for text.
		req.DefaultReasoningEffort = "none"
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var received, reasoning, limited bool
	err := openaicompat.Stream(ctx, c, req, func(ch llm.StreamChunk) error {
		switch ch.Type {
		case llm.ChunkTextDelta:
			received = received || strings.TrimSpace(ch.Text) != ""
		case llm.ChunkReasoningDelta:
			reasoning = reasoning || ch.Text != ""
		case llm.ChunkFinish:
			limited = ch.Reason == llm.FinishMaxTokens
		}
		return nil
	})
	if ctx.Err() == context.DeadlineExceeded {
		return errors.New("连接测试超时，请检查网络")
	}
	if ctx.Err() != nil {
		return errors.New("测试已取消")
	}
	if err != nil {
		return err
	}
	switch {
	case received:
		return nil
	case limited:
		return errors.New("模型已响应，测试达到输出上限，未验证文本回复")
	case reasoning:
		return errors.New("模型已返回推理内容，未验证文本回复")
	default:
		return errors.New("服务已响应，未收到有效文本，请检查模型和流式协议")
	}
}
