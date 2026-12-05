package proxy_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"time"

	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/chain"
	"sseinspector/client/src/proxy"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
)

// 每次 response.create 根据模型分流，后续省略模型的消息保留前一轮会话。
func TestResponsesWebSocketRoutesAndRestoresModel(t *testing.T) {
	seen := make(chan string, 4)
	server := func(label string) *httptest.Server {
		upgrader := websocket.Upgrader{EnableCompression: true}
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.RequestURI() != "/v1/responses?test=1" {
				t.Errorf("转发路径或查询参数不正确: %s", r.URL.RequestURI())
			}
			seen <- label + ":" + r.Header.Get("Sec-WebSocket-Extensions")
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			lastModel := ""
			for {
				_, message, readErr := conn.ReadMessage()
				if readErr != nil {
					return
				}
				var event map[string]any
				if json.Unmarshal(message, &event) != nil {
					return
				}
				seen <- label + ":" + string(message)
				model, _ := event["model"].(string)
				if model == "" {
					model = lastModel
				}
				lastModel = model
				// 上游可能返回规范化后的型号，仍需回填客户端请求名。
				if model == "actual-b" {
					model = "actual-b-version"
				}
				response, _ := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"model": model}})
				if conn.WriteMessage(websocket.TextMessage, response) != nil {
					return
				}
			}
		}))
	}
	first := server("first")
	defer first.Close()
	second := server("second")
	defer second.Close()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	var sequence atomic.Int32

	direct := proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil),
		NewID:   func() (string, error) { return string(rune('a' + sequence.Add(1))), nil },
		OnError: func(err error) { t.Errorf("代理错误: %v", err) },
		Rules: []routing.Rule{
			// 两条模型规则各自声明目标地址与压缩设置，验证连接内的逐轮选路。
			// 握手阶段只按路径选择，带模型名的轮次仍按原始路径与模型选择。
			{Enabled: true, Prefix: "/outer", ModelPattern: "alias-a", ModelRewrite: "actual-a", Target: first.URL, RestoreResponseModel: true, WebSocketCompression: true},
			{Enabled: true, Prefix: "/outer", ModelPattern: "alias-b", ModelRewrite: "actual-b", Target: second.URL, RestoreResponseModel: true, WebSocketCompression: true},
			{Enabled: true, Prefix: "/outer", Target: first.URL, WebSocketCompression: true},
		}}
	proxyServer := newServer(direct)
	defer proxyServer.Close()
	dialer := websocket.Dialer{EnableCompression: true}
	conn, response, err := dialer.Dial("ws"+strings.TrimPrefix(proxyServer.URL, "http")+"/outer/v1/responses?test=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if !strings.Contains(response.Header.Get("Sec-Websocket-Extensions"), "permessage-deflate") {
		t.Fatal("客户端连接未协商压缩")
	}
	for _, tc := range []struct{ input, target, sent, want string }{
		{`{"type":"response.create","model":"alias-a"}`, "first", "actual-a", "alias-a"},
		{`{"type":"response.create","model":"alias-b"}`, "second", "actual-b", "alias-b"},
	} {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(tc.input)); err != nil {
			t.Fatal(err)
		}
		if header := <-seen; !strings.HasPrefix(header, tc.target+":permessage-deflate") {
			t.Fatalf("上游协商错误: %s", header)
		}
		if request := <-seen; !strings.Contains(request, `"model":"`+tc.sent+`"`) {
			t.Fatalf("上游模型错误: %s", request)
		}
		_, message, err := conn.ReadMessage()
		if err != nil || !strings.Contains(string(message), `"model":"`+tc.want+`"`) {
			t.Fatalf("响应模型回填错误: %s %v", message, err)
		}
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","previous_response_id":"resp-b"}`)); err != nil {
		t.Fatal(err)
	}
	if request := <-seen; !strings.Contains(request, `"previous_response_id":"resp-b"`) {
		t.Fatalf("续接请求错误: %s", request)
	}
	_, message, err := conn.ReadMessage()
	if err != nil || !strings.Contains(string(message), `"model":"alias-b"`) {
		t.Fatalf("续接响应回填错误: %s %v", message, err)
	}
}

