package proxy_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/proxy"
	"sseinspector/client/src/routing"
)

// 每次 response.create 根据模型分流，后续省略模型的消息保留前一轮会话。
func TestResponsesWebSocketRoutesAndRestoresModel(t *testing.T) {
	seen := make(chan string, 4)
	server := func(label string) *httptest.Server {
		upgrader := websocket.Upgrader{EnableCompression: true}
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	target, _ := url.Parse(first.URL)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	var sequence atomic.Int32
	def := directUpstream(target)
	def.WebSocketCompression = true
	direct := proxy.Direct{Default: def, SSEInspectorURL: target, Transport: transport, Recorder: capture.New(nil),
		NewID:   func() (string, error) { return string(rune('a' + sequence.Add(1))), nil },
		OnError: func(err error) { t.Errorf("代理错误: %v", err) },
		Rules: []routing.Rule{
			{Enabled: true, ModelPattern: "alias-a", ModelRewrite: "actual-a", RestoreResponseModel: true},
			{Enabled: true, ModelPattern: "alias-b", ModelRewrite: "actual-b", Target: second.URL, RestoreResponseModel: true, WebSocketCompression: true},
		}}
	proxyServer := httptest.NewServer(direct)
	defer proxyServer.Close()
	dialer := websocket.Dialer{EnableCompression: true}
	conn, response, err := dialer.Dial("ws"+strings.TrimPrefix(proxyServer.URL, "http")+"/v1/responses", nil)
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
	direct := proxy.Direct{Default: directUpstream(target), SSEInspectorURL: target, Transport: transport, Recorder: capture.New(nil),
		NewID:   func() (string, error) { return string(rune('a' + sequence.Add(1))), nil },
		OnError: func(err error) { t.Errorf("代理错误: %v", err) }}
	proxyServer := httptest.NewServer(direct)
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
