package routing_test

import (
	"net/http"
	"reflect"
	"testing"

	"sseinspector/client/src/routing"
)

func TestResolve(t *testing.T) {
	rules := []routing.Rule{
		{Enabled: false, ModelPattern: "*", Target: "disabled"},
		{Enabled: true, ModelPattern: "provider/*", Target: "first", ModelRewrite: "actual", Headers: []routing.HeaderRule{{Name: "Authorization", Mode: "set", Value: "token"}}},
		{Enabled: true, ModelPattern: "*", Target: "second"},
	}
	got := routing.Resolve("provider/model", rules)
	if got.Target != "first" || got.UpstreamModel != "actual" || len(got.Headers) != 1 {
		t.Fatalf("模型路由不正确: %+v", got)
	}
	if got = routing.Resolve("other", rules); got.Target != "second" || got.UpstreamModel != "" || got.Headers != nil {
		t.Fatalf("通配规则不正确: %+v", got)
	}
	// 未命中任何启用规则时，沿用默认上游、原始模型和原始请求头。
	if got = routing.Resolve("anything", rules[1:2]); got.Target != "" || got.UpstreamModel != "" || got.Headers != nil {
		t.Fatalf("未命中时应返回空结果: %+v", got)
	}
}

func TestRuleValidate(t *testing.T) {
	valid := []routing.Rule{
		{Enabled: true, ModelPattern: "a", Target: "http://127.0.0.1:1"},
		{Enabled: true, ModelPattern: "a", ModelRewrite: "b"},
		{Enabled: true, ModelPattern: "a", Headers: []routing.HeaderRule{{Name: "X-Test", Mode: "set", Value: "v"}}},
		{Enabled: true, ModelPattern: "a", Headers: []routing.HeaderRule{{Name: "X-Test", Mode: "set", Secret: "cipher"}}},
		{Enabled: true, ModelPattern: "a", Headers: []routing.HeaderRule{{Name: "X-Test", Mode: "remove"}}},
	}
	for _, rule := range valid {
		if err := rule.Validate(); err != nil {
			t.Fatalf("规则不应被拒绝: %+v %v", rule, err)
		}
	}
	for _, rule := range []routing.Rule{
		{Enabled: true, ModelPattern: "a"},
		{Enabled: true, Target: "http://127.0.0.1:1"},
		{Enabled: true, ModelPattern: "a", Headers: []routing.HeaderRule{{Name: "Content-Length", Mode: "set", Value: "1"}}},
		{Enabled: true, ModelPattern: "a", Headers: []routing.HeaderRule{{Name: "Bad Header", Mode: "set", Value: "v"}}},
		{Enabled: true, ModelPattern: "a", Headers: []routing.HeaderRule{{Name: "X-Test", Mode: "unknown", Value: "v"}}},
	} {
		if err := rule.Validate(); err == nil {
			t.Fatalf("无效规则未被拒绝: %+v", rule)
		}
	}
}

func TestApplyHeadersPrecedenceAndValidation(t *testing.T) {
	input := http.Header{"Authorization": {"original"}, "X-Multi": {"a", "b"}}
	rules := []routing.HeaderRule{
		{Name: "Authorization", Mode: "set", Value: "model"},
		{Name: "X-Added", Mode: "set_if_missing", Value: "value"},
	}
	got, err := routing.ApplyHeaders(input, rules)
	if err != nil || got.Get("Authorization") != "model" || got.Get("X-Added") != "value" {
		t.Fatalf("请求头覆盖不正确: %v", err)
	}
	if input.Get("Authorization") != "original" || !reflect.DeepEqual(got.Values("X-Multi"), []string{"a", "b"}) {
		t.Fatal("原始请求头或重复值被改变")
	}
	for _, rule := range []routing.HeaderRule{
		{Name: "Content-Length", Mode: "set", Value: "1"},
		{Name: "Bad Header", Mode: "set", Value: "v"},
		{Name: "X-Test", Mode: "set", Value: "bad\r\nvalue"},
		{Name: "X-Test", Mode: "set", Value: "bad\x00value"},
		{Name: "X-Test", Mode: "unknown", Value: "v"},
	} {
		if _, err := routing.ApplyHeaders(input, []routing.HeaderRule{rule}); err == nil {
			t.Fatalf("非法请求头规则未被拒绝: %s", rule.Name)
		}
	}
}

// 显式覆盖后多个同名认证头被合并为单个值，原始请求不受影响。
func TestApplyHeadersOverrideReplacesAllValues(t *testing.T) {
	for _, name := range []string{"Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key"} {
		t.Run(name, func(t *testing.T) {
			original := http.Header{name: {"first", "second"}}
			if got, err := routing.ApplyHeaders(original, nil); err != nil || len(got.Values(name)) != 2 {
				t.Fatalf("无规则时应原样透传多个认证头: %v", err)
			}
			override := []routing.HeaderRule{{Name: name, Mode: "set", Value: "replacement"}}
			headers, err := routing.ApplyHeaders(original, override)
			if err != nil || !reflect.DeepEqual(headers.Values(name), []string{"replacement"}) {
				t.Fatalf("显式覆盖后的认证头无效: %v", err)
			}
			if !reflect.DeepEqual(original.Values(name), []string{"first", "second"}) {
				t.Fatal("认证头变换不应修改原始请求")
			}
		})
	}
}
