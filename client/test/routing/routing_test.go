package routing_test

import (
	"net/http"
	"reflect"
	"testing"

	"sseinspector/client/src/routing"
)

func TestSelect(t *testing.T) {
	rules := []routing.Rule{
		{Enabled: false, ModelPattern: "*", TargetID: "disabled"},
		{Enabled: true, ModelPattern: "provider/*", TargetID: "first", ModelRewrite: "actual"},
		{Enabled: true, ModelPattern: "*", TargetID: "second"},
	}
	got, err := routing.Select("provider/model", "", rules)
	if err != nil || got.TargetID != "first" || got.UpstreamModel != "actual" || got.OriginalModel != "provider/model" {
		t.Fatalf("模型路由不正确: %+v, %v", got, err)
	}
	got, err = routing.Select("other", "default", rules)
	if err != nil || got.TargetID != "second" {
		t.Fatalf("通配规则不正确: %+v, %v", got, err)
	}
	if _, err = routing.Select("unknown", "", nil); err == nil {
		t.Fatal("未命中且没有默认目标应返回错误")
	}
}

func TestHeaderPrecedenceAndValidation(t *testing.T) {
	input := http.Header{"Authorization": {"original"}, "X-Multi": {"a", "b"}}
	target := []routing.HeaderRule{{Name: "authorization", Mode: "set", Value: "target"}}
	model := []routing.HeaderRule{
		{Name: "Authorization", Mode: "set", Value: "model"},
		{Name: "X-Added", Mode: "set_if_missing", Value: "value"},
	}
	got, err := routing.ApplyHeaders(input, target, model)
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
	} {
		if _, err := routing.ApplyHeaders(input, []routing.HeaderRule{rule}, nil); err == nil {
			t.Fatalf("非法请求头规则未被拒绝: %s", rule.Name)
		}
	}
	if _, err := routing.ApplyHeaders(http.Header{"authorization": {"a"}, "Authorization": {"b"}}, nil, nil); err == nil {
		t.Fatal("冲突认证头未被拒绝")
	}
}

func TestCredentialHeadersRejectAmbiguousValues(t *testing.T) {
	for _, name := range []string{"Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key"} {
		t.Run(name, func(t *testing.T) {
			original := http.Header{name: {"first", "second"}}
			if _, err := routing.ApplyHeaders(original, nil, nil); err == nil {
				t.Fatal("多个认证值应被拒绝")
			}
			override := []routing.HeaderRule{{Name: name, Mode: "set", Value: "replacement"}}
			headers, err := routing.ApplyHeaders(original, override, nil)
			if err != nil || !reflect.DeepEqual(headers.Values(name), []string{"replacement"}) {
				t.Fatalf("显式覆盖后的认证头无效: %v", err)
			}
			if !reflect.DeepEqual(original.Values(name), []string{"first", "second"}) {
				t.Fatal("认证头变换不应修改原始请求")
			}
		})
	}
}
