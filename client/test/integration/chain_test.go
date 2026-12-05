//go:build libsqlite3

package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/config"
	"sseinspector/client/src/proxy"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
	"sseinspector/client/src/syncclient"
	"sseinspector/client/src/vault"
)

// 由 Node 集成测试启动真实服务端，覆盖 HTTP、WebSocket 和队列同步。
func TestFullClientChain(t *testing.T) {
	endpoint, token := os.Getenv("SSEI_CHAIN_PROXY"), os.Getenv("SSEI_CHAIN_TOKEN")
	if endpoint == "" || token == "" {
		t.Skip("由服务端集成测试启动")
	}
	target, err := url.Parse(endpoint)
	if err != nil {
		t.Fatal(err)
	}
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
	ctx := context.Background()
	q, err := queue.Open(ctx, filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	recorder := capture.New(q)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	var counter atomic.Int32
	newID := func() (string, error) { return fmt.Sprintf("%032x", counter.Add(1)), nil }
	var failures atomic.Int32
	onError := func(error) { failures.Add(1) }
	// 规则引用 SSEInspector 上游：请求经它转发并由它录制，客户端只上报链路指标。
	rules := []routing.Rule{{Enabled: true, ModelPattern: "alias", ModelRewrite: "actual", RestoreResponseModel: true,
		Target: endpoint, UpstreamKind: config.SSEInspectorKind, WebSocketCompression: true}}
	direct := &proxy.Direct{Transport: transport, Recorder: recorder, Rules: rules,
		Default: serverUpstream(target), SSEInspectorURL: target, SSEInspectorToken: token, NewID: newID, OnError: onError}
	through := proxy.Through{Target: target, Transport: transport, Recorder: recorder, Rules: rules, ClientToken: token,
		Default: serverUpstream(target), Direct: direct, NewID: newID, OnError: onError}
	var active sync.WaitGroup
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active.Add(1)
		defer active.Done()
		through.ServeHTTP(w, r)
	}))
	defer server.Close()
	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/responses", strings.NewReader(`{"model":"alias","input":"hello"}`))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept-Encoding", "identity")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || response.StatusCode != 200 || !strings.Contains(string(body), `"model":"alias"`) {
		t.Fatalf("HTTP 响应模型回填失败: status=%d err=%v", response.StatusCode, err)
	}
	conn, _, err := (&websocket.Dialer{EnableCompression: true}).Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"alias","input":"hello"}`)); err != nil {
		t.Fatal(err)
	}
	_, message, err := conn.ReadMessage()
	if err != nil || !strings.Contains(string(message), `"model":"alias"`) {
		t.Fatalf("WebSocket 响应模型回填失败: %v", err)
	}
	// 同一连接的第二轮沿用上一轮模型，应产生独立的服务端记录与客户端指标。
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","input":"again"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err = conn.ReadMessage(); err != nil {
		t.Fatalf("WebSocket 第二轮失败: %v", err)
	}
	_ = conn.Close()
	active.Wait()
	recorder.CloseInput()
	if err := recorder.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if failures.Load() != 0 {
		t.Fatal("客户端代理或录制报告错误")
	}
	sender := syncclient.Sender{Client: &http.Client{Transport: transport}, BaseURL: endpoint, Token: token}
	for {
		err = syncclient.SyncOnce(ctx, q, sender)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}
