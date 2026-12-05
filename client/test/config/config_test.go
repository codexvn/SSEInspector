package config_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"sseinspector/client/src/config"
	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
)

func valid(t *testing.T) config.Config {
	dir := t.TempDir()
	return config.Config{Version: 3, Listen: "127.0.0.1:1234", SyncURL: "https://localhost:8443",
		Upstreams: []config.Upstream{{ID: "sseinspector", Name: "SSEInspector", URL: "http://localhost:8080", RequestCompression: "zstd"}},
		GPGPath:   "gpg", GPGHome: dir, Fingerprint: "0123456789abcdef0123456789abcdef01234567", MasterFile: filepath.Join(dir, "master.gpg"),
		QueueFile: filepath.Join(dir, "queue.db"), Generation: "one", SyncToken: vault.Secret{Version: 1, ID: "sync-token", Generation: "one", Nonce: make([]byte, 12), Ciphertext: make([]byte, 16)}}
}

// 配置要求回环监听、有效同步地址和身份一致的密文。
func TestValidate(t *testing.T) {
	c := valid(t)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*config.Config){
		func(c *config.Config) { c.Listen = "0.0.0.0:1234" },
		func(c *config.Config) { c.Listen = "127.0.0.1:invalid" },
		func(c *config.Config) { c.SyncURL = "ftp://localhost:8443" },
		func(c *config.Config) { c.Upstreams[0].RequestCompression = "snappy" },
		func(c *config.Config) { c.Upstreams[0].URL = "http://user:password@localhost" },
		func(c *config.Config) {
			c.Rules = []routing.Rule{{Enabled: true, ModelPattern: "m", UpstreamID: "missing"}}
		},
		func(c *config.Config) { c.Upstreams[0].ID = "" },
		func(c *config.Config) { c.Upstreams[0].Name = "" },
		func(c *config.Config) { c.SyncToken.Generation = "other" },
		func(c *config.Config) { c.SyncToken.Ciphertext = nil },
	} {
		candidate := c
		change(&candidate)
		if err := candidate.Validate(); err == nil {
			t.Fatal("无效配置被接受")
		}
	}
}

func TestLoadRejectsUnknownAndTrailingFields(t *testing.T) {
	c := valid(t)
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.json")
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = config.Load(path); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range [][]byte{append(append([]byte(nil), data...), []byte(" {}")...), []byte(`{"unexpected":"value"}`)} {
		if err = os.WriteFile(path, invalid, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err = config.Load(path); err == nil {
			t.Fatal("无效配置被接受")
		}
	}
}

func TestTemplateCannotContainCredentials(t *testing.T) {
	c := valid(t)
	c.Generation = ""
	c.SyncToken = vault.Secret{}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "template.json")
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = config.LoadTemplate(path); err != nil {
		t.Fatal(err)
	}
	c.GPGHome, c.MasterFile, c.QueueFile, c.GPGPath, c.Listen = "", "", "", "", ""
	data, err = json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	defaults, err := config.LoadTemplate(path)
	if err != nil || filepath.Base(defaults.GPGHome) != "gnupg" || filepath.Base(filepath.Dir(defaults.GPGHome)) != ".sseinspector-client" ||
		filepath.Base(defaults.MasterFile) != "master.gpg" || defaults.Listen != "127.0.0.1:28474" ||
		defaults.Upstreams[0].RequestCompression != "zstd" {
		t.Fatalf("默认配置目录或监听地址无效: %v", err)
	}
	c.SyncToken = vault.Secret{Version: 1}
	data, err = json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = config.LoadTemplate(path); err == nil {
		t.Fatal("初始化模板不能包含凭据")
	}
}

// 初始化模板可以省略 version，读取时补为当前版本；显式写出的其他版本会被拒绝。
func TestTemplateVersionDefault(t *testing.T) {
	c := valid(t)
	c.Version = 0
	c.Generation = ""
	c.SyncToken = vault.Secret{}
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "template.json")
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.LoadTemplate(path)
	if err != nil || loaded.Version != 3 {
		t.Fatalf("模板缺少 version 时应补为当前版本 3: %d %v", loaded.Version, err)
	}
	c.Version = 7
	if data, err = json.Marshal(c); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	// 版本由当前程序定义，显式写出的未知版本不能被静默接受。
	if _, err = config.LoadTemplate(path); err == nil {
		t.Fatal("显式写出的未知版本应被拒绝")
	}
}

// 页面保存时必须至少保留一把访问密钥；遗漏时拒绝写回，避免代理成为开放转发端。
func TestUpdateRequiresAccessKey(t *testing.T) {
	c := valid(t)
	path := filepath.Join(t.TempDir(), "config.json")
	data, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	codec := config.SecretCodec{
		Seal: func(_ context.Context, id string, _ []byte) (vault.Secret, error) {
			return vault.Secret{Version: 1, ID: id, Generation: c.Generation, Nonce: make([]byte, 12), Ciphertext: make([]byte, 16)}, nil
		},
		Reveal: func(vault.Secret) ([]byte, error) { return nil, errors.New("未使用") },
	}
	base := config.Editable{Version: 3, Listen: c.Listen}
	if err = config.Update(context.Background(), path, base, codec); err == nil {
		t.Fatal("缺少访问密钥的保存被接受")
	}
	base.AccessKeys = []config.EditableAccessKey{{ID: "access-1", Name: "Codex", Token: "secret"}}
	if err = config.Update(context.Background(), path, base, codec); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.AccessKeys) != 1 || loaded.AccessKeys[0].ID != "access-1" {
		t.Fatalf("访问密钥未保存: %+v", loaded.AccessKeys)
	}
}
