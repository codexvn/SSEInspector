package integration_test

import (
	"net/http"
	"net/http/httptest"
	"net/url"

	"sseinspector/client/src/routing"
)

// testAccessKey 是测试代理统一使用的访问密钥。
const testAccessKey = "test-access-key"

// authorized 在测试请求进入代理前补上访问密钥；已有 Authorization 的请求保持不变。
type authorized struct{ handler http.Handler }

func (a authorized) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") == "" {
		r.Header.Set("Authorization", "Bearer "+testAccessKey)
	}
	a.handler.ServeHTTP(w, r)
}

// newServer 启动带测试访问密钥的代理处理器。
func newServer(handler http.Handler) *httptest.Server {
	return httptest.NewServer(authorized{handler})
}

// rootRules 返回覆盖全部路径的规则；节点类型不再配置，由响应头自动识别。
func rootRules(target *url.URL) []routing.Rule {
	return []routing.Rule{{Enabled: true, Prefix: "/", Target: target.String()}}
}
