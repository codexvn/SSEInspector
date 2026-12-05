package integration_test

import (
	"net/url"

	"sseinspector/client/src/routing"
)

// rootRules 返回覆盖全部路径的规则；节点类型不再配置，由响应头自动识别。
func rootRules(target *url.URL) []routing.Rule {
	return []routing.Rule{{Enabled: true, Prefix: "/", Target: target.String()}}
}
