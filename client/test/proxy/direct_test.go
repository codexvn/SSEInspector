//go:build libsqlite3

package proxy_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/proxy"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
)

// 内网代理保留客户端编码与原始字节，逐跳头不发送给上游。
func TestDirectPreservesEncodedBodiesAndRecordsEvents(t *testing.T) {
	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := writer.Write([]byte("request body")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	wire := append([]byte(nil), compressed.Bytes()...)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(body, wire) {
			t.Error("请求正文发生变化")
		}
		if r.Header.Get("Content-Encoding") != "gzip" || r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("请求编码发生变化")
		}
		if r.Header.Get("X-Internal-Hop") != "" {
			t.Error("逐跳头泄露到上游")
		}
		if r.Header.Get("Authorization") != "Bearer replacement" {
			t.Error("认证覆盖未生效")
		}
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(wire)
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	key, err := vault.GenerateMaster()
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
	var captureError error
	handler := proxy.Direct{Target: target, Transport: transport, Recorder: recorder,
		Rules: []routing.Rule{{Enabled: true, ModelPattern: "*", Headers: []routing.HeaderRule{
			{Name: "Authorization", Mode: "set", Value: "Bearer replacement"},
			{Name: "X-Internal-Hop", Mode: "set", Value: "configured"},
		}}},
		NewID: func() (string, error) { return "request", nil }, OnError: func(err error) { captureError = err }}
	served := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
		close(served)
	}))
	defer server.Close()
	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/messages", bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Encoding", "gzip")
	request.Header.Set("Accept-Encoding", "identity")
	request.Header.Set("Connection", "X-Internal-Hop")
	request.Header.Set("X-Internal-Hop", "private")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(response.Body)
	if closeErr := response.Body.Close(); err == nil {
		err = closeErr
	}
	if err != nil || !bytes.Equal(got, wire) || response.Header.Get("Content-Encoding") != "gzip" {
		t.Fatal("响应正文或编码发生变化")
	}
	<-served
	recorder.CloseInput()
	if err = recorder.Run(ctx); err != nil {
		t.Fatal(err)
	}
	if captureError != nil {
		t.Fatalf("录制失败: %v", captureError)
	}
	var requestBytes, responseBytes []byte
	var kinds []string
	for {
		event, err := q.Next(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		kinds = append(kinds, event.Kind)
		switch event.Kind {
		case "request.body_chunk":
			requestBytes = append(requestBytes, event.Payload...)
		case "response.body_chunk":
			responseBytes = append(responseBytes, event.Payload...)
		}
		if err = q.Acknowledge(ctx, "request", event.Sequence); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(requestBytes, wire) || !bytes.Equal(responseBytes, wire) {
		t.Fatalf("录制字节不完整: %v", kinds)
	}
	if len(kinds) < 6 || kinds[0] != "request.started" || kinds[len(kinds)-2] != "response.completed" || kinds[len(kinds)-1] != "metrics.completed" {
		t.Fatalf("录制事件顺序无效: %v", kinds)
	}
}

func TestDirectRejectsAutomaticDecompression(t *testing.T) {
	target, _ := url.Parse("http://127.0.0.1")
	handler := proxy.Direct{Target: target, Transport: http.DefaultTransport.(*http.Transport).Clone(), Recorder: capture.New(nil),
		NewID: func() (string, error) { return "request", nil }, OnError: func(error) {}}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatal("自动解压未禁用时必须拒绝代理")
	}
}

// 上游在响应中途断开时，不得将残缺正文标记为完整响应。
func TestDirectMarksIncompleteResponse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("partial"))
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	key, err := vault.GenerateMaster()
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
	var mu sync.Mutex
	var failures int
	handler := proxy.Direct{Target: target, Transport: transport, Recorder: recorder,
		NewID: func() (string, error) { return "request", nil }, OnError: func(error) { mu.Lock(); failures++; mu.Unlock() }}
	served := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	response, err := server.Client().Get(server.URL + "/v1/messages")
	if err == nil {
		_, err = io.ReadAll(response.Body)
		response.Body.Close()
	}
	if err == nil {
		t.Fatal("残缺响应不能作为完整响应返回")
	}
	select {
	case <-served:
	case <-time.After(5 * time.Second):
		t.Fatal("代理未结束")
	}
	recorder.CloseInput()
	if err = recorder.Run(ctx); err != nil {
		t.Fatal(err)
	}
	incomplete, completed := false, false
	for {
		event, err := q.Next(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		incomplete = incomplete || event.Kind == "capture.incomplete"
		completed = completed || event.Kind == "response.completed"
		if err = q.Acknowledge(ctx, "request", event.Sequence); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	gotFailures := failures
	mu.Unlock()
	if !incomplete || completed || gotFailures == 0 {
		t.Fatal("应记录不完整状态并报告传输错误")
	}
}

// SSE 第一段应在上游仍保持连接时到达客户端。
func TestDirectStreamsSSEBeforeUpstreamCompletes(t *testing.T) {
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: first\n\n")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "data: second\n\n")
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	key, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(context.Background(), filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	recorder := capture.New(q)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	served := make(chan struct{})
	handler := proxy.Direct{Target: target, Transport: transport, Recorder: recorder,
		NewID: func() (string, error) { return "request", nil }, OnError: func(error) { t.Error("代理或录制失败") }}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(served)
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	client := server.Client()
	client.Timeout = 5 * time.Second
	response, err := client.Get(server.URL + "/v1/messages")
	if err != nil {
		close(release)
		t.Fatal(err)
	}
	reader := bufio.NewReader(response.Body)
	line, err := reader.ReadString('\n')
	if err != nil || line != "data: first\n" {
		close(release)
		response.Body.Close()
		t.Fatalf("首个 SSE 片段未及时到达: %q, %v", line, err)
	}
	close(release)
	if _, err = io.Copy(io.Discard, reader); err != nil {
		t.Fatal(err)
	}
	if err = response.Body.Close(); err != nil {
		t.Fatal(err)
	}
	<-served
	recorder.CloseInput()
	if err = recorder.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	// 消费队列后再关闭，避免 Windows 上最后一次 WAL 写入与临时目录清理竞争。
	for {
		event, nextErr := q.Next(context.Background())
		if errors.Is(nextErr, sql.ErrNoRows) {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		if err = q.Acknowledge(context.Background(), event.RequestID, event.Sequence); err != nil {
			t.Fatal(err)
		}
	}
}
