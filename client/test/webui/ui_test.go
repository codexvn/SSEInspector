package webui_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sseinspector/client/src/queue"
	"sseinspector/client/src/webui"
)

// 管理页面只返回非敏感状态，并允许显式唤醒同步。
func TestHandlerServesStatusAndRetry(t *testing.T) {
	retried := false
	handler := webui.Handler{
		Load: func(context.Context) (webui.Snapshot, error) {
			return webui.Snapshot{Mode: "direct_report", Target: "http://127.0.0.1:8000", SyncURL: "https://ssei.invalid", Queue: queue.Stats{Requests: 2, Events: 3, PayloadBytes: 4}}, nil
		},
		Retry: func() error { retried = true; return nil },
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	page, err := http.Get(server.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(page.Body)
	page.Body.Close()
	if err != nil || !strings.Contains(string(body), "本机代理状态") || strings.Contains(string(body), "token") {
		t.Fatal("管理页面内容无效")
	}
	status, err := http.Get(server.URL + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(status.Body)
	status.Body.Close()
	if err != nil || !strings.Contains(string(data), `"Requests":2`) || !strings.Contains(string(data), `"PayloadBytes":4`) {
		t.Fatal("队列状态内容无效")
	}
	request, _ := http.NewRequest(http.MethodPost, server.URL+"/api/retry", nil)
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNoContent || !retried {
		t.Fatal("同步重试未触发")
	}
}
