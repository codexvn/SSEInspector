package config_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"sseinspector/client/src/config"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
)

// 密文只在命中规则转发时解密，不能挪到其他规则位置或头名称下使用。
func TestSealHeaderAndRuntimeRulesRoundTrip(t *testing.T) {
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

	sealed, err := config.NewHeaderSealer(c.Generation, master, q).SealHeader(
		context.Background(), 0, 0, "authorization", []byte("Bearer plaintext"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, "plaintext") {
		t.Fatal("密文包含明文")
	}
	c.Rules = []routing.Rule{{Enabled: true, ModelPattern: "*", Headers: []routing.HeaderRule{
		{Name: "Authorization", Mode: "set", Secret: sealed},
	}}}
	if err := c.Validate(); err != nil {
		t.Fatalf("含密文的配置应通过校验: %v", err)
	}
	rules, err := config.RuntimeRules(c, master)
	if err != nil || len(rules) != 1 || len(rules[0].Headers) != 1 ||
		rules[0].Headers[0].Value != "" || rules[0].Headers[0].Secret != sealed {
		t.Fatalf("运行时规则应保留密文: %+v %v", rules, err)
	}
	headers, err := config.ResolveHeaders(c.Generation, master, 0, "", rules[0].Headers)
	if err != nil || headers[0].Value != "Bearer plaintext" {
		t.Fatalf("转发时解密请求头失败: %v", err)
	}

	// 同一密文挪到其他头名称下时，配置形状仍然合法，但身份不匹配，解密必须失败。
	moved := []routing.Rule{{Enabled: true, ModelPattern: "*", Headers: []routing.HeaderRule{
		{Name: "X-Other", Mode: "set", Secret: sealed},
	}}}
	movedConfig := c
	movedConfig.Rules = moved
	if err := movedConfig.Validate(); err == nil {
		t.Fatal("密文绑定位置变化后应在保存配置时被拒绝")
	}
	if _, err := config.ResolveHeaders(c.Generation, master, 0, "", moved[0].Headers); err == nil {
		t.Fatal("挪用的密文不应被解密")
	}

	// 密文所属的密钥代与配置不一致时，在配置校验阶段就被拒绝。
	var foreign vault.Secret
	if err := json.Unmarshal([]byte(sealed), &foreign); err != nil {
		t.Fatal(err)
	}
	foreign.Generation = "other-generation"
	encoded, err := json.Marshal(foreign)
	if err != nil {
		t.Fatal(err)
	}
	stale := c
	stale.Rules = []routing.Rule{{Enabled: true, ModelPattern: "*", Headers: []routing.HeaderRule{
		{Name: "Authorization", Mode: "set", Secret: string(encoded)},
	}}}
	if err := stale.Validate(); err == nil {
		t.Fatal("密钥代不匹配的密文应在配置校验阶段被拒绝")
	}
}

// 停用规则可保留未完成的密文草稿，启动时不会尝试解密这些规则。
func TestDisabledRuleDoesNotRequireDecryptableSecret(t *testing.T) {
	c := valid(t)
	c.Rules = []routing.Rule{{Enabled: false, ModelPattern: "", Headers: []routing.HeaderRule{{
		Name: "Authorization", Mode: "set", Secret: "draft",
	}}}}
	if err := c.Validate(); err != nil {
		t.Fatalf("停用规则不应阻止配置保存: %v", err)
	}
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	defer clear(master)
	if _, err = config.RuntimeRules(c, master); err != nil {
		t.Fatalf("停用规则不应在启动时解密: %v", err)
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

// 密文不是合法 JSON 时配置被拒绝；remove 不需要值。
func TestValidateRejectsMalformedHeaderRules(t *testing.T) {
	for _, rule := range []routing.Rule{
		{Enabled: true, ModelPattern: "*", Headers: []routing.HeaderRule{{Name: "X-A", Mode: "set", Secret: "not-json"}}},
	} {
		c := valid(t)
		c.Rules = []routing.Rule{rule}
		if err := c.Validate(); err == nil {
			t.Fatalf("无效规则未被拒绝: %+v", rule)
		}
	}
	c := valid(t)
	c.Rules = []routing.Rule{{Enabled: true, ModelPattern: "*", Headers: []routing.HeaderRule{{Name: "X-A", Mode: "remove"}}}}
	if err := c.Validate(); err != nil {
		t.Fatalf("remove 不需要值: %v", err)
	}
}
