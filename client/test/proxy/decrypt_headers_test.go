package proxy_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/config"
	"sseinspector/client/src/proxy"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
	"sseinspector/client/src/webui"
)

// 加密结果来自真实页面接口，再经 HTTP 或 WebSocket 转发；直连录制只保留调用方的密文。
func TestEncryptedHeaderForwarding(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		websocket  bool
		direct     bool
	}{
		{"HTTP 经服务端", "/v1/responses", false, false},
		{"HTTP 直连", "/v1/responses", false, true},
		{"Responses WebSocket 经服务端", "/v1/responses", true, false},
		{"Responses WebSocket 直连", "/v1/responses", true, true},
		{"其他 WebSocket 经服务端", "/socket", true, false},
		{"其他 WebSocket 直连", "/socket?model=chosen", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			master, err := vault.GenerateMaster()
			if err != nil {
				t.Fatal(err)
			}
			defer clear(master)
			queueKey, err := vault.QueueKey(master)
			if err != nil {
				t.Fatal(err)
			}
			defer clear(queueKey)
			q, err := queue.Open(ctx, filepath.Join(t.TempDir(), "queue.db"), queueKey, true)
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			seal := httptest.NewServer(webui.Handler{SealHeaderValue: func(ctx context.Context, value []byte) (string, error) {
				return vault.SealHeaderValue(ctx, master, "generation", value, q)
			}})
			defer seal.Close()
			response, err := http.Post(seal.URL+"/api/seal", "application/json", strings.NewReader(`{"value":"test-key"}`))
			if err != nil {
				t.Fatal(err)
			}
			var result struct {
				Secret string `json:"secret"`
			}
			if err := json.NewDecoder(response.Body).Decode(&result); err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != http.StatusOK || !strings.HasPrefix(result.Secret, vault.HeaderValuePrefix) {
				t.Fatal("页面接口未返回带标识的密文")
			}

			seen := make(chan http.Header, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen <- r.Header.Clone()
				if !tc.websocket {
					_, _ = io.Copy(io.Discard, r.Body)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				if _, _, err := conn.ReadMessage(); err == nil {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"model":"chosen"}}`))
				}
			}))
			defer upstream.Close()
			target, _ := url.Parse(upstream.URL)
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.DisableCompression = true
			defer transport.CloseIdleConnections()
			recorder := capture.New(q)
			settings := config.Config{Generation: "generation"}
			decrypt := func(header http.Header) error { return config.DecryptRequestHeaders(settings, master, header) }
			// 每个用例都显式声明目标：经服务端时标记为 SSEInspector 类型，直连时不标记。
			// 转发去向完全由规则决定，未声明规则的请求会被拒绝。
			// WebSocket 握手阶段没有模型名，根前缀规则负责接住握手；模型规则排在前面，带模型名的请求仍按模型选路。
			var rules []routing.Rule
			if tc.direct {
				rules = []routing.Rule{
					{Enabled: true, ModelPattern: "chosen", Target: target.String()},
					{Enabled: true, Prefix: "/", Target: target.String()},
				}
			} else {
				rules = []routing.Rule{
					{Enabled: true, ModelPattern: "chosen", Target: target.String()},
					{Enabled: true, Prefix: "/", Target: target.String()},
				}
			}
			var id atomic.Int32
			nextID := func() (string, error) { return fmt.Sprintf("%032x", id.Add(1)), nil }
			onError := func(error) {}
			direct := &proxy.Direct{Transport: transport, Recorder: recorder, Rules: rules,
				NewID: nextID, OnError: onError, DecryptHeaders: decrypt}
			handler := proxy.Through{Direct: direct}
			finished := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(finished)
				handler.ServeHTTP(w, r)
			}))
			defer server.Close()
			headers := http.Header{"Authorization": {"Bearer " + result.Secret}, "X-Api-Key": {result.Secret}, "X-Other": {result.Secret}, "X-Plain": {"untouched"}}
			if tc.websocket {
				conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+tc.path, headers)
				if err != nil {
					t.Fatal(err)
				}
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"chosen"}`)); err != nil {
					t.Fatal(err)
				}
				if _, _, err := conn.ReadMessage(); err != nil {
					t.Fatal(err)
				}
				conn.Close()
			} else {
				req, _ := http.NewRequest(http.MethodPost, server.URL+tc.path, bytes.NewBufferString(`{"model":"chosen"}`))
				req.Header = headers
				req.Header.Set("Content-Type", "application/json")
				response, err := server.Client().Do(req)
				if err != nil {
					t.Fatal(err)
				}
				response.Body.Close()
				if response.StatusCode != http.StatusNoContent {
					t.Fatalf("转发失败: %d", response.StatusCode)
				}
			}
			select {
			case <-finished:
			case <-time.After(5 * time.Second):
				t.Fatal("代理未结束")
			}
			got := <-seen
			if got.Get("Authorization") != "Bearer test-key" || got.Get("X-Api-Key") != "test-key" || got.Get("X-Other") != "test-key" || got.Get("X-Plain") != "untouched" {
				t.Fatal("上游收到的请求头与密文解密结果不一致")
			}
			recorder.CloseInput()
			if err := recorder.Run(ctx); err != nil {
				t.Fatal(err)
			}
			for {
				event, err := q.Next(ctx)
				if errors.Is(err, sql.ErrNoRows) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(event.Metadata, "test-key") {
					t.Fatal("客户端录制不得保存解密后的凭据")
				}
				if err := q.Acknowledge(ctx, event.RequestID, event.Sequence); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// 损坏或不支持版本的密文不能透传给上游，错误信息也不能包含密文本身。
func TestRejectsInvalidEncryptedHeaderBeforeForwarding(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls.Add(1) }))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	master := make([]byte, 32)
	settings := config.Config{Generation: "generation"}
	var logged string
	direct := &proxy.Direct{Transport: transport, Rules: rootRules(target),
		DecryptHeaders: func(header http.Header) error { return config.DecryptRequestHeaders(settings, master, header) },
		OnError:        func(err error) { logged = err.Error() }}
	handler := proxy.Through{Direct: direct}
	for _, value := range []string{"Bearer " + vault.HeaderValuePrefix + "broken", "Bearer ssei_enc_v9.bad"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		req.Header.Set("Authorization", value)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		if response.Code != http.StatusBadRequest || calls.Load() != 0 || strings.Contains(logged, value) || strings.Contains(response.Body.String(), value) {
			t.Fatal("无效密文应在转发前拒绝，且不能出现在诊断信息中")
		}
	}
}

