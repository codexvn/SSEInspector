package webui_test

import (
	"context"
	"encoding/json"
	"errors"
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

// 加密接口按配置中的现有请求头绑定密文，测试使用独立配置文件。
func headerConfig(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(contents), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

// 加密接口把明文交给注入的密封函数并返回密文；未配置时拒绝服务，响应不回显明文。
func TestHandlerSealsHeader(t *testing.T) {
	handler := newHandler(t, headerConfig(t, `{"rules":[{}, {"headers":[{}, {}, {"name":"Authorization"}]}]}`))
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

// 加密接口拒绝合法 JSON 之后的尾随内容，并且不调用密封函数。
func TestHandlerSealRejectsTrailingJSON(t *testing.T) {
	called := false
	handler := newHandler(t, "")
	handler.SealHeader = func(context.Context, int, int, string, []byte) (string, error) {
		called = true
		return "secret", nil
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/api/seal",
		strings.NewReader(`{"rule_index":0,"header_index":0,"name":"X-Test","value":"value"} {}`))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusBadRequest || called {
		t.Fatalf("应拒绝尾随 JSON 且不加密: status=%d called=%t", response.StatusCode, called)
	}
}

// 密文生成失败会留下不含明文或底层错误信息的诊断记录。
func TestHandlerSealFailureReportsSafeError(t *testing.T) {
	var logged string
	handler := newHandler(t, headerConfig(t, `{"rules":[{"headers":[{"name":"Authorization"}]}]}`))
	handler.SealHeader = func(context.Context, int, int, string, []byte) (string, error) {
		return "", errors.New("sensitive-value")
	}
	handler.OnError = func(err error) { logged = err.Error() }
	server := httptest.NewServer(handler)
	defer server.Close()
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/api/seal",
		strings.NewReader(`{"rule_index":0,"header_index":0,"name":"Authorization","value":"sensitive-value"}`))
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusInternalServerError || logged != "请求头密文生成失败" || strings.Contains(logged, "sensitive-value") {
		t.Fatalf("加密失败处理不安全: status=%d log=%q", response.StatusCode, logged)
	}
}

// 配置文件读取或写入失败属于服务端问题，不应作为表单错误返回。
func TestHandlerConfigReadFailureReturnsInternalError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing", "config.json")
	server := httptest.NewServer(newHandler(t, path))
	defer server.Close()
	request, _ := http.NewRequest(http.MethodPut, server.URL+"/api/config", strings.NewReader(`{"version":1}`))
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
		!strings.Contains(string(body), "上游服务") || !strings.Contains(string(body), "模型路由") ||
		strings.Contains(string(body), "内网直连上报") || strings.Contains(string(body), "经 SSEInspector 中转") || strings.Contains(string(body), "token") {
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
	if response, _ := putJSON(t, server.URL+"/api/config", edit); response.StatusCode != http.StatusBadRequest {
		t.Fatal("配置文件专属字段不应由页面修改")
	}
	delete(edit, "target")
	edit["listen"] = "127.0.0.1:9999"
	if response, payload := putJSON(t, server.URL+"/api/config", edit); response.StatusCode != http.StatusNoContent {
		t.Fatalf("更新配置失败: %d %s", response.StatusCode, payload)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(saved), `"target": "http://localhost:8080"`) ||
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
