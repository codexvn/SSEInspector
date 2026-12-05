//go:build libsqlite3

package proxy_test

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"sseinspector/client/src/capture"
	"sseinspector/client/src/chain"
	"sseinspector/client/src/proxy"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/vault"
)

// WebSocket 转发携带链路版本标识；未识别节点时保留完整记录上报。
func TestWebSocketSendsChainHeadersAndRecordsEvents(t *testing.T) {
	const connectionID = "1234567890abcdef1234567890abcdef"
	seen := make(chan http.Header, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		conn, err := (&websocket.Upgrader{EnableCompression: true}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.completed","response":{"model":"actual"}}`))
		_, _, _ = conn.ReadMessage()
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(context.Background(), filepath.Join(t.TempDir(), "queue.db"), master, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	recorder := capture.New(q)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	finished := make(chan struct{})
	direct := proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: recorder, Rules: rootRules(target),
		NewID:   func() (string, error) { return connectionID, nil },
		OnError: func(err error) { t.Errorf("代理错误: %v", err) }}
	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { direct.ServeHTTP(w, r); close(finished) }))
	defer server.Close()
	client, _, err := (&websocket.Dialer{EnableCompression: true}).Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"actual"}`)); err != nil {
		t.Fatal(err)
	}
	_, _, err = client.ReadMessage()
	if err != nil {
		t.Fatal(err)
	}
	_ = client.Close()
	<-finished
	headers := <-seen
	if headers.Get("X-Ssei-Protocol") != "1" || !chain.ValidTrace(headers.Get("X-Ssei-Trace")) || headers.Get("X-Ssei-Hop") != "0" {
		t.Fatal("转发握手缺少链路标识")
	}
	recorder.CloseInput()
	if err := recorder.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	id := headers.Get("X-Ssei-Trace") + ":1"
	var kinds []string
	for {
		event, nextErr := q.Next(context.Background())
		if errors.Is(nextErr, sql.ErrNoRows) {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		if event.RequestID != id {
			t.Fatalf("请求标识错误: %+v", event)
		}
		if event.Sequence == 0 && (event.Kind != "request.started" || !strings.Contains(event.Metadata, `"direct_report"`)) {
			t.Fatalf("关联事件错误: %+v", event)
		}
		kinds = append(kinds, event.Kind)
		if err := q.Acknowledge(context.Background(), id, event.Sequence); err != nil {
			t.Fatal(err)
		}
	}
	if len(kinds) < 6 || kinds[len(kinds)-1] != "metrics.completed" {
		t.Fatalf("录制事件顺序无效: %v", kinds)
	}
}

// HTTP 转发携带链路标识；普通上游不返回节点声明时保留完整记录上报。
func TestHTTPSendsChainHeadersAndRecordsEvents(t *testing.T) {
	const requestID = "1234567890abcdef1234567890abcdef"
	seen := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("X-Ssei-Trace")
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("response"))
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(context.Background(), filepath.Join(t.TempDir(), "queue.db"), master, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	recorder := capture.New(q)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	server := newServer(proxy.Through{Direct: &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: recorder, Rules: rootRules(target),
		NewID: func() (string, error) { return requestID, nil }, OnError: func(err error) { t.Errorf("代理错误: %v", err) }}})
	defer server.Close()
	response, err := server.Client().Post(server.URL+"/v1/responses", "application/json", strings.NewReader(`{"model":"test"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, response.Body)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	trace := <-seen
	if !chain.ValidTrace(trace) {
		t.Fatalf("关联标识错误: %s", trace)
	}
	recorder.CloseInput()
	if err := recorder.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	var metrics struct {
		Total         int64 `json:"total_ns"`
		RequestBytes  int64 `json:"request_bytes"`
		ResponseBytes int64 `json:"response_bytes"`
	}
	var kinds []string
	for {
		event, nextErr := q.Next(context.Background())
		if errors.Is(nextErr, sql.ErrNoRows) {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		if event.RequestID != requestID {
			t.Fatalf("请求标识错误: %+v", event)
		}
		if event.Sequence == 0 && (event.Kind != "request.started" || !strings.Contains(event.Metadata, `"trace_id"`)) {
			t.Fatalf("请求开始事件错误: %+v", event)
		}
		kinds = append(kinds, event.Kind)
		if event.Kind == "metrics.completed" {
			if err := json.Unmarshal([]byte(event.Metadata), &metrics); err != nil {
				t.Fatal(err)
			}
		}
		if err := q.Acknowledge(context.Background(), requestID, event.Sequence); err != nil {
			t.Fatal(err)
		}
	}
	if len(kinds) < 5 || kinds[len(kinds)-1] != "metrics.completed" || metrics.Total <= 0 || metrics.RequestBytes == 0 || metrics.ResponseBytes == 0 {
		t.Fatalf("录制事件或指标不完整: %v %+v", kinds, metrics)
	}
}

