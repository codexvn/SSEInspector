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
	"time"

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
	var failureMessages sync.Map
	onError := func(err error) { failures.Add(1); failureMessages.LoadOrStore(err.Error(), struct{}{}) }
	// 上游由服务端自动识别；客户端先暂缓完整上报，收到节点声明后仅上报指标。
	rules := []routing.Rule{{Enabled: true, ModelPattern: "alias", ModelRewrite: "actual", RestoreResponseModel: true,
		Target: endpoint, WebSocketCompression: true}}
	rules = append(rules, routing.Rule{Enabled: true, Prefix: "/", Target: endpoint})
	settings := config.Config{Generation: "generation"}
	decrypt := func(header http.Header) error { return config.DecryptRequestHeaders(settings, master, header) }
	direct := &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: recorder, Rules: rules,
		NewID: newID, OnError: onError, DecryptHeaders: decrypt}
	direct.AuthKeys = []string{"chain-test-key"}
	through := proxy.Through{Direct: direct}
	var active sync.WaitGroup
	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	request.Header.Set("X-Ssei-Client-Token", token)
	request.Header.Set("X-Ssei-Client-Request-Id", "00000000000000000000000000000001")
	sealedToken, sealErr := vault.SealHeaderValue(ctx, master, settings.Generation, []byte("Bearer chain-test-key"), q)
	if sealErr != nil {
		t.Fatal(sealErr)
	}
	request.Header.Set("Authorization", sealedToken)
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || response.StatusCode != 200 || !strings.Contains(string(body), `"model":"alias"`) {
		t.Fatalf("HTTP 响应模型回填失败: status=%d err=%v", response.StatusCode, err)
	}
	conn, _, err := (&websocket.Dialer{EnableCompression: true, HandshakeTimeout: 10 * time.Second}).Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", http.Header{"Authorization": []string{sealedToken},
		"X-Ssei-Client-Token": []string{token}, "X-Ssei-Client-Connection-Id": []string{"00000000000000000000000000000002"}})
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
	// 普通转发路径的 WebSocket：独立 mock 上游不声明节点身份，链路头进入上游且完整记录保留。
	plainUpgrader := websocket.Upgrader{EnableCompression: true}
	plainUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Ssei-Protocol") != "1" || r.Header.Get("X-Ssei-Hop") != "0" {
			t.Errorf("普通 WebSocket 上游未收到链路头: %v", r.Header)
		}
		conn, upgradeErr := plainUpgrader.Upgrade(w, r, nil)
		if upgradeErr != nil {
			return
		}
		for {
			msgType, msg, readErr := conn.ReadMessage()
			if readErr != nil {
				return
			}
			if msgType == websocket.TextMessage && conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"event"}`)) != nil {
				return
			}
			_ = msg
		}
	}))
	defer plainUpstream.Close()
	plainTransport := http.DefaultTransport.(*http.Transport).Clone()
	plainTransport.DisableCompression = true
	defer plainTransport.CloseIdleConnections()
	plainTarget, _ := url.Parse(plainUpstream.URL)
	plainDirect := &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: plainTransport, Recorder: recorder, Rules: rootRules(plainTarget),
		NewID: newID, OnError: onError}
	plainDirect.AuthKeys = []string{"chain-test-key"}
	plainServer := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active.Add(1)
		defer active.Done()
		plainDirect.ServeHTTP(w, r)
	}))
	defer plainServer.Close()
	// 普通 WebSocket 不解析消息语义，任意路径都会走透明转发桥。
	plainConn, plainResp, plainErr := (&websocket.Dialer{EnableCompression: true}).Dial("ws"+strings.TrimPrefix(plainServer.URL, "http")+"/v1/messages", http.Header{"Authorization": []string{sealedToken}})
	if plainErr != nil {
		body := ""
		if plainResp != nil {
			raw, _ := io.ReadAll(plainResp.Body)
			body = string(raw)
		}
		t.Fatalf("plain ws: %v status=%d body=%s", plainErr, plainResp.StatusCode, body)
	}
	// 写入一帧并等待回帧，保证普通 WebSocket 完整记录包含双向字节数。
	if writeErr := plainConn.WriteMessage(websocket.TextMessage, []byte(`{"type":"ping"}`)); writeErr != nil {
		t.Fatalf("普通 WebSocket 写入失败: %v", writeErr)
	}
	if _, _, readErr := plainConn.ReadMessage(); readErr != nil {
		t.Fatalf("普通 WebSocket 回读失败: %v", readErr)
	}
	_ = plainConn.Close()
	active.Wait()
	recorder.CloseInput()
	if err := recorder.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if failures.Load() != 0 {
		var details []string
		failureMessages.Range(func(key, value any) bool { details = append(details, key.(string)); return true })
		t.Fatalf("客户端代理或录制报告错误: %s", strings.Join(details, "; "))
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
