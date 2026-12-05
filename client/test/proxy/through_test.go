package proxy_test

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zstd"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/proxy"
	"sseinspector/client/src/routing"
)

// WebSocket 升级与双向数据应透传，不能返回 501 或修改消息。
func TestThroughWebSocketUpgradePassthrough(t *testing.T) {
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
			t.Error("升级头缺失")
			return
		}
		if r.Header.Get("Sec-WebSocket-Extensions") != "" {
			t.Error("不应向上游协商 WebSocket 压缩")
		}
		// 客户端未声明压缩时不得向上游协商，这里用标准升级器完成合法握手。
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		kind, data, err := conn.ReadMessage()
		if err == nil {
			_ = conn.WriteMessage(kind, data)
		}
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	server := newServer(proxy.Through{Direct: &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil), NewID: testRequestCounter(), Rules: rootRules(target), OnError: func(error) { t.Error("代理报告失败") }}})
	defer server.Close()
	dialer := websocket.Dialer{EnableCompression: true}
	conn, response, err := dialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// 客户端声明了压缩扩展，代理必须移除它，因此握手响应中不能出现 Sec-WebSocket-Extensions。
	if response.StatusCode != http.StatusSwitchingProtocols || response.Header.Get("Sec-WebSocket-Extensions") != "" {
		t.Fatalf("升级或压缩协商不符合预期: %d %q", response.StatusCode, response.Header.Get("Sec-WebSocket-Extensions"))
	}
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("abcdef")); err != nil {
		t.Fatal(err)
	}
	_, actual, err := conn.ReadMessage()
	if err != nil || string(actual) != "abcdef" {
		t.Fatalf("双向流不一致: %q %v", actual, err)
	}
}

// 分流上游只收到标准内容编码，内部同步令牌与传输标识不能泄露到目标服务。
func TestThroughCompressesRoutedUpstream(t *testing.T) {
	for _, algorithm := range []string{"gzip", "deflate", "br", "zstd"} {
		t.Run(algorithm, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Content-Encoding") != algorithm || r.Header.Get("X-SSEI-Client-Token") != "" || r.Header.Get("X-SSEI-Transport-Encoding") != "" {
					t.Error("上游请求编码或内部传输头不正确")
					return
				}
				var reader io.ReadCloser
				var err error
				switch algorithm {
				case "gzip":
					reader, err = gzip.NewReader(r.Body)
				case "deflate":
					reader, err = zlib.NewReader(r.Body)
				case "br":
					reader = io.NopCloser(brotli.NewReader(r.Body))
				case "zstd":
					var decoder *zstd.Decoder
					decoder, err = zstd.NewReader(r.Body)
					if err == nil {
						reader = decoder.IOReadCloser()
					}
				}
				if err != nil {
					t.Error(err)
					return
				}
				defer reader.Close()
				body, err := io.ReadAll(reader)
				if err != nil || string(body) != `{"model":"chosen","content":"payload"}` {
					t.Error("压缩正文无法还原")
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer upstream.Close()
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.DisableCompression = true
			defer transport.CloseIdleConnections()
			handler := proxy.Through{Direct: &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil), NewID: testRequestCounter(), OnError: func(error) { t.Error("代理报告失败") }, Rules: []routing.Rule{{Enabled: true, Prefix: "/", ModelPattern: "chosen", Target: upstream.URL, RequestCompression: algorithm}}}}
			server := newServer(handler)
			defer server.Close()
			request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/messages", strings.NewReader(`{"model":"chosen","content":"payload"}`))
			request.Header.Set("Content-Type", "application/json")
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != http.StatusNoContent {
				t.Fatalf("状态码错误: %d", response.StatusCode)
			}
		})
	}
}

func TestThroughCompressesIdentityRequestBeforeSSEInspector(t *testing.T) {
	seen := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if r.Header.Get("Content-Encoding") != "zstd" || r.Header.Get("Authorization") != "Bearer model" ||
			r.Header.Get("Accept-Encoding") != "identity" {
			t.Error("客户端传输头或原始请求头不一致")
		}
		decoded, err := zstd.NewReader(bytes.NewReader(body))
		if err != nil {
			t.Error(err)
			return
		}
		plain, err := io.ReadAll(decoded)
		decoded.Close()
		if err != nil || string(plain) != `{"model":"gpt"}` {
			t.Error("客户端请求正文压缩或还原失败")
			return
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, "ok")
		seen <- struct{}{}
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	rules := rootRules(target)
	rules[0].RequestCompression = "zstd"
	direct := &proxy.Direct{AuthKeys: []string{"model"}, Transport: transport, Recorder: capture.New(nil), NewID: testRequestCounter(), Rules: rules,
		OnError: func(error) { t.Error("代理报告失败") }}
	handler := proxy.Through{Direct: direct}
	server := newServer(handler)
	defer server.Close()
	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/responses", bytes.NewReader([]byte(`{"model":"gpt"}`)))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer model")
	request.Header.Set("Accept-Encoding", "identity")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil || response.StatusCode != http.StatusCreated || string(body) != "ok" {
		t.Fatal("客户端响应不一致")
	}
	<-seen
}

