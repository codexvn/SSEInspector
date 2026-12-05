package config_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sseinspector/client/src/config"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
)

// 请求头值加密的完整往返：页面加密 → 调用工具把密文放进请求头 → 客户端按配置解密。
// 密文带 ssei_enc_v1. 标识，不需要配置请求头名称。
func TestSealHeaderValueAndDecryptRequestHeaders(t *testing.T) {
	c := valid(t)
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	defer clear(master)
	key, err := vault.QueueKey(master)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(key)
	q, err := queue.Open(context.Background(), filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()

	sealed, err := vault.SealHeaderValue(context.Background(), master, c.Generation, []byte("Bearer plaintext"), q)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed, vault.HeaderValuePrefix) || strings.Contains(sealed, "plaintext") {
		t.Fatalf("密文格式或内容不正确: %q", sealed)
	}
	if !regexp.MustCompile(`^[A-Za-z0-9._~-]+$`).MatchString(sealed) {
		t.Fatal("密文应符合常见 Bearer 令牌的字符要求")
	}
	header := http.Header{
		"Authorization": {sealed, "Bearer plain"},
		"X-Api-Key":     {sealed},
		"X-Other":       {sealed},
		"X-Plain":       {"unmodified"},
	}
	if err := config.DecryptRequestHeaders(c, master, header); err != nil {
		t.Fatalf("转发前解密失败: %v", err)
	}
	if header.Get("Authorization") != "Bearer plaintext" || header.Values("Authorization")[1] != "Bearer plain" ||
		header.Get("X-Api-Key") != "Bearer plaintext" || header.Get("X-Other") != "Bearer plaintext" || header.Get("X-Plain") != "unmodified" {
		t.Fatalf("解密结果不正确: %v", header)
	}

	// 带标识但由其他密钥代加密的值必须报错，不能当明文透传。
	other, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	defer clear(other)
	if _, _, err := vault.OpenHeaderValue(other, c.Generation, sealed); err == nil {
		t.Fatal("其他主密钥加密的密文不应被解开")
	}
	foreign := c
	foreign.Generation = "other-generation"
	if _, _, err := vault.OpenHeaderValue(master, foreign.Generation, sealed); err == nil {
		t.Fatal("其他密钥代的密文不应被解开")
	}
	if _, wrapped, err := vault.OpenHeaderValue(master, c.Generation, "Bearer plain"); wrapped || err != nil {
		t.Fatal("不带标识的值应原样透传")
	}
	if _, wrapped, err := vault.OpenHeaderValue(master, c.Generation, vault.HeaderValuePrefix+"not-base64!"); !wrapped || err == nil {
		t.Fatal("带标识但格式损坏的值应报错")
	}
}

// 旧版自动写入空 headers 的规则仍可加载；非空覆盖不能被静默丢弃。
func TestLoadLegacyHeaders(t *testing.T) {
	c := valid(t)
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	for _, value := range []struct {
		rules   string
		invalid bool
	}{
		{`[{"enabled":true,"prefix":"/","model_pattern":"example","model_rewrite":"actual","headers":null}]`, false},
		{`[{"enabled":true,"prefix":"/","model_pattern":"example","model_rewrite":"actual","headers":[]}]`, false},
		{`[{"enabled":true,"prefix":"/","model_pattern":"example","model_rewrite":"actual","headers":[{"name":"Authorization","value":"old-secret"}]}]`, true},
	} {
		doc["rules"] = json.RawMessage(value.rules)
		encoded, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, encoded, 0600); err != nil {
			t.Fatal(err)
		}
		loaded, err := config.Load(path)
		if value.invalid {
			if !errors.Is(err, routing.ErrLegacyHeaderOverrides) || strings.Contains(err.Error(), "old-secret") {
				t.Fatalf("旧版覆盖应给出不含凭据的错误: %v", err)
			}
		} else if err != nil || len(loaded.Rules) != 1 || loaded.Rules[0].ModelRewrite != "actual" {
			t.Fatalf("旧版空覆盖应能加载: %v", err)
		}
	}
}

// 停用规则重新启用前没有再次校验的机会，引用的上游与目标地址必须始终有效。
func TestDisabledRuleRejectsDanglingUpstreamAndTarget(t *testing.T) {
	for _, rule := range []routing.Rule{
		{Enabled: false, ModelPattern: "m", UpstreamID: "missing-upstream"},
		{Enabled: false, ModelPattern: "m", Target: "ftp://model.example.com"},
	} {
		c := valid(t)
		c.Rules = []routing.Rule{rule}
		if err := c.Validate(); err == nil {
			t.Fatalf("停用规则的无效引用未被拒绝: %+v", rule)
		}
	}
}
