package config

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
)

// RuntimeRules 把配置中的密文请求头解密为明文，供代理在转发时直接使用。
// 主密钥只在启动阶段用于此处的解密，之后由调用方清除；返回的规则持有明文，不应被序列化或记录。
func RuntimeRules(c Config, master []byte) ([]routing.Rule, error) {
	if len(c.Rules) == 0 {
		return nil, nil
	}
	// Secret 以 ID 绑定密钥代和字段，这里的 ID 由规则位置和头名称确定，
	// 因此同一段密文不能被移动到另一个规则或另一个头名称下重放。
	out := make([]routing.Rule, 0, len(c.Rules))
	for index, rule := range c.Rules {
		resolved := rule
		if !rule.Enabled {
			out = append(out, resolved)
			continue
		}
		if len(rule.Headers) > 0 {
			resolved.Headers = make([]routing.HeaderRule, len(rule.Headers))
			copy(resolved.Headers, rule.Headers)
			for position, header := range resolved.Headers {
				if header.Secret == "" {
					continue
				}
				id := SecretID(index, position, header.Name)
				var secret vault.Secret
				if err := json.Unmarshal([]byte(header.Secret), &secret); err != nil {
					return nil, errors.New("请求头密文格式无效")
				}
				plaintext, err := vault.Open(master, c.Generation, id, secret)
				if err != nil {
					return nil, err
				}
				resolved.Headers[position] = routing.HeaderRule{Name: header.Name, Mode: header.Mode, Value: string(plaintext)}
				clear(plaintext)
			}
		}
		out = append(out, resolved)
	}
	return out, nil
}

// SecretID 把凭据身份绑定到规则位置和头名称，防止密文被挪用到其他字段。
func SecretID(index, position int, name string) string {
	return "rule-header:" + strconv.Itoa(index) + ":" + strconv.Itoa(position) + ":" + http.CanonicalHeaderKey(name)
}

// HeaderSealer 持有请求头密封所需的密钥代、主密钥和 nonce 队列；主密钥生命周期由调用方管理。
type HeaderSealer struct {
	generation string
	master     []byte
	queue      *queue.Queue
}

// NewHeaderSealer 为管理页面创建请求头密封器；传入的主密钥由调用方清理。
func NewHeaderSealer(generation string, master []byte, q *queue.Queue) HeaderSealer {
	return HeaderSealer{generation: generation, master: master, queue: q}
}

// SealHeader 加密一条请求头规则的值，返回可直接粘贴到配置文件 secret 字段的 JSON 文本。
// 调用方负责从请求中读取明文，并在调用后清除明文；nonce 在加密前已持久化到队列。
func (s HeaderSealer) SealHeader(ctx context.Context, index, position int, name string, plaintext []byte) (string, error) {
	secret, err := vault.Seal(ctx, s.master, s.generation, SecretID(index, position, name), plaintext, s.queue)
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(secret)
	if err != nil {
		return "", errors.New("无法编码请求头密文")
	}
	return string(encoded), nil
}
