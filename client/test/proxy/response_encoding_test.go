package proxy_test

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/proxy"
)

func testRequestCounter() func() (string, error) {
	var count atomic.Int64
	return func() (string, error) { return strconv.FormatInt(count.Add(1), 10), nil }
}

// 上游协商和客户端响应编码分别处理；没有 Accept-Encoding 与空头有不同语义。
func TestResponseEncodingNegotiation(t *testing.T) {
	for _, tc := range []struct {
		name, accept, want    string
		declared, passthrough bool
		status                int
	}{
		{"未声明时解压", "", "", false, false, 200},
		{"未声明时透传", "", "gzip", false, true, 200},
		{"空头只接受未压缩", "", "", true, true, 200},
		{"客户端接受 gzip", "gzip", "gzip", true, false, 200},
		{"客户端拒绝所有编码", "identity;q=0, *;q=0", "", true, false, 406},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(chan string, 1)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen <- r.Header.Get("Accept-Encoding")
				w.Header().Set("Content-Encoding", "gzip")
				writer := gzip.NewWriter(w)
				_, _ = writer.Write([]byte("content"))
				_ = writer.Close()
			}))
			defer upstream.Close()
			target, _ := url.Parse(upstream.URL)
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.DisableCompression = true
			defer transport.CloseIdleConnections()
			rules := rootRules(target)
			rules[0].ModelPattern = "test"
			rules[0].ResponseCompression, rules[0].ReturnCompressed = []string{"gzip", "br"}, tc.passthrough
			handler := proxy.Through{Direct: &proxy.Direct{AuthKeys: []string{testAccessKey}, Transport: transport, Recorder: capture.New(nil), NewID: testRequestCounter(), OnError: func(err error) { t.Error(err) }, Rules: rules}}
			server := newServer(handler)
			defer server.Close()
			request, _ := http.NewRequest(http.MethodPost, server.URL+"/v1/responses", strings.NewReader(`{"model":"test"}`))
			request.Header.Set("Content-Type", "application/json")
			if tc.declared {
				request.Header.Set("Accept-Encoding", tc.accept)
			}
			client := &http.Client{Transport: transport}
			response, err := client.Do(request)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if got := <-seen; got != "gzip, br" {
				t.Fatalf("上游协商错误: %q", got)
			}
			if response.StatusCode != tc.status || response.Header.Get("Content-Encoding") != tc.want {
				t.Fatalf("响应状态或编码错误: %d %q", response.StatusCode, response.Header.Get("Content-Encoding"))
			}
			if tc.status != 200 {
				return
			}
			var body io.Reader = response.Body
			if tc.want == "gzip" {
				decoder, err := gzip.NewReader(response.Body)
				if err != nil {
					t.Fatal(err)
				}
				defer decoder.Close()
				body = decoder
			}
			bytes, err := io.ReadAll(body)
			if err != nil || string(bytes) != "content" {
				t.Fatalf("响应正文错误: %q %v", bytes, err)
			}
		})
	}
}
