package routing_test

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"sseinspector/client/src/routing"
)

func TestResolve(t *testing.T) {
	rules := []routing.Rule{
		{Enabled: false, Prefix: "/", ModelPattern: "provider/model", Target: "disabled"},
		{Enabled: true, Prefix: "/", ModelPattern: "provider/model", Target: "first", ModelRewrite: "actual"},
		{Enabled: true, Prefix: "/", ModelPattern: "provider/model", Target: "second"},
		{Enabled: true, Prefix: "/", ModelPattern: "provider/.*", Target: "prefix-match"},
	}
	got := routing.Resolve("provider/model", "/v1/messages", rules)
	if got.Target != "first" || got.UpstreamModel != "actual" {
		t.Fatalf("模型路由不正确: %+v", got)
	}
	// 正则规则排在精确规则之后，只接管其余符合表达式的模型。
	if got = routing.Resolve("provider/other", "/v1/messages", rules); got.Target != "prefix-match" {
		t.Fatalf("前缀模型模式应命中同前缀模型: %+v", got)
	}
	if got = routing.Resolve("provider/*", "/v1/messages", rules); got.Target != "prefix-match" {
		t.Fatalf("模型名本身含星号时仍按前缀匹配: %+v", got)
	}
	// 未命中任何启用规则时返回空结果，由调用方返回 404。
	if got = routing.Resolve("anything", "/v1/messages", rules[1:2]); got.Target != "" || got.UpstreamModel != "" || got.RuleIndex != -1 {
		t.Fatalf("未命中时应返回空结果: %+v", got)
	}
}

// 前缀按路径分段边界匹配且是一级必填条件；模型名是二级条件，填写时须与前缀同时满足。
func TestModelRegexMatch(t *testing.T) {
	rules := []routing.Rule{
		{Enabled: true, Prefix: "/", ModelPattern: `gpt\.4`, Target: "escaped"},
		{Enabled: true, Prefix: "/", ModelPattern: `gpt-[0-9]+(\.[0-9]+)?`, Target: "regex"},
	}
	for _, tc := range []struct{ model, target string }{
		{"gpt.4", "escaped"}, {"gpt-4.1", "regex"}, {"xgpt-4", ""}, {"gptX4", ""},
	} {
		if got := routing.Resolve(tc.model, "/v1/responses", rules); got.Target != tc.target {
			t.Fatalf("模型 %q 的目标为 %q，期望 %q", tc.model, got.Target, tc.target)
		}
	}
}

func TestResolvePrefix(t *testing.T) {
	rules := []routing.Rule{
		{Enabled: true, Prefix: "/outer", Target: "outer-only"},
		{Enabled: true, Prefix: "/outer", ModelPattern: "m", Target: "both"},
		{Enabled: true, Prefix: "/v1", Target: "prefix-only"},
	}
	cases := []struct {
		model, path, want string
		wantPrefixLength  int
	}{
		{"m", "/outer/v1/messages", "outer-only", len("/outer")},
		{"other", "/outer/v1/messages", "outer-only", len("/outer")},
		{"m", "/v10/messages", "", 0},
		{"other", "/v1/messages", "prefix-only", len("/v1")},
		{"other", "/v10/messages", "", 0},
		{"", "/anything", "", 0},
	}
	for _, tc := range cases {
		got := routing.Resolve(tc.model, tc.path, rules)
		if got.Target != tc.want {
			t.Fatalf("Resolve(%q, %q) 目标 = %q，期望 %q", tc.model, tc.path, got.Target, tc.want)
		}
		if tc.wantPrefixLength != 0 && got.PrefixLength != tc.wantPrefixLength {
			t.Fatalf("Resolve(%q, %q) 前缀长度 = %d，期望 %d", tc.model, tc.path, got.PrefixLength, tc.wantPrefixLength)
		}
	}
	// 未填写前缀的启用规则不参与匹配：前缀是必填的一级条件。
	if got := routing.Resolve("m", "/m", []routing.Rule{{Enabled: true, ModelPattern: "m", Target: "no-prefix"}}); got.RuleIndex != -1 {
		t.Fatalf("空前缀规则不应命中: %+v", got)
	}
	// 规则按顺序取第一条：路径恰为前缀时，排在前面、只填前缀的规则先命中。
	if got := routing.Resolve("m", "/outer", rules); got.Target != "outer-only" || got.PrefixLength != len("/outer") {
		t.Fatalf("路径恰为前缀时应命中并返回前缀长度: %+v", got)
	}
	// 同时要求模型名的规则在模型名为空时不命中。
	if got := routing.Resolve("", "/outer", rules[1:]); got.RuleIndex != -1 {
		t.Fatalf("同时要求模型名的规则在模型名为空时不应命中: %+v", got)
	}
	// 同时填写两项时须全部满足：模型名不符即不命中。
	if got := routing.Resolve("other", "/outer", rules[1:2]); got.RuleIndex != -1 {
		t.Fatalf("同时填写两项的规则在模型名不符时不应命中: %+v", got)
	}
	if got := routing.Resolve("m", "/outer", rules[1:2]); got.Target != "both" {
		t.Fatalf("同时填写两项的规则在两项都满足时应命中: %+v", got)
	}
}