// 代理保留请求和录制的原始字节，并根据客户端声明解压响应。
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
			t.Error("认证请求头解密未生效")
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
	handler := proxy.Direct{AuthKeys: []string{testAccessKey}, Rules: rootRules(target), Transport: transport, Recorder: recorder,
		NewID: func() (string, error) { return "request", nil }, OnError: func(err error) { captureError = err },
		DecryptHeaders: func(header http.Header) error {
			header.Set("Authorization", "Bearer replacement")
			return nil
		}}
	// 解密后的调用方凭据参与认证。
	handler.AuthKeys = []string{"replacement"}
	served := make(chan struct{})
	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	if err != nil || string(got) != "request body" || response.Header.Get("Content-Encoding") != "" {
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
	handler := proxy.Direct{AuthKeys: []string{testAccessKey}, Rules: rootRules(target), Transport: http.DefaultTransport.(*http.Transport).Clone(), Recorder: capture.New(nil),
		NewID: func() (string, error) { return "request", nil }, OnError: func(error) {}}
	response := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer "+testAccessKey)
	handler.ServeHTTP(response, req)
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
	handler := proxy.Direct{AuthKeys: []string{testAccessKey}, Rules: rootRules(target), Transport: transport, Recorder: recorder,
		NewID: func() (string, error) { return "request", nil }, OnError: func(error) { mu.Lock(); failures++; mu.Unlock() }}
	served := make(chan struct{})
	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	handler := proxy.Direct{AuthKeys: []string{testAccessKey}, Rules: rootRules(target), Transport: transport, Recorder: recorder,
		NewID: func() (string, error) { return "request", nil }, OnError: func(error) { t.Error("代理或录制失败") }}
	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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

// 模型改写规则对无正文请求不生效，也不拒绝请求；改写发生时观测数据保留调用方的原始正文。
func TestDirectSkipsModelRewriteWithoutBodyAndRecordsOriginalBytes(t *testing.T) {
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
	var upstreamBodies sync.Map
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		upstreamBodies.Store(r.URL.Path, string(body))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	rules := rootRules(target)
	rules[0].Prefix = "/"
	rules[0].ModelRewrite = "upstream-model"
	handler := proxy.Direct{AuthKeys: []string{testAccessKey}, Rules: rules, Transport: transport, Recorder: recorder,
		NewID: requestCounter(), OnError: func(err error) { t.Error(err) }}
	// 响应返回时 handler 的 defer 可能尚未执行；等待它结束再关闭录制器，避免把正常的收尾误判为失败。
	var served sync.WaitGroup
	served.Add(2)
	server := newServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer served.Done()
		handler.ServeHTTP(w, r)
	}))
	defer server.Close()

	// 无正文的 GET 带通配规则：不能因为没有 model 字段而返回 400。
	response, err := http.Get(server.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("无正文请求被拒绝: %d", response.StatusCode)
	}
	// 带正文的请求命中同一规则：上游看到改写后的模型名，队列里保存的是原始字节。
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"client-model","x":1}`))
	request.Header.Set("Content-Type", "application/json")
	response, err = http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if got, _ := upstreamBodies.Load("/v1/chat/completions"); got != `{"model":"upstream-model","x":1}` {
		t.Fatalf("上游未收到改写后的模型: %v", got)
	}
	served.Wait()
	recorder.CloseInput()
	if err = recorder.Run(ctx); err != nil {
		t.Fatal(err)
	}
	var recorded []byte
	for {
		event, nextErr := q.Next(ctx)
		if errors.Is(nextErr, sql.ErrNoRows) {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		if event.Kind == "request.body_chunk" {
			recorded = append(recorded, event.Payload...)
		}
		if err = q.Acknowledge(ctx, event.RequestID, event.Sequence); err != nil {
			t.Fatal(err)
		}
	}
	if string(recorded) != `{"model":"client-model","x":1}` {
		t.Fatalf("观测数据未保留原始正文: %s", recorded)
	}
}

// requestCounter 为同一测试中的多个请求生成不同的标识，避免录制器把它们当作同一请求。
func requestCounter() func() (string, error) {
	var count atomic.Int64
	return func() (string, error) {
		return strconv.FormatInt(count.Add(1), 10), nil
	}
}

// 访问密钥必填：未配置密钥时拒绝全部请求，配置后只放行匹配的密钥；链路头不能替代认证。
func TestDirectRequiresAccessKey(t *testing.T) {
	var hits atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	serve := func(keys []string) *httptest.Server {
		direct := proxy.Direct{Transport: transport, Recorder: capture.New(nil), Rules: rootRules(target), AuthKeys: keys,
			NewID: func() (string, error) { return "0123456789abcdef", nil }, OnError: func(err error) { t.Errorf("代理错误: %v", err) }}
		return newServer(http.HandlerFunc(direct.ServeHTTP))
	}
	do := func(server *httptest.Server, key string) int {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, server.URL+"/v1/responses", strings.NewReader(`{"model":"test"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		response, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		return response.StatusCode
	}

	unconfigured := serve(nil)
	// 携带完整链路头也不能绕过访问密钥。
	chained, err := http.NewRequest(http.MethodPost, unconfigured.URL+"/v1/responses", strings.NewReader(`{"model":"test"}`))
	if err != nil {
		t.Fatal(err)
	}
	chained.Header.Set(chain.VersionHeader, chain.Version)
	chained.Header.Set(chain.TraceHeader, "1234567890abcdef1234567890abcdef")
	chained.Header.Set(chain.HopHeader, "0")
	response, err := unconfigured.Client().Do(chained)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized || hits.Load() != 0 {
		t.Fatalf("未配置密钥应拒绝请求: status=%d hits=%d", response.StatusCode, hits.Load())
	}
	unconfigured.Close()

	server := serve([]string{"secret"})
	defer server.Close()
	if status := do(server, ""); status != http.StatusUnauthorized {
		t.Fatalf("缺少密钥应拒绝请求，实际 %d", status)
	}
	if status := do(server, "wrong"); status != http.StatusUnauthorized {
		t.Fatalf("错误密钥应拒绝请求，实际 %d", status)
	}
	if status := do(server, "secret"); status != http.StatusOK {
		t.Fatalf("正确密钥应放行，实际 %d", status)
	}
	if hits.Load() != 1 {
		t.Fatalf("上游调用次数错误: %d", hits.Load())
	}
}
