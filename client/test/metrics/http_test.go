package metrics_test

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"sseinspector/client/src/metrics"
)

// 验证连接复用和响应正文计数，避免将未发生的连接阶段报告为零。
func TestHTTPMetricsWithConnectionReuse(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		_, _ = w.Write([]byte("response"))
	}))
	defer server.Close()
	client := server.Client()
	for i := 0; i < 2; i++ {
		m := metrics.New()
		req, err := http.NewRequest(http.MethodPost, server.URL, m.RequestBody(bytes.NewBufferString("request")))
		if err != nil {
			t.Fatal(err)
		}
		req = req.WithContext(m.Context(req.Context()))
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(m.ResponseBody(resp.Body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		m.Finish()
		got := m.Snapshot()
		if string(body) != "response" || got.RequestBytes != 7 || got.ResponseBytes != 8 || got.RequestSent == nil || got.FirstByte == nil || got.Total < 0 {
			t.Fatalf("请求指标不正确: %+v", got)
		}
		if got.ConnectionReused == nil || *got.ConnectionReused != (i == 1) {
			t.Fatalf("连接复用状态不正确: %+v", got)
		}
		if i == 0 && (got.Connect == nil || got.TLS == nil) {
			t.Fatalf("新连接缺少连接指标: %+v", got)
		}
		if i == 1 && (got.Connect != nil || got.TLS != nil) {
			t.Fatalf("复用连接不应报告新连接耗时: %+v", got)
		}
		firstByte := *got.FirstByte
		*got.FirstByte = -1
		*got.ConnectionReused = !*got.ConnectionReused
		fresh := m.Snapshot()
		if *fresh.FirstByte != firstByte || *fresh.ConnectionReused != (i == 1) {
			t.Fatal("修改快照不应改变记录器中的指标")
		}
	}
}
