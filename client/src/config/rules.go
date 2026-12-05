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

// RuntimeRules 返回规则快照，保留密文直到代理命中规则并准备转发请求。
func RuntimeRules(c Config, master []byte) ([]routing.Rule, error) {
	_ = master
	out := make([]routing.Rule, len(c.Rules))
	copy(out, c.Rules)
	for i := range out {
		out[i].Headers = append([]routing.HeaderRule(nil), c.Rules[i].Headers...)
		if out[i].UpstreamID != "" {
			for _, upstream := range c.Upstreams {
				if upstream.ID == out[i].UpstreamID {
					applyUpstream(&out[i], upstream)
					break
				}
			}
		}
	}
	return out, nil
}

// applyUpstream 把上游的地址、类型与压缩设置写入规则，供代理在命中后直接使用。
func applyUpstream(rule *routing.Rule, upstream Upstream) {
	rule.Target = upstream.URL
	rule.UpstreamKind = upstream.Kind
	rule.ForceCompression = false
	rule.RequestCompression = upstream.RequestCompression
	rule.ResponseCompression = append([]string(nil), upstream.ResponseCompression...)
	rule.ReturnCompressed = upstream.ReturnCompressed
	rule.WebSocketCompression = upstream.WebSocketCompression
}

// DefaultUpstream 把 SSEInspector 上游整理成未命中规则时的解析结果。
func DefaultUpstream(c Config) routing.Resolved {
	upstream := c.SSEInspector()
	resolved := routing.Resolved{RuleIndex: -1, Target: upstream.URL, UpstreamKind: upstream.Kind,
		RequestCompression: upstream.RequestCompression, ResponseCompression: append([]string(nil), upstream.ResponseCompression...),
		ReturnCompressed: upstream.ReturnCompressed, WebSocketCompression: upstream.WebSocketCompression}
	if resolved.RequestCompression == "" {
		resolved.RequestCompression = "zstd"
	}
	return resolved
}

// ResolveHeaders 只在已命中规则准备转发时解密其请求头值，并清理临时明文字节。
func ResolveHeaders(generation string, master []byte, ruleIndex int, ruleID string, headers []routing.HeaderRule) ([]routing.HeaderRule, error) {
	resolved := make([]routing.HeaderRule, len(headers))
	copy(resolved, headers)
	for position := range resolved {
		header := &resolved[position]
		if header.Secret == "" {
			continue
		}
		var secret vault.Secret
		if err := json.Unmarshal([]byte(header.Secret), &secret); err != nil {
			return nil, errors.New("请求头密文格式无效")
		}
		id := SecretID(ruleIndex, position, header.Name)
		if ruleID != "" && header.ID != "" {
			id = SecretIDFor(ruleID, header.ID, header.Name)
		}
		plaintext, err := vault.Open(master, generation, id, secret)
		if err != nil {
			return nil, err
		}
		header.Value = string(plaintext)
		clear(plaintext)
	}
	return resolved, nil
}

// SecretID 把凭据身份绑定到规则位置和头名称，防止密文被挪用到其他字段。
func SecretID(index, position int, name string) string {
	return "rule-header:" + strconv.Itoa(index) + ":" + strconv.Itoa(position) + ":" + http.CanonicalHeaderKey(name)
}

// SecretIDFor 为稳定标识创建密文绑定，规则排序和增删不会改变请求头密文的归属。
func SecretIDFor(ruleID, headerID, name string) string {
	return routing.SecretIDFor(ruleID, headerID, name)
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
	return encodeSecret(secret, err)
}

// SealHeaderFor 使用规则与请求头的稳定标识加密凭据，使配置排序变化不影响密文解封。
func (s HeaderSealer) SealHeaderFor(ctx context.Context, ruleID, headerID, name string, plaintext []byte) (string, error) {
	secret, err := vault.Seal(ctx, s.master, s.generation, SecretIDFor(ruleID, headerID, name), plaintext, s.queue)
	return encodeSecret(secret, err)
}

func encodeSecret(secret vault.Secret, err error) (string, error) {
	if err != nil {
		return "", err
	}
	encoded, err := json.Marshal(secret)
	if err != nil {
		return "", errors.New("无法编码请求头密文")
	}
	return string(encoded), nil
}