// 解密在签名判断之前执行，不能因密文遮住 SigV4 标识而改写或压缩正文。
func TestDecryptHeaderBeforeSignatureProtection(t *testing.T) {
	ctx := context.Background()
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	defer clear(master)
	queueKey, err := vault.QueueKey(master)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(queueKey)
	q, err := queue.Open(ctx, filepath.Join(t.TempDir(), "queue.db"), queueKey, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	sealed, err := vault.SealHeaderValue(ctx, master, "generation", []byte("AWS4-HMAC-SHA256 Credential=test"), q)
	if err != nil {
		t.Fatal(err)
	}
	const body = `{"model":"chosen"}`
	seen := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		seen <- fmt.Sprintf("path=%q body=%q encoding=%q authorization=%q", r.URL.Path, payload, r.Header.Get("Content-Encoding"), r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	// 根前缀规则负责转发；签名请求不读取正文，压缩与改写都被跳过。
	rules := rootRules(target)
	settings := config.Config{Generation: "generation"}
	recorder := capture.New(q)
	if err != nil {
		t.Fatal(err)
	}
	direct := &proxy.Direct{Transport: transport, Rules: rules,
		Recorder:       recorder,
		NewID:          func() (string, error) { return "0123456789abcdef", nil },
		DecryptHeaders: func(header http.Header) error { return config.DecryptRequestHeaders(settings, master, header) },
		OnError:        func(error) {}}
	handler := proxy.Through{Direct: direct}
	req := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", sealed)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	got := <-seen
	want := fmt.Sprintf("path=%q body=%q encoding=%q authorization=%q", "/v1/responses", body, "", "AWS4-HMAC-SHA256 Credential=test")
	if response.Code != http.StatusNoContent || got != want {
		t.Logf("got %s, want %s", got, want)
		t.Fatal("带签名的请求正文被改写或压缩")
	}
}
