package config_test

import (
	"testing"

	"sseinspector/client/src/config"
	"sseinspector/client/src/routing"
)

// 上游的隐藏标识开关必须随配置进入运行时规则和解析结果。
func TestRuntimeRulesCarryHideChainHeaders(t *testing.T) {
	c := config.Config{
		Upstreams: []config.Upstream{
			{ID: "hidden", URL: "https://hidden.example.com", HideChainHeaders: true},
			{ID: "visible", URL: "https://visible.example.com"},
		},
		Rules: []routing.Rule{
			{Enabled: true, Prefix: "/hidden", UpstreamID: "hidden", PathPattern: "/*"},
			{Enabled: true, Prefix: "/visible", UpstreamID: "visible", PathPattern: "/*"},
		},
	}
	rules := config.RuntimeRules(c, nil)
	if !rules[0].HideChainHeaders || rules[1].HideChainHeaders {
		t.Fatalf("隐藏开关未按上游解析: %+v", rules)
	}
	if !routing.Resolve("", "/hidden/v1/messages", rules).HideChainHeaders {
		t.Fatal("路径规则应携带隐藏标识开关")
	}
	if routing.Resolve("", "/visible/v1/messages", rules).HideChainHeaders {
		t.Fatal("未开启的上游不应隐藏标识头")
	}
}
