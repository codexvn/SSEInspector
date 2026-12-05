package config

import (
	"net/http"

	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
)

// RuntimeRules 把每条规则引用的上游地址与压缩设置解析进规则快照，供代理命中后直接使用。
func RuntimeRules(c Config) []routing.Rule {
	out := make([]routing.Rule, len(c.Rules))
	copy(out, c.Rules)
	for i := range out {
		if out[i].UpstreamID != "" {
			for _, upstream := range c.Upstreams {
				if upstream.ID == out[i].UpstreamID {
					applyUpstream(&out[i], upstream)
					break
				}
			}
		}
	}
	return out
}

// DecryptRequestHeaders 在转发前解密带标识的请求头值，解密出的明文不离开请求头副本。
// 主密钥由调用方持有并在使用后清理；本函数不保留明文副本。
func DecryptRequestHeaders(c Config, master []byte, header http.Header) error {
	return routing.DecryptHeaders(header, func(value string) ([]byte, bool, error) {
		return vault.OpenHeaderValue(master, c.Generation, value)
	})
}

// applyUpstream 把上游的地址与压缩设置写入规则，供代理在命中后直接使用。
func applyUpstream(rule *routing.Rule, upstream Upstream) {
	rule.Target = upstream.URL
	rule.ForceCompression = false
	rule.RequestCompression = upstream.RequestCompression
	rule.ResponseCompression = append([]string(nil), upstream.ResponseCompression...)
	rule.ReturnCompressed = upstream.ReturnCompressed
	rule.WebSocketCompression = upstream.WebSocketCompression
}
