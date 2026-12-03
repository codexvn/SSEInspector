package webui_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sseinspector/client/src/queue"
	"sseinspector/client/src/webui"
)

func newHandler(t *testing.T, configPath string) webui.Handler {
	t.Helper()
	return webui.Handler{
		Config: configPath,
		Load: func(context.Context) (webui.Snapshot, error) {
			return webui.Snapshot{Mode: "direct_report", Target: "http://127.0.0.1:8000", SyncURL: "https://ssei.invalid",
				Queue: queue.Stats{Requests: 2, Events: 3, PayloadBytes: 4}}, nil
		},
		Retry: func() error { return nil },
	}
}

func putJSON(t *testing.T, url string, body any) (*http.Response, string) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request, _ := http.NewRequest(http.MethodPut, url, strings.NewReader(string(data)))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := io.ReadAll(response.Body)
	response.Body.Close()
	return response, string(payload)
}

// 加密接口把明文交给注入的密封函数并返回密文；未配置时拒绝服务，响应不回显明文。
func TestHandlerSealsHeader(t *testing.T) {
	handler := newHandler(t, "")
	handler.SealHeader = func(_ context.Context, index, position int, name string, plaintext []byte) (string, error) {
		if index != 1 || position != 2 || name != "Authorization" || string(plaintext) != "secret-value" {
			t.Errorf("密封函数收到错误参数: %d %d %s %q", index, position, name, plaintext)
		}
		return `{"version":1}`, nil
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/api/seal",
		strings.NewReader(`{"rule_index":1,"header_index":2,"name":"Authorization","value":"secret-value"}`))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	payload, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.Contains(string(payload), `"secret":"{\"version\":1}"`) ||
		strings.Contains(string(payload), "secret-value") {
		t.Fatalf("加密接口响应不正确: %d %s", response.StatusCode, payload)
	}

	missing := newHandler(t, "")
	missingServer := httptest.NewServer(missing)
	defer missingServer.Close()
	request, _ = http.NewRequest(http.MethodPost, missingServer.URL+"/api/seal", strings.NewReader(`{"rule_index":0,"header_index":0,"name":"X","value":"v"}`))
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("未配置密封函数时应返回 503: %d", response.StatusCode)
	}
}

// 管理页面只返回非敏感状态，并允许显式唤醒同步。
func TestHandlerServesStatusAndRetry(t *testing.T) {
	server := httptest.NewServer(newHandler(t, ""))
	defer server.Close()
	page, err := http.Get(server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(page.Body)
	page.Body.Close()
	if err != nil || !strings.Contains(string(body), "本机代理状态") || strings.Contains(string(body), "token") {
		t.Fatal("管理页面内容无效")
	}
	status, err := http.Get(server.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(status.Body)
	status.Body.Close()
	if err != nil || !strings.Contains(string(data), `"Requests":2`) {
		t.Fatal("队列状态内容无效")
	}
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/api/retry", nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatal("同步重试未触发")
	}
}

// 配置接口读取可编辑字段，更新时保留密钥与凭据字段并拒绝未知字段。
func TestHandlerUpdatesEditableConfigOnly(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	original := `{"version":1,"mode":"direct_report","listen":"127.0.0.1:1234","target":"http://localhost:8080",
"request_compression":"zstd","sync_url":"https://localhost:8443","gpg_path":"gpg","gpg_home":"` + filepath.ToSlash(dir) + `",
"fingerprint":"0123456789abcdef0123456789abcdef01234567","master_file":"` + filepath.ToSlash(dir) + `/master.gpg",
"queue_file":"` + filepath.ToSlash(dir) + `/queue.db","generation":"keep-generation",
"sync_token":{"version":1,"generation":"keep-generation","id":"sync-token","nonce":"AAECAwQFBgcICQoL","ciphertext":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="},
"rules":[]}`
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(newHandler(t, path))
	defer server.Close()

	got, err := http.Get(server.URL + "/api/config")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(got.Body)
	got.Body.Close()
	if err != nil || strings.Contains(string(data), "sync_token") || strings.Contains(string(data), "fingerprint") {
		t.Fatalf("配置接口泄露了敏感字段: %s", data)
	}
	var edit map[string]any
	if err = json.Unmarshal(data, &edit); err != nil {
		t.Fatal(err)
	}
	edit["target"] = "http://127.0.0.1:9999"
	edit["sync_url"] = "http://127.0.0.1:3000"
	if response, payload := putJSON(t, server.URL+"/api/config", edit); response.StatusCode != http.StatusNoContent {
		t.Fatalf("更新配置失败: %d %s", response.StatusCode, payload)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), `"target": "http://127.0.0.1:9999"`) ||
		!strings.Contains(string(saved), `"sync_url": "http://127.0.0.1:3000"`) ||
		!strings.Contains(string(saved), "keep-generation") || !strings.Contains(string(saved), "sync-token") {
		t.Fatalf("更新丢失了密钥或凭据字段: %s", saved)
	}
	edit["unexpected"] = "field"
	if response, _ := putJSON(t, server.URL+"/api/config", edit); response.StatusCode != http.StatusBadRequest {
		t.Fatal("未知字段应被拒绝")
	}
	edit["target"] = "http://0.0.0.0:1"
	delete(edit, "unexpected")
	edit["listen"] = "0.0.0.0:1234"
	if response, _ := putJSON(t, server.URL+"/api/config", edit); response.StatusCode != http.StatusBadRequest {
		t.Fatal("非回环监听应被拒绝")
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(saved) {
		t.Fatal("无效更新不应改动配置文件")
	}
}
