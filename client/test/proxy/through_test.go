package proxy_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"

	"sseinspector/client/src/proxy"
	"sseinspector/client/src/routing"
)

func TestThroughCompressesIdentityRequestBeforeSSEInspector(t *testing.T) {
	seen := make(chan struct{}, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if r.Header.Get("Content-Encoding") != "zstd" || r.Header.Get("X-SSEI-Transport-Encoding") != "zstd" ||
			r.Header.Get("X-SSEI-Client-Token") != "client-token" || r.Header.Get("Authorization") != "Bearer model" ||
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
	handler := proxy.Through{Target: target, Transport: transport, ClientToken: "client-token",
		CompressRequests: true, OnError: func(error) { t.Error("代理报告失败") }}
	server := httptest.NewServer(handler)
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
	server := httptest.NewServer(proxy.Through{Target: target, Transport: transport, ClientToken: "client-token",
		CompressRequests: true, OnError: func(error) { t.Error("代理报告失败") }})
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
	target, _ := url.Parse(upstream.URL)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	defer transport.CloseIdleConnections()
	server := httptest.NewServer(proxy.Through{Target: target, Transport: transport, ClientToken: "token",
		ModelAliases: []routing.ModelAliasRule{
			{Enabled: true, ModelPattern: "glm-*", ModelRewrite: "upstream-model"},
			{Enabled: true, ModelPattern: "*", ModelRewrite: "too-late"},
		}, OnError: func(error) { t.Error("代理报告失败") }})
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

// 模拟 SSEInspector 接入端：解压外层 zstd 后必须得到调用方原始字节。
func TestThroughTransportIsDecodedByReceiver(t *testing.T) {
	var received []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-SSEI-Transport-Encoding") != "zstd" {
			t.Error("缺少传输编码声明")
		}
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
	server := httptest.NewServer(proxy.Through{Target: target, Transport: transport, ClientToken: "token",
		CompressRequests: true, OnError: func(error) { t.Error("代理报告失败") }})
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
		target, _ := url.Parse(upstream.URL)
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.DisableCompression = true
		server := httptest.NewServer(proxy.Through{Target: target, Transport: transport, ClientToken: "token",
			CompressRequests: true, OnError: func(error) { t.Error("代理报告失败") }})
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