// 响应回填只替换协议模型字段，保留工具内容，并支持流式压缩响应。
func TestThroughRestoresResponseModel(t *testing.T) {
	for _, compressed := range []bool{false, true} {
		t.Run(strconv.FormatBool(compressed), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				var output io.Writer = w
				var encoder *gzip.Writer
				if compressed {
					w.Header().Set("Content-Encoding", "gzip")
					encoder = gzip.NewWriter(w)
					output = encoder
				}
				_, _ = io.WriteString(output, "data: {\"model\":\"actual-version\",\"text\":\"actual\"}\n\ndata: {\"response\":{\"model\":\"actual\"}}\n\nevent: message\ndata: {\ndata: \"model\":\"actual\"}\n\ndata: [DONE]\n\n")
				if encoder != nil {
					_ = encoder.Close()
				}
			}))
			defer upstream.Close()
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.DisableCompression = true
			defer transport.CloseIdleConnections()
			handler := proxy.Through{Direct: &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil), NewID: testRequestCounter(), OnError: func(error) { t.Error("代理报告失败") }, Rules: []routing.Rule{{Enabled: true, Prefix: "/", ModelPattern: "alias", Target: upstream.URL, ModelRewrite: "actual", RestoreResponseModel: true}}}}
			server := newServer(handler)
			defer server.Close()
			request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/responses", strings.NewReader(`{"model":"alias"}`))
			request.Header.Set("Content-Type", "application/json")
			request.Header.Set("Accept-Encoding", "gzip")
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			var reader io.Reader = response.Body
			if response.Header.Get("Content-Encoding") == "gzip" {
				decoder, decodeErr := gzip.NewReader(response.Body)
				if decodeErr != nil {
					t.Fatal(decodeErr)
				}
				defer decoder.Close()
				reader = decoder
			}
			body, err := io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			want := "data: {\"model\":\"alias\",\"text\":\"actual\"}\n\ndata: {\"response\":{\"model\":\"alias\"}}\n\nevent: message\ndata: {\ndata: \"model\":\"alias\"}\n\ndata: [DONE]\n\n"
			if string(body) != want {
				t.Fatalf("响应不一致: %s", body)
			}
		})
	}
}

// 回填不能改写响应中的其他文本，并应尊重上游禁止转换的声明。
func TestThroughRestoresJSONModelAndRespectsNoTransform(t *testing.T) {
	for _, forbidden := range []bool{false, true} {
		t.Run(strconv.FormatBool(forbidden), func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if forbidden {
					w.Header().Set("Cache-Control", "no-transform")
				}
				_, _ = io.WriteString(w, `{"model":"actual","content":{"model":"actual"}}`)
			}))
			defer upstream.Close()
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.DisableCompression = true
			defer transport.CloseIdleConnections()
			handler := proxy.Through{Direct: &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil), NewID: testRequestCounter(), OnError: func(error) {}, Rules: []routing.Rule{{Enabled: true, Prefix: "/", ModelPattern: "alias", Target: upstream.URL, ModelRewrite: "actual", RestoreResponseModel: true}}}}
			server := newServer(handler)
			defer server.Close()
			request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/messages", strings.NewReader(`{"model":"alias"}`))
			request.Header.Set("Content-Type", "application/json")
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			body, err := io.ReadAll(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			if forbidden {
				if response.StatusCode != http.StatusBadGateway {
					t.Fatalf("应拒绝转换: %d", response.StatusCode)
				}
			} else if string(body) != `{"model":"alias","content":{"model":"actual"}}` {
				t.Fatalf("响应字段被错误修改: %s", body)
			}
		})
	}
}

// Brotli 响应回填后仍保持客户端接收的 br 编码。
func TestThroughRestoresBrotliResponse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "br")
		encoder := brotli.NewWriter(w)
		_, _ = io.WriteString(encoder, `{"model":"actual","content":"unchanged"}`)
		_ = encoder.Close()
	}))
	defer upstream.Close()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	handler := proxy.Through{Direct: &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil), NewID: testRequestCounter(), OnError: func(error) { t.Error("代理报告失败") }, Rules: []routing.Rule{{Enabled: true, Prefix: "/", ModelPattern: "alias", Target: upstream.URL, ModelRewrite: "actual", RestoreResponseModel: true}}}}
	server := newServer(handler)
	defer server.Close()
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/messages", strings.NewReader(`{"model":"alias"}`))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Accept-Encoding", "br")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.Header.Get("Content-Encoding") != "br" {
		t.Fatal("响应编码发生变化")
	}
	body, err := io.ReadAll(brotli.NewReader(response.Body))
	if err != nil || string(body) != `{"model":"alias","content":"unchanged"}` {
		t.Fatalf("响应不一致: %s %v", body, err)
	}
}

