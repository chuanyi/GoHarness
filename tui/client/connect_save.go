package client

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"go-harness/core/credentials"
	"go-harness/llm/llm"
	"net/url"
	"strings"
	"time"
)

type setupSection struct {
	NS       string
	Revision int
	Value    map[string]any
}

func (s *Setup) sections() (map[string]setupSection, error) {
	var desc struct {
		Writable   bool
		Namespaces []setupSection
	}
	if s.rpc.Call("settings.describe", struct{}{}, &desc) != nil || !desc.Writable {
		return nil, errors.New("无法写入设置，请检查数据目录权限")
	}
	ns := map[string]setupSection{}
	for _, n := range desc.Namespaces {
		ns[n.NS] = n
	}
	if ns[defaultNS].NS == "" {
		return nil, errors.New("默认模型设置不可用")
	}
	return ns, nil
}

// Stable pairs let a retry reuse a partially created route.
func (s *Setup) allocate(n setupSection, v Destination, anonymous bool) (id, ref string, exists bool) {
	routes, _ := n.Value["providers"].(map[string]any)
	for i := 0; i < 100; i++ {
		digest := sha256.Sum256([]byte(fmt.Sprintf("%s\n%s\n%t\n%d", v.Address, v.Model, anonymous, i)))
		id = fmt.Sprintf("api-%x", digest[:5])
		ref = fmt.Sprintf("HARNESS_%X_KEY", digest[:5])
		if anonymous {
			ref = ""
		}
		route, occupied := routes[id]
		record, _ := route.(map[string]any)
		shared := false
		for _, provider := range s.rt.ListProviders() {
			if provider.ID == id || ref == "" {
				continue
			}
			a, _ := s.rt.Resolve(provider.ID)
			if t, ok := a.(target); ok {
				_, other := t.ConnectionTarget()
				if other == ref {
					shared = true
				}
			}
		}
		for k, other := range routes {
			r, _ := other.(map[string]any)
			if ref != "" && k != id && r["apiKeyEnv"] == ref {
				shared = true
			}
		}
		if shared {
			continue
		}
		if occupied {
			models, _ := record["models"].([]any)
			if len(models) == 1 {
				m, _ := models[0].(map[string]any)
				if record["baseURL"] == v.Address && record["apiKeyEnv"] == ref && record["api"] == "openai-completions" && m["id"] == v.Model {
					return id, ref, true
				}
			}
			continue
		}
		if _, used := s.rt.Resolve(id); used || ref != "" && s.vault.Describe(credentials.Ref(ref)).Configured {
			continue
		}
		return id, ref, false
	}
	return "", "", false
}
func (s *Setup) add(n setupSection, v Destination, id, ref string) error {
	u, _ := url.Parse(v.Address)
	fields := map[string]any{"displayName": u.Host, "baseURL": v.Address, "api": "openai-completions", "apiKeyEnv": ref, "models": []any{map[string]string{"id": v.Model}}}
	var ops []map[string]any
	for k, x := range fields {
		ops = append(ops, map[string]any{"op": "set", "path": []string{"providers", id, k}, "value": x})
	}
	if s.rpc.Call("settings.mutate", map[string]any{"ns": compatNS, "expectedRevision": n.Revision, "ops": ops}, nil) != nil {
		return errors.New("服务设置写入失败，请刷新后重试")
	}
	return nil
}

var ErrReplace = errors.New("此连接已有密钥，再次保存将替换该连接的密钥")

func (s *Setup) Save(d Connection, replace bool) (ModelRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.Destination(d)
	var zero ModelRef
	if err := v.Validate(d); err != nil {
		return zero, err
	}
	sections, err := s.sections()
	if err != nil {
		return zero, err
	}
	id, ref := official, v.Ref
	if d.Compatible {
		n := sections[compatNS]
		if n.NS == "" {
			return zero, errors.New("兼容服务已禁用，请在设置中启用")
		}
		var exists bool
		id, ref, exists = s.allocate(n, v, d.Anonymous)
		if id == "" {
			return zero, errors.New("服务名称冲突，请检查高级设置")
		}
		if !exists {
			if err = s.add(n, v, id, ref); err != nil {
				return zero, err
			}
		}
	}
	// Settings watchers apply provider registrations asynchronously.
	deadline := time.Now().Add(2 * time.Second)
	a, _ := s.rt.Resolve(id)
	for a == nil && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
		a, _ = s.rt.Resolve(id)
	}
	t, ok := a.(target)
	if !ok {
		return zero, errors.New("服务尚未生效，请检查模型设置后重试")
	}
	// Run the same catalog gate as a real send. Only the pending key may be missing.
	if err := s.rt.CheckInteractiveModel(context.Background(), id, v.Model, true); err != nil {
		if le, ok := llm.AsLlmError(err); !ok || le.Failure.Code != llm.CodeMissingCredential {
			return zero, errors.New("服务或模型目录不可用，请检查模型设置")
		}
	}
	if _, err := s.rt.ResolveModelInfo(context.Background(), id, v.Model); err != nil {
		return zero, errors.New("模型未在此服务中启用，请检查模型 ID")
	}
	addr, activeRef := t.ConnectionTarget()
	if addr != v.Address || activeRef != ref {
		return zero, errors.New("实际服务地址或凭证来源不符，已停止保存")
	}
	if ref != "" {
		r := credentials.Ref(ref)
		info := s.vault.Describe(r)
		if info.Source == "env" {
			return zero, errors.New("启动环境 " + ref + " 优先，请修改或移除并重启")
		}
		if info.Configured && !replace {
			return zero, ErrReplace
		}
		key := strings.TrimSpace(d.Key)
		if info.Configured {
			err = s.vault.Set(r, key)
		} else {
			err = s.vault.Create(r, key)
		}
		if err != nil {
			return zero, errors.New("服务已存在，密钥写入失败，请检查权限后重试，未更新默认模型")
		}
	}
	n := sections[defaultNS]
	if s.rpc.Call("settings.update", map[string]any{"ns": defaultNS, "expectedRevision": n.Revision, "patch": map[string]string{"provider": id, "model": v.Model, "reasoningEffort": ""}}, nil) != nil {
		return zero, errors.New("连接已保存，默认模型更新失败，请重试或在模型设置中选择")
	}
	return ModelRef{Provider: id, Model: v.Model}, nil
}