// 路径规则按完整请求路径转发，不读取模型名；与模型规则共用同一个前缀，按顺序取第一条命中项。
func TestResolvePathRule(t *testing.T) {
	rules := []routing.Rule{
		{Enabled: true, Prefix: "/gateway", PathPattern: "/static/*", Target: "static"},
		{Enabled: true, Prefix: "/gateway", PathPattern: "/health", Target: "health"},
		{Enabled: true, Prefix: "/gateway", Target: "model"},
	}
	cases := []struct{ model, path, want string }{
		{"any", "/gateway/static/app.js", "static"},
		{"any", "/gateway/static", "static"},
		{"any", "/gateway/health", "health"},
		{"any", "/gateway/health/detail", "model"},
		{"any", "/other/health", ""},
	}
	for _, tc := range cases {
		got := routing.Resolve(tc.model, tc.path, rules)
		if got.Target != tc.want {
			t.Fatalf("Resolve(%q, %q) 目标 = %q，期望 %q", tc.model, tc.path, got.Target, tc.want)
		}
	}
	// 命中路径规则时前缀同样需要剥离，且不返回模型改写结果。
	got := routing.Resolve("any", "/gateway/health", rules)
	if !got.PathRule || got.PrefixLength != len("/gateway") || got.UpstreamModel != "" {
		t.Fatalf("路径规则结果不正确: %+v", got)
	}
}

// 默认路径规则无论排列位置如何，均在同一前缀内的具体规则之后匹配。
func TestDefaultPathAfterSpecificRules(t *testing.T) {
	rules := []routing.Rule{
		{Enabled: true, Prefix: "/codex", PathPattern: "/*", Target: "default"},
		{Enabled: true, Prefix: "/codex", ModelPattern: "model-a", Target: "model"},
		{Enabled: true, Prefix: "/codex", PathPattern: "/health", Target: "health"},
	}
	for _, tc := range []struct{ model, path, want string }{
		{"model-a", "/codex/v1/responses", "model"},
		{"other", "/codex/health", "health"},
		{"other", "/codex/v1/responses", "default"},
	} {
		if got := routing.Resolve(tc.model, tc.path, rules); got.Target != tc.want {
			t.Fatalf("Resolve(%q, %q) = %q，期望 %q", tc.model, tc.path, got.Target, tc.want)
		}
	}
}