// 只有模型规则时，握手先按路径接入，再依据首条消息选择上游。
func TestResponsesWebSocketHandshakeWithOnlyModelRule(t *testing.T) {
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_, message, err := conn.ReadMessage()
		if err == nil {
			_ = conn.WriteMessage(websocket.TextMessage, message)
		}
	}))
	defer upstream.Close()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	direct := proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil), NewID: testRequestCounter(), OnError: func(err error) { t.Error(err) }, Rules: []routing.Rule{{Enabled: true, Prefix: "/", ModelPattern: "alias(-[a-z]+)?", ModelRewrite: "actual", Target: upstream.URL}}}
	server := newServer(direct)
	defer server.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"alias"}`)); err != nil {
		t.Fatal(err)
	}
	_, message, err := conn.ReadMessage()
	if err != nil || !strings.Contains(string(message), `"model":"actual"`) {
		t.Fatalf("模型选路或改写失败: %s %v", message, err)
	}
}

// 普通 WebSocket 转发路径同样参与链路识别：上游收到本段链路头，客户端收到未识别节点的完整上报。
func TestPlainWebSocketSendsChainHeaders(t *testing.T) {
	seen := make(chan http.Header, 1)
	upgrader := websocket.Upgrader{EnableCompression: true}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Clone()
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, readErr := conn.ReadMessage(); readErr != nil {
				return
			}
			if conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"event"}`)) != nil {
				return
			}
		}
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	ctx := context.Background()
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(ctx, filepath.Join(t.TempDir(), "queue.db"), master, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	recorder := capture.New(q)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	direct := proxy.Direct{AuthKeys: []string{testAccessKey}, Rules: rootRules(target), Transport: transport, Recorder: recorder,
		NewID:   func() (string, error) { return "0123456789abcdef", nil },
		OnError: func(err error) { t.Errorf("代理错误: %v", err) }}
	proxyServer := newServer(direct)
	defer proxyServer.Close()
	dialer := websocket.Dialer{EnableCompression: true}
	conn, response, err := dialer.Dial("ws"+strings.TrimPrefix(proxyServer.URL, "http")+"/v1/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	headers := <-seen
	if headers.Get("X-Ssei-Protocol") != "1" || !chain.ValidTrace(headers.Get("X-Ssei-Trace")) || headers.Get("X-Ssei-Hop") != "0" {
		t.Fatalf("普通 WebSocket 上游未收到链路头: %v", headers)
	}
	if response.Header.Get("X-Ssei-Node") != "" {
		t.Fatal("未识别节点不应向客户端声明链路身份")
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"ping"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err = conn.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	time.Sleep(100 * time.Millisecond)
	recorder.CloseInput()
	if err := recorder.Run(ctx); err != nil {
		t.Fatal(err)
	}
	for {
		event, nextErr := q.Next(ctx)
		if errors.Is(nextErr, sql.ErrNoRows) {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		if event.RequestID != "0123456789abcdef" {
			t.Fatalf("普通 WebSocket 记录标识错误: %+v", event)
		}
		if err := q.Acknowledge(ctx, event.RequestID, event.Sequence); err != nil {
			t.Fatal(err)
		}
	}
}

// 关闭压缩后，客户端主动提出的 permessage-deflate 不会被代理接受，也不会被转发到上游。
func TestResponsesWebSocketCompressionDisabled(t *testing.T) {
	extensions := make(chan string, 4)
	upgrader := websocket.Upgrader{EnableCompression: true}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		extensions <- r.Header.Get("Sec-WebSocket-Extensions")
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, readErr := conn.ReadMessage(); readErr != nil {
				return
			}
			response, _ := json.Marshal(map[string]any{"type": "response.completed"})
			if conn.WriteMessage(websocket.TextMessage, response) != nil {
				return
			}
		}
	}))
	defer server.Close()
	target, _ := url.Parse(server.URL)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	var sequence atomic.Int32
	direct := proxy.Direct{AuthKeys: []string{testAccessKey}, Rules: rootRules(target), Transport: transport, Recorder: capture.New(nil),
		NewID:   func() (string, error) { return string(rune('a' + sequence.Add(1))), nil },
		OnError: func(err error) { t.Errorf("代理错误: %v", err) }}
	proxyServer := newServer(direct)
	defer proxyServer.Close()
	dialer := websocket.Dialer{EnableCompression: true}
	conn, response, err := dialer.Dial("ws"+strings.TrimPrefix(proxyServer.URL, "http")+"/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if strings.Contains(response.Header.Get("Sec-Websocket-Extensions"), "permessage-deflate") {
		t.Fatal("代理未开启压缩时不应与客户端协商压缩")
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"response.create","model":"alias"}`)); err != nil {
		t.Fatal(err)
	}
	if <-extensions != "" {
		t.Fatal("代理未开启压缩时不应向上游协商压缩")
	}
	if _, _, err = conn.ReadMessage(); err != nil {
		t.Fatal(err)
	}
}
