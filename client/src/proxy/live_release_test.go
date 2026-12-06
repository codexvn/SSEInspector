//go:build libsqlite3

package proxy

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/chain"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
)

// startRecorder 创建队列并启动录制器，返回队列与清理函数。
func startRecorder(t *testing.T, ctx context.Context) (*queue.Queue, *capture.Recorder) {
	t.Helper()
	q, err := queue.Open(ctx, filepath.Join(t.TempDir(), "queue.db"), make([]byte, 32), true)
	if err != nil {
		t.Fatalf("打开队列失败: %v", err)
	}
	r := capture.New(q)
	r.Notify = make(chan struct{}, 1)
	r.OnError = func(error) {}
	done := make(chan struct{})
	go func() { _ = r.Run(ctx); close(done) }()
	t.Cleanup(func() {
		r.CloseInput()
		<-done
		_ = q.Close()
	})
	return q, r
}

// readWithin 在超时前读取一条已释放的事件。
func readWithin(t *testing.T, ctx context.Context, q *queue.Queue, timeout time.Duration) (queue.Event, bool) {
	t.Helper()
	readCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		event, err := q.Next(readCtx)
		if err == nil {
			return event, true
		}
		if errors.Is(err, sql.ErrNoRows) {
			// 队列暂时为空：短暂等待后重试，直到超时。
			select {
			case <-readCtx.Done():
				return queue.Event{}, false
			case <-time.After(10 * time.Millisecond):
			}
			continue
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return queue.Event{}, false
		}
		t.Fatalf("读取队列失败: %v", err)
	}
}

// TestDirectReleasesLiveUpload 验证直连请求在响应头到达后立即恢复上报，
// 服务端因此能在响应结束前收到事件；声明负责记录的相邻节点仍保持暂缓。
func TestDirectReleasesLiveUpload(t *testing.T) {
	cases := []struct {
		name      string
		linked    bool
		wantEarly bool
	}{
		{name: "直连", linked: false, wantEarly: true},
		{name: "相邻节点记录", linked: true, wantEarly: false},
	}
	for _, item := range cases {
		t.Run(item.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			q, recorder := startRecorder(t, ctx)
			gate := make(chan struct{})
			var gateOnce sync.Once
			releaseUpstream := func() { gateOnce.Do(func() { close(gate) }) }
			defer releaseUpstream()
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if item.linked {
					w.Header().Set(chain.VersionHeader, chain.Version)
					w.Header().Set(chain.NodeHeader, chain.ServerNode)
				}
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "data: first\n\n")
				w.(http.Flusher).Flush()
				<-gate
				_, _ = io.WriteString(w, "data: done\n\n")
				w.(http.Flusher).Flush()
			}))
			defer upstream.Close()
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.DisableCompression = true
			direct := Direct{Transport: transport, Recorder: recorder, AuthKeys: []string{"test-key"},
				Rules: []routing.Rule{{Enabled: true, Prefix: "/", Target: upstream.URL}},
				NewID: func() (string, error) { return "live-" + item.name, nil }, OnError: func(error) {}}
			server := httptest.NewServer(direct)
			defer server.Close()
			request, err := http.NewRequestWithContext(ctx, http.MethodGet, server.URL+"/stream", nil)
			if err != nil {
				t.Fatalf("构造请求失败: %v", err)
			}
			request.Header.Set("Authorization", "Bearer test-key")
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatalf("请求失败: %v", err)
			}
			_, visible := readWithin(t, ctx, q, 2*time.Second)
			if visible != item.wantEarly {
				t.Fatalf("响应未结束时事件可见性=%v，期望 %v", visible, item.wantEarly)
			}
			releaseUpstream()
			if _, err = io.Copy(io.Discard, response.Body); err != nil {
				t.Fatalf("读取响应失败: %v", err)
			}
			response.Body.Close()
			if !item.wantEarly {
				if _, ok := readWithin(t, ctx, q, 2*time.Second); !ok {
					t.Fatal("终态后链路指标事件应可上报")
				}
			}
		})
	}
}
