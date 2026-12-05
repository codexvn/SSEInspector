//go:build libsqlite3

package service_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	_ "sseinspector/client/src/config"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/service"
	"sseinspector/client/src/syncclient"
	"sseinspector/client/src/vault"
)

// 服务停止时等待在途请求完成，并保留尚未同步的事件。
func TestServiceDrainsCaptureBeforeReturning(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "request" {
			t.Error("上游请求正文不一致")
		}
		close(entered)
		<-release
		_, _ = io.WriteString(w, "response")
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
	q, err := queue.Open(context.Background(), filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		// 本用例验证停止时的排空顺序，与中转压缩无关，因此使用直连规则让上游读到原始正文。
		done <- (service.Service{Listener: listener, Rules: rootRules(target), Queue: q, AuthKeys: []string{"test-key"},
			Sender:  syncclient.Sender{Client: &http.Client{}, BaseURL: "https://127.0.0.1:1", Token: "test"},
			OnError: func(error) {}}).Run(ctx)
	}()
	for _, invalid := range []struct{ host, origin, site string }{
		{"example.invalid:" + strconv.Itoa(listener.Addr().(*net.TCPAddr).Port), "", ""},
		{"", "https://example.invalid", ""},
		{"", "", "cross-site"},
	} {
		request, err := http.NewRequest(http.MethodGet, "http://"+listener.Addr().String()+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		if invalid.host != "" {
			request.Host = invalid.host
		}
		if invalid.origin != "" {
			request.Header.Set("Origin", invalid.origin)
		}
		if invalid.site != "" {
			request.Header.Set("Sec-Fetch-Site", invalid.site)
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != http.StatusForbidden {
			t.Fatal("跨站请求或非本地 Host 未被拒绝")
		}
	}
	responseDone := make(chan error, 1)
	go func() {
		request, err := http.NewRequest(http.MethodPost, "http://"+listener.Addr().String()+"/v1/messages", strings.NewReader("request"))
		if err != nil {
			responseDone <- err
			return
		}
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer test-key")
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			responseDone <- err
			return
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err == nil && string(body) != "response" {
			err = io.ErrUnexpectedEOF
		}
		responseDone <- err
	}()
	<-entered
	cancel()
	select {
	case err := <-done:
		close(release)
		t.Fatalf("在途请求尚未完成时服务已经退出: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if err = <-responseDone; err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	stats, err := q.Stats(context.Background())
	// 经 SSEInspector 的请求只录制链路指标，正文由 SSEInspector 服务端记录；指标事件在同步确认前必须保留在队列中。
	if err != nil || stats.Requests != 1 || stats.Events < 2 {
		t.Fatalf("未确认事件应保留在队列中: %+v, %v", stats, err)
	}
}
