//go:build libsqlite3

package syncclient_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"sseinspector/client/src/queue"
	"sseinspector/client/src/syncclient"
	"sseinspector/client/src/transport"
	"sseinspector/client/src/vault"
)

// 临时故障恢复后确认事件；冲突只阻塞对应请求并保留其事件。
func TestRunnerRetryAndConflict(t *testing.T) {
	for _, permanent := range []bool{false, true} {
		t.Run(fmt.Sprintf("conflict=%v", permanent), func(t *testing.T) {
			key, err := vault.GenerateMaster()
			if err != nil {
				t.Fatal(err)
			}
			q, err := queue.Open(context.Background(), filepath.Join(t.TempDir(), "queue.db"), key, true)
			if err != nil {
				t.Fatal(err)
			}
			defer q.Close()
			if _, err = q.Append(context.Background(), "request", "request.started", "{}", nil); err != nil {
				t.Fatal(err)
			}
			if err = q.Finish(context.Background(), "request"); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					if permanent {
						w.WriteHeader(http.StatusConflict)
					} else {
						w.WriteHeader(http.StatusServiceUnavailable)
					}
					return
				}
				decoded, err := transport.NewDecoder(r.Body, transport.Zstd)
				if err != nil {
					t.Error(err)
					return
				}
				defer decoded.Close()
				r.Body = decoded
				parts, err := r.MultipartReader()
				if err != nil {
					t.Error(err)
					return
				}
				part, err := parts.NextPart()
				if err != nil {
					t.Error(err)
					return
				}
				var manifest struct {
					Epoch     string `json:"epoch"`
					RequestID string `json:"request_id"`
					Sequence  int64  `json:"sequence"`
				}
				if err = json.NewDecoder(part).Decode(&manifest); err != nil {
					t.Error(err)
					return
				}
				if _, err = io.Copy(io.Discard, r.Body); err != nil {
					t.Error(err)
					return
				}
				_, _ = fmt.Fprintf(w, `{"receipts":[{"epoch":%q,"request_id":%q,"committed_through":%d}]}`, manifest.Epoch, manifest.RequestID, manifest.Sequence)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			failures := make(chan error, 1)
			runner := syncclient.Runner{Queue: q, Sender: syncclient.Sender{Client: server.Client(), BaseURL: server.URL, Token: "test-token"}, RetryBase: time.Millisecond, OnError: func(err error) {
				select {
				case failures <- err:
				default:
				}
			}}
			done := make(chan error, 1)
			go func() { done <- runner.Run(ctx) }()
			if permanent {
				var status *syncclient.HTTPError
				if err = <-failures; !errors.As(err, &status) || status.Status != http.StatusConflict {
					t.Errorf("冲突应被报告: %v", err)
				}
				if _, err = q.Next(context.Background()); err != nil {
					t.Errorf("冲突后事件必须保留: %v", err)
				}
				cancel()
				if err = <-done; !errors.Is(err, context.Canceled) {
					t.Errorf("停止失败: %v", err)
				}
				return
			}
			for {
				_, err = q.Next(ctx)
				if errors.Is(err, sql.ErrNoRows) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				select {
				case <-ctx.Done():
					t.Fatal("重试未完成")
				case <-time.After(time.Millisecond):
				}
			}
			cancel()
			if err = <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("停止失败: %v", err)
			}
			if calls.Load() < 2 {
				t.Fatal("临时故障后没有重试")
			}
		})
	}
}

// 长期故障不限制重试次数，也不会把下一次尝试推迟到很久以后。
func TestRunnerBoundsRetryInterval(t *testing.T) {
	key, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(context.Background(), filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if _, err = q.Append(context.Background(), "request", "request.started", "{}", nil); err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	reached := make(chan struct{}, 1)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 10 {
			reached <- struct{}{}
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(context.Background())
	runner := syncclient.Runner{Queue: q, Sender: syncclient.Sender{Client: server.Client(), BaseURL: server.URL, Token: "test-token"}, RetryBase: 10 * time.Millisecond, RetryMax: 10 * time.Millisecond}
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx) }()
	// race 模式下 10 次 TLS 往返可能超过 2 秒；这里只验证间隔有上界，不验证精确耗时。
	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Error("故障重试间隔没有遵守配置")
	}
	cancel()
	if err = <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("停止失败: %v", err)
	}
	if _, err = q.Next(context.Background()); err != nil {
		t.Fatalf("未确认事件必须保留: %v", err)
	}
}

// 一个请求冲突时其他请求继续发送；修复后可重新触发冲突请求。
func TestRunnerIsolatesRequestConflicts(t *testing.T) {
	key, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(context.Background(), filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	for _, id := range []string{"bad", "good"} {
		if _, err = q.Append(context.Background(), id, "request.started", "{}", nil); err != nil {
			t.Fatal(err)
		}
		if err = q.Finish(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	var repaired atomic.Bool
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		decoded, err := transport.NewDecoder(r.Body, transport.Zstd)
		if err != nil {
			t.Error(err)
			return
		}
		defer decoded.Close()
		r.Body = decoded
		parts, err := r.MultipartReader()
		if err != nil {
			t.Error(err)
			return
		}
		part, err := parts.NextPart()
		if err != nil {
			t.Error(err)
			return
		}
		var manifest struct {
			Epoch     string `json:"epoch"`
			RequestID string `json:"request_id"`
			Sequence  int64  `json:"sequence"`
		}
		if err = json.NewDecoder(part).Decode(&manifest); err != nil {
			t.Error(err)
			return
		}
		if _, err = io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		if manifest.RequestID == "bad" && !repaired.Load() {
			w.WriteHeader(http.StatusConflict)
			return
		}
		_, _ = fmt.Fprintf(w, `{"receipts":[{"epoch":%q,"request_id":%q,"committed_through":%d}]}`, manifest.Epoch, manifest.RequestID, manifest.Sequence)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	notify := make(chan struct{}, 1)
	failures := make(chan error, 1)
	done := make(chan error, 1)
	runner := syncclient.Runner{Queue: q, Sender: syncclient.Sender{Client: server.Client(), BaseURL: server.URL, Token: "test-token"}, RetryNow: notify, OnError: func(err error) {
		select {
		case failures <- err:
		default:
		}
	}}
	go func() { done <- runner.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case err = <-failures:
		var requestError *syncclient.RequestError
		if !errors.As(err, &requestError) || requestError.RequestID != "bad" {
			t.Fatalf("冲突未关联到请求: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("没有报告冲突")
	}
	for {
		event, err := q.NextExcluding(ctx, map[string]struct{}{"bad": {}})
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil || event.RequestID != "good" {
			t.Fatalf("队列状态异常: %v", err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("其他请求未完成")
		case <-time.After(time.Millisecond):
		}
	}
	if event, err := q.Next(ctx); err != nil || event.RequestID != "bad" {
		t.Fatalf("冲突事件未保留: %+v, %v", event, err)
	}
	repaired.Store(true)
	notify <- struct{}{}
	for {
		_, err := q.Next(ctx)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-ctx.Done():
			t.Fatal("修复后未恢复同步")
		case <-time.After(time.Millisecond):
		}
	}
}