func TestRuleValidate(t *testing.T) {
	valid := []routing.Rule{
		{Enabled: true, Prefix: "/outer", ModelPattern: "a", Target: "http://127.0.0.1:1"},
		{Enabled: true, Prefix: "/", ModelPattern: "a", ModelRewrite: "b"},
		{Enabled: true, Prefix: "/outer", ModelPattern: "a", UpstreamID: "upstream"},
		{Enabled: true, Prefix: "/outer", PathPattern: "/*", Target: "http://127.0.0.1:1"},
		{Enabled: true, Prefix: "/", ModelPattern: "gpt-[0-9]+", Target: "http://127.0.0.1:1"},
		{Enabled: true, Prefix: "/gateway", PathPattern: "/gateway/health", UpstreamID: "upstream"},
		{Enabled: true, Prefix: "/gateway", PathPattern: "/gateway/static/*", UpstreamID: "upstream"},
	}
	for _, rule := range valid {
		if err := rule.Validate(); err != nil {
			t.Fatalf("规则不应被拒绝: %+v %v", rule, err)
		}
	}
	for _, rule := range []routing.Rule{
		{Enabled: true, ModelPattern: "a", Target: "http://127.0.0.1:1"},
		{Enabled: true, ModelPattern: "a", ModelRewrite: "b"},
		{Enabled: true, Prefix: "/outer"},
		{Enabled: true, Prefix: "/outer", Target: "http://127.0.0.1:1"},
		{Enabled: true, Prefix: "/outer", ModelPattern: "[", Target: "http://127.0.0.1:1"},
		{Enabled: true, Prefix: "outer", Target: "http://127.0.0.1:1"},
		{Enabled: true, Prefix: "/outer/", Target: "http://127.0.0.1:1"},
		{Enabled: true, Prefix: "/outer?x=1", Target: "http://127.0.0.1:1"},
		{Enabled: true, Prefix: "/outer", ModelPattern: "a", ID: "not-a-uuid"},
		{Enabled: true, Prefix: "/gateway", PathPattern: "gateway/health", UpstreamID: "upstream"},
		{Enabled: true, Prefix: "/gateway", PathPattern: "/gateway/*/health", UpstreamID: "upstream"},
		{Enabled: true, Prefix: "/gateway", PathPattern: "/gateway/health", ModelPattern: "a", UpstreamID: "upstream"},
		{Enabled: true, Prefix: "/gateway", PathPattern: "/gateway/health", ModelRewrite: "b", UpstreamID: "upstream"},
	} {
		if err := rule.Validate(); err == nil {
			t.Fatalf("无效规则未被拒绝: %+v", rule)
		}
	}
}

// fakeOpen 模拟主密钥解密：只有 "enc(secret)" 能解开，其余带标识的值解密失败。
func fakeOpen(value string) ([]byte, bool, error) {
	if !strings.HasPrefix(value, "enc(") {
		return nil, false, nil
	}
	if value != "enc(secret)" {
		return nil, true, errors.New("bad key")
	}
	return []byte("Bearer secret"), true, nil
}

func TestDecryptHeaders(t *testing.T) {
	header := http.Header{
		"Authorization": {"enc(secret)", "Bearer plain"},
		"X-Api-Key":     {"enc(secret)"},
		"X-Other":       {"enc(secret)"},
	}
	if err := routing.DecryptHeaders(header, fakeOpen); err != nil {
		t.Fatalf("解密失败: %v", err)
	}
	// 所有请求头逐个值检查，不带标识的值原样保留。
	if want := []string{"Bearer secret", "Bearer plain"}; strings.Join(header.Values("Authorization"), ",") != strings.Join(want, ",") {
		t.Fatalf("Authorization 解密不正确: %v", header.Values("Authorization"))
	}
	if header.Get("X-Api-Key") != "Bearer secret" {
		t.Fatalf("X-Api-Key 解密不正确: %q", header.Get("X-Api-Key"))
	}
	if header.Get("X-Other") != "Bearer secret" {
		t.Fatalf("其他请求头也应自动解密: %q", header.Get("X-Other"))
	}
}

// 带标识但解不开的值必须报错，调用方据此拒绝请求，不能把密文当凭据发出去。
func TestDecryptHeadersRejectsUnopenableCipher(t *testing.T) {
	header := http.Header{"Authorization": {"enc(wrong)"}}
	err := routing.DecryptHeaders(header, fakeOpen)
	if err == nil || !strings.Contains(err.Error(), "Authorization") {
		t.Fatalf("解密失败应报告请求头名称: %v", err)
	}
	if header.Get("Authorization") != "enc(wrong)" {
		t.Fatal("解密失败时不应修改请求头")
	}
}

func TestDecryptHeadersRejectsControlCharacters(t *testing.T) {
	open := func(string) ([]byte, bool, error) { return []byte("bad\r\nvalue"), true, nil }
	if err := routing.DecryptHeaders(http.Header{"Authorization": {"x"}}, open); err == nil {
		t.Fatal("解密后含控制字符的值应被拒绝")
	}
}
