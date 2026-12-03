package config_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"sseinspector/client/src/config"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
)

// 页面生成的密文写入配置后，启动时能还原出原始头值；密文不能挪到其他规则位置或头名称下使用。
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

	sealed, err := config.SealHeader(context.Background(), 0, 0, "authorization", []byte("Bearer plaintext"), c, master, q)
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
		rules[0].Headers[0].Value != "Bearer plaintext" || rules[0].Headers[0].Secret != "" {
		t.Fatalf("解密后的运行时规则不正确: %+v %v", rules, err)
	}

	// 同一密文挪到其他头名称下时，配置形状仍然合法，但身份不匹配，解密必须失败。
	moved := []routing.Rule{{Enabled: true, ModelPattern: "*", Headers: []routing.HeaderRule{
		{Name: "X-Other", Mode: "set", Secret: sealed},
	}}}
	movedConfig := c
	movedConfig.Rules = moved
	if _, err := config.RuntimeRules(movedConfig, master); err == nil {
		t.Fatal("挪用的密文不应被解密")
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
