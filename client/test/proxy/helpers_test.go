package proxy_test

import (
	"net/url"

	"sseinspector/client/src/config"
	"sseinspector/client/src/routing"
)

// serverUpstream 把测试服务器整理成 SSEInspector 上游的解析结果，供未命中规则的请求使用。
func serverUpstream(target *url.URL) routing.Resolved {
	return routing.Resolved{RuleIndex: -1, Target: target.String(), UpstreamKind: config.SSEInspectorKind}
}

// directUpstream 把测试服务器整理成直连上游的解析结果。
func directUpstream(target *url.URL) routing.Resolved {
	return routing.Resolved{RuleIndex: -1, Target: target.String()}
}
