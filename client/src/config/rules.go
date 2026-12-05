package config

import (
	"errors"
	"net/http"
	"regexp"

	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
)

// RuntimeRules 把每条规则引用的上游地址、压缩设置与请求头覆盖项解析进规则快照。
// headers 由 RuntimeHeaders 解密得到，键为上游标识。
func RuntimeRules(c Config, headers map[string][]routing.Header) []routing.Rule {
	out := make([]routing.Rule, len(c.Rules))
	copy(out, c.Rules)
	for i := range out {
		if out[i].ModelPattern != "" {
			// 配置保存前已校验表达式，构建规则快照时只编译一次。
			if compiled, err := regexp.Compile("\\A(?:" + out[i].ModelPattern + ")\\z"); err == nil {
				out[i].CompiledModel = compiled
			}
		}
		if out[i].UpstreamID != "" {
			for _, upstream := range c.Upstreams {
				if upstream.ID == out[i].UpstreamID {
					applyUpstream(&out[i], upstream, headers[upstream.ID])
					break
				}
			}
		}
	}
	return out
}

// RuntimeAccessKeys 解密调用方访问密钥；返回空切片表示没有可用密钥，代理会拒绝全部请求。
func RuntimeAccessKeys(c Config, codec SecretCodec) ([]string, error) {
	if len(c.AccessKeys) == 0 {
		return nil, nil
	}
	if codec.Reveal == nil {
		return nil, errors.New("未配置凭据解密")
	}
	out := make([]string, 0, len(c.AccessKeys))
	for _, key := range c.AccessKeys {
		token, err := codec.Reveal(key.Token)
		if err != nil {
			return nil, errors.New("访问密钥解密失败")
		}
		out = append(out, string(token))
	}
	return out, nil
}

// RuntimeHeaders 解密每个上游配置的认证令牌与请求头，返回转发时写入的明文列表。
// 认证令牌固定在列表末尾，因此它总是覆盖同名的自定义请求头。
func RuntimeHeaders(c Config, codec SecretCodec) (map[string][]routing.Header, error) {
	out := make(map[string][]routing.Header, len(c.Upstreams))
	if codec.Reveal == nil {
		for _, upstream := range c.Upstreams {
			if sealed(upstream.AuthToken) || len(upstream.Headers) > 0 {
				return nil, errors.New("未配置凭据解密")
			}
		}
		return out, nil
	}
	for _, upstream := range c.Upstreams {
		var list []routing.Header
		for _, header := range upstream.Headers {
			name, err := codec.Reveal(header.Name)
			if err != nil {
				return nil, errors.New("上游请求头名称解密失败")
			}
			value, err := codec.Reveal(header.Value)
			if err != nil {
				return nil, errors.New("上游请求头值解密失败")
			}
			if !validHeaderName(string(name)) {
				return nil, errors.New("上游请求头名称无效")
			}
			list = append(list, routing.Header{Name: string(name), Value: string(value)})
		}
		if sealed(upstream.AuthToken) {
			token, err := codec.Reveal(upstream.AuthToken)
			if err != nil {
				return nil, errors.New("上游认证令牌解密失败")
			}
			scheme := upstream.AuthScheme
			if scheme == "" {
				scheme = "Bearer"
			}
			list = append(list, routing.Header{Name: "Authorization", Value: scheme + " " + string(token)})
		}
		if len(list) > 0 {
			out[upstream.ID] = list
		}
	}
	return out, nil
}

// validHeaderName 拒绝空名称、分隔符和控制字符；请求头名称不能携带空白。
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, char := range name {
		if char <= ' ' || char >= 0x7f || char == ':' {
			return false
		}
	}
	return true
}

// DecryptRequestHeaders 在转发前解密带标识的请求头值，解密出的明文不离开请求头副本。
// 主密钥由调用方持有并在使用后清理；本函数不保留明文副本。
func DecryptRequestHeaders(c Config, master []byte, header http.Header) error {
	return routing.DecryptHeaders(header, func(value string) ([]byte, bool, error) {
		return vault.OpenHeaderValue(master, c.Generation, value)
	})
}

// applyUpstream 把上游的地址、压缩设置与解密后的请求头写入规则。
func applyUpstream(rule *routing.Rule, upstream Upstream, headers []routing.Header) {
	rule.Headers = headers
	rule.Target = upstream.URL
	rule.ForceCompression = false
	rule.RequestCompression = upstream.RequestCompression
	rule.ResponseCompression = append([]string(nil), upstream.ResponseCompression...)
	rule.ReturnCompressed = upstream.ReturnCompressed
	rule.WebSocketCompression = upstream.WebSocketCompression
	rule.HideChainHeaders = upstream.HideChainHeaders
}
