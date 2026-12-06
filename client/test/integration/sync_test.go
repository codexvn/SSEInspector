//go:build libsqlite3

package integration_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/proxy"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/syncclient"
	"sseinspector/client/src/vault"
)

// 使用临时 TLS 服务和实际 SQLCipher 队列验证跨语言同步。
func TestNodeReceiver(t *testing.T) {
	endpoint := os.Getenv("SSEI_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("由服务端集成测试启动")
	}
	cert, err := os.ReadFile(os.Getenv("SSEI_TEST_CERT"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		t.Fatal("测试证书无效")
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	key, err := vault.QueueKey(master)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	q, err := queue.Open(ctx, filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	recorder := capture.New(q)
	if err = recorder.Record("integration-request", "request.body_chunk", `{"count":9007199254740993,"ratio":1.0}`, []byte("test-request-bytes")); err != nil {
		t.Fatal(err)
	}
	if err = recorder.Record("integration-request", "response.body_chunk", "{}", []byte("test-response-bytes")); err != nil {
		t.Fatal(err)
	}
	if err = recorder.Finish("integration-request"); err != nil {
		t.Fatal(err)
	}
	recorder.CloseInput()
	if err = recorder.Run(ctx); err != nil {
		t.Fatal(err)
	}
	first, err := q.Next(ctx)
	if err != nil {
		t.Fatal(err)
	}
	sender := syncclient.Sender{Client: client, BaseURL: endpoint, Token: os.Getenv("SSEI_TEST_TOKEN")}
	for i := 0; i < 2; i++ {
		if err = syncclient.SyncOnce(ctx, q, sender); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = q.Next(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("已确认事件仍在队列中: %v", err)
	}
	// 已删除的本地事件可以安全重传，服务端应给出相同确认。
	receipt, err := sender.Send(ctx, q.Epoch(), first)
	if err != nil || receipt.CommittedThrough != 1 {
		t.Fatalf("重传确认无效: %+v, %v", receipt, err)
	}
}

// 内网 HTTP 请求先经异步录制，再由真实同步接收端确认持久化。
func TestNodeDirectReceiver(t *testing.T) {
	endpoint := os.Getenv("SSEI_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("由服务端集成测试启动")
	}
	cert, err := os.ReadFile(os.Getenv("SSEI_TEST_CERT"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		t.Fatal("测试证书无效")
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, err := io.ReadAll(r.Body); err != nil || string(body) != "direct-request" {
			t.Error("上游请求不一致")
		}
		_, _ = io.WriteString(w, "direct-response")
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	key, err := vault.QueueKey(master)
	if err != nil {
		t.Fatal(err)
	}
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
	var failures atomic.Int32
	served := make(chan struct{})
	handler := proxy.Direct{AuthKeys: []string{testAccessKey}, Rules: rootRules(target), Transport: transport, Recorder: recorder,
		NewID: func() (string, error) { return "integration-direct", nil }, OnError: func(error) { failures.Add(1) }}
	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	response, err := server.Client().Post(server.URL+"/v1/messages", "application/json", strings.NewReader("direct-request"))
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || string(body) != "direct-response" {
		t.Fatal("客户端响应不一致")
	}
	<-served
	recorder.CloseInput()
	if err = recorder.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if failures.Load() != 0 {
		t.Fatal("业务录制发生错误")
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}}
	sender := syncclient.Sender{Client: client, BaseURL: endpoint, Token: os.Getenv("SSEI_TEST_TOKEN")}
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

// 中转模式使用外层 zstd 压缩请求，真实 SSEInspector 代理入口必须还原调用方原始字节。
func TestNodeThroughReceiver(t *testing.T) {
	proxyEndpoint := os.Getenv("SSEI_TEST_PROXY")
	if proxyEndpoint == "" {
		t.Skip("由服务端集成测试启动")
	}
	cert, err := os.ReadFile(os.Getenv("SSEI_TEST_CERT"))
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		t.Fatal("测试证书无效")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	defer transport.CloseIdleConnections()
	target, err := url.Parse(proxyEndpoint)
	if err != nil {
		t.Fatal(err)
	}
	var failures atomic.Int32
	server := newServer(proxy.Through{Direct: &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil), Rules: rootRules(target),
		NewID: func() (string, error) { return "integration-through", nil }, OnError: func(error) { failures.Add(1) }}})
	defer server.Close()
	payload := strings.Repeat(`{"model":"echo-test"}`, 1000)
	request, err := http.NewRequest(http.MethodPost, server.URL+"/client-through-echo", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, readErr := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || readErr != nil || response.StatusCode != http.StatusOK || string(body) != payload {
		t.Fatalf("中转正文不一致: status=%d, len=%d, err=%v, body=%q", response.StatusCode, len(body), err, string(body))
	}
	if failures.Load() != 0 {
		t.Fatal("中转代理报告了失败")
	}
}
