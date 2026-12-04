package config_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"sseinspector/client/src/config"
	"sseinspector/client/src/vault"
)

func valid(t *testing.T) config.Config {
	dir := t.TempDir()
	return config.Config{Version: 1, Listen: "127.0.0.1:1234", Target: "http://localhost:8080", SyncURL: "https://localhost:8443",
		GPGPath: "gpg", GPGHome: dir, Fingerprint: "0123456789abcdef0123456789abcdef01234567", MasterFile: filepath.Join(dir, "master.gpg"),
		QueueFile: filepath.Join(dir, "queue.db"), Generation: "one", SyncToken: vault.Secret{Version: 1, ID: "sync-token", Generation: "one", Nonce: make([]byte, 12), Ciphertext: make([]byte, 16)}}
}

// 配置只接受回环监听、HTTPS 同步地址和身份一致的密文。
func TestValidate(t *testing.T) {
	c := valid(t)
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*config.Config){
		func(c *config.Config) { c.Listen = "0.0.0.0:1234" },
		func(c *config.Config) { c.Listen = "127.0.0.1:invalid" },
		func(c *config.Config) { c.SyncURL = "ftp://localhost:8443" },
		func(c *config.Config) { c.Mode = "unknown" },
		func(c *config.Config) { c.Mode = "through_sseinspector"; c.RequestCompression = "gzip" },
		func(c *config.Config) { c.Target = "http://user:password@localhost" },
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
		defaults.Mode != "direct_report" || defaults.RequestCompression != "zstd" {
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

// 初始化模板可以省略 version；显式写出的其他版本不会被改写。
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
	if err != nil || loaded.Version != 1 {
		t.Fatalf("模板缺少 version 时应补为 1: %d %v", loaded.Version, err)
	}
	c.Version = 7
	if data, err = json.Marshal(c); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	if loaded, err = config.LoadTemplate(path); err != nil || loaded.Version != 7 {
		t.Fatalf("显式版本不应被改写: %d %v", loaded.Version, err)
	}
}
