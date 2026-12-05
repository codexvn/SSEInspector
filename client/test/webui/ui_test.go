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

	"sseinspector/client/src/config"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/vault"
	"sseinspector/client/src/webui"
)

func newHandler(t *testing.T, configPath string) webui.Handler {
	t.Helper()
	return webui.Handler{
		Config: configPath,
		Load: func(context.Context) (webui.Snapshot, error) {
			return webui.Snapshot{
				Queue: queue.Stats{Requests: 2, Events: 3, PayloadBytes: 4}}, nil
		},
		Retry: func() error { return nil },
		// 测试用密封值只校验字段形状，真实加密由客户端主密钥完成。
		Secrets: config.SecretCodec{Seal: func(_ context.Context, id string, _ []byte) (vault.Secret, error) {
			return vault.Secret{Version: 1, ID: id, Generation: "keep-generation", Nonce: make([]byte, 12), Ciphertext: make([]byte, 16)}, nil
		}},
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

// 配置文件读取或写入失败属于服务端问题，不应作为表单错误返回。
func TestHandlerConfigReadFailureReturnsInternalError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "config.json")
	server := httptest.NewServer(newHandler(t, path))
	defer server.Close()
	request, _ := http.NewRequest(http.MethodPut, server.URL+"/api/config", strings.NewReader(`{"version":3}`))
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusInternalServerError {
		t.Fatalf("配置文件读取失败应返回 500: %d", response.StatusCode)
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
	if err != nil || !strings.Contains(string(body), "SSEInspector 客户端") ||
		!strings.Contains(string(body), "上游服务") || !strings.Contains(string(body), "转发规则") ||
		strings.Contains(string(body), "内网直连上报") || strings.Contains(string(body), "经 SSEInspector 中转") || strings.Contains(string(body), "ssei_enc_v1.") {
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
	original := `{"version":3,"listen":"127.0.0.1:1234","sync_url":"https://localhost:8443","gpg_path":"gpg","gpg_home":"` + filepath.ToSlash(dir) + `",
"fingerprint":"0123456789abcdef0123456789abcdef01234567","master_file":"` + filepath.ToSlash(dir) + `/master.gpg",
"queue_file":"` + filepath.ToSlash(dir) + `/queue.db","generation":"keep-generation",
"sync_token":{"version":1,"generation":"keep-generation","id":"sync-token","nonce":"AAECAwQFBgcICQoL","ciphertext":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="},
"upstreams":[{"id":"sseinspector","name":"SSEInspector","url":"http://localhost:8080","request_compression":"zstd","auth_token":{"version":1,"generation":"keep-generation","id":"upstream-auth-token:sseinspector","nonce":"AAECAwQFBgcICQoL","ciphertext":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="}}],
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
	upstreams := edit["upstreams"].([]any)
	upstream := upstreams[0].(map[string]any)
	upstream["has_auth_token"] = false
	if response, _ := putJSON(t, server.URL+"/api/config", edit); response.StatusCode != http.StatusBadRequest {
		t.Fatal("未设置上游认证令牌时应拒绝保存")
	}
	upstream["has_auth_token"] = true
	edit["sync_url"] = "http://127.0.0.1:9999"
	if response, _ := putJSON(t, server.URL+"/api/config", edit); response.StatusCode != http.StatusBadRequest {
		t.Fatal("配置文件专属字段不应由页面修改")
	}
	delete(edit, "sync_url")
	// 访问密钥必填：没有密钥时拒绝保存，补上后才能更新。
	if response, _ := putJSON(t, server.URL+"/api/config", edit); response.StatusCode != http.StatusBadRequest {
		t.Fatal("缺少访问密钥时应拒绝保存")
	}
	edit["access_keys"] = []any{map[string]any{"id": "access-1", "name": "测试", "token": "secret"}}
	edit["listen"] = "127.0.0.1:9999"
	if response, payload := putJSON(t, server.URL+"/api/config", edit); response.StatusCode != http.StatusNoContent {
		t.Fatalf("更新配置失败: %d %s", response.StatusCode, payload)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), `"url": "http://localhost:8080"`) ||
		!strings.Contains(string(saved), `"sync_url": "https://localhost:8443"`) ||
		!strings.Contains(string(saved), `"listen": "127.0.0.1:9999"`) ||
		!strings.Contains(string(saved), "keep-generation") || !strings.Contains(string(saved), "sync-token") {
		t.Fatalf("更新丢失了密钥或凭据字段: %s", saved)
	}
	edit["unexpected"] = "field"
	if response, _ := putJSON(t, server.URL+"/api/config", edit); response.StatusCode != http.StatusBadRequest {
		t.Fatal("未知字段应被拒绝")
	}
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