func TestThroughDoesNotDoubleCompressEncodedRequest(t *testing.T) {
	var encoded bytes.Buffer
	writer := gzip.NewWriter(&encoded)
	if _, err := writer.Write([]byte("already compressed")); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	wire := append([]byte(nil), encoded.Bytes()...)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Equal(body, wire) || r.Header.Get("Content-Encoding") != "gzip" ||
			r.Header.Get("X-SSEI-Transport-Encoding") != "" {
			t.Error("已压缩请求必须原样透传")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	rules := rootRules(target)
	rules[0].RequestCompression = "zstd"
	server := newServer(proxy.Through{Direct: &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil), NewID: testRequestCounter(), Rules: rules,
		OnError: func(error) { t.Error("代理报告失败") }}})
	defer server.Close()
	request, err := http.NewRequest(http.MethodPost, server.URL+"/v1/messages", bytes.NewReader(wire))
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("Content-Encoding", "gzip")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatal("已压缩请求响应不一致")
	}
}

func TestThroughAppliesFirstMatchingModelAlias(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
			Other string `json:"other"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body.Model != "upstream-model" || body.Other != "preserved" {
			t.Errorf("模型别名转换不正确: %+v", body)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	server := newServer(proxy.Through{Direct: &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil), NewID: testRequestCounter(),
		Rules: []routing.Rule{
			{Enabled: true, Prefix: "/", ModelPattern: "glm-5.4", Target: upstream.URL, ModelRewrite: "upstream-model"},
			{Enabled: true, Prefix: "/", ModelPattern: "*", Target: upstream.URL, ModelRewrite: "too-late"},
		}, OnError: func(error) { t.Error("代理报告失败") }}})
	defer server.Close()
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/messages", strings.NewReader(`{"model":"glm-5.4","other":"preserved"}`))
	request.Header.Set("Content-Type", "application/json")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatal("模型别名响应不一致")
	}
}

// 路径规则把非模型接口转发到另一个上游：剥离前缀后原样转发正文，不解析也不改写模型名。
func TestThroughForwardsPathRule(t *testing.T) {
	var gotPath, gotBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		gotPath, gotBody = r.URL.Path, string(body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer upstream.Close()
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	server := newServer(proxy.Through{Direct: &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil), NewID: testRequestCounter(),
		Rules: []routing.Rule{
			{Enabled: true, Prefix: "/gateway", PathPattern: "/upload/*", Target: upstream.URL},
			{Enabled: true, Prefix: "/gateway", ModelPattern: "alias", ModelRewrite: "actual", Target: upstream.URL},
		}, OnError: func(error) { t.Error("代理报告失败") }}})
	defer server.Close()
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/gateway/upload/blob", strings.NewReader("raw-bytes"))
	request.Header.Set("Content-Type", "application/octet-stream")
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		t.Fatalf("路径规则转发失败: %d", response.StatusCode)
	}
	if gotPath != "/upload/blob" {
		t.Fatalf("上游路径 = %q，期望剥离前缀后的 /upload/blob", gotPath)
	}
	if gotBody != "raw-bytes" {
		t.Fatalf("上游正文 = %q，路径规则不应改写正文", gotBody)
	}
}

// 模拟 SSEInspector 接入端：解压外层 zstd 后必须得到调用方原始字节。
func TestThroughTransportIsDecodedByReceiver(t *testing.T) {
	var received []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {

		decoder, err := zstd.NewReader(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		received, err = io.ReadAll(decoder)
		decoder.Close()
		if err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	rules := rootRules(target)
	rules[0].RequestCompression = "zstd"
	server := newServer(proxy.Through{Direct: &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil), NewID: testRequestCounter(), Rules: rules,
		OnError: func(error) { t.Error("代理报告失败") }}})
	defer server.Close()
	payload := bytes.Repeat([]byte(`{"model":"echo"}`), 2000)
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/responses", bytes.NewReader(payload))
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK || !bytes.Equal(received, payload) {
		t.Fatal("接收端还原的正文与原始请求不一致")
	}
}

// 带正文校验或禁止转换声明的请求不能压缩，否则上游校验会失败。
func TestThroughSkipsCompressionForSignedRequests(t *testing.T) {
	for _, signed := range []http.Header{
		{"Content-Md5": []string{"checksum"}},
		{"Cache-Control": []string{"no-transform"}},
		{"Authorization": []string{"AWS4-HMAC-SHA256 Credential=test"}},
	} {
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if string(body) != "signed-body" || r.Header.Get("Content-Encoding") != "" || r.Header.Get("X-SSEI-Transport-Encoding") != "" {
				t.Errorf("带校验的请求被改写: %q, %v", body, r.Header)
			}
			w.WriteHeader(http.StatusNoContent)
		}))
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DisableCompression = true
		direct := &proxy.Direct{AuthKeys: []string{testAccessKey, "AWS4-HMAC-SHA256 Credential=test"}, Transport: transport,
			OnError: func(error) { t.Error("代理报告失败") }}
		server := newServer(proxy.Through{Direct: direct})
		request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/messages", strings.NewReader("signed-body"))
		for name, values := range signed {
			for _, value := range values {
				request.Header.Set(name, value)
			}
		}
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		server.Close()
		transport.CloseIdleConnections()
		upstream.Close()
	}
}
