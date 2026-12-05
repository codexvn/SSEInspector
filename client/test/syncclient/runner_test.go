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
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sseinspector/client/src/queue"
	"sseinspector/client/src/syncclient"
	"sseinspector/client/src/transport"
	"sseinspector/client/src/vault"
)

// 空闲时按间隔发送心跳；心跳遇到临时故障时退避重试，且不阻塞随后到达的事件上报。
func TestRunnerHeartbeat(t *testing.T) {
	key, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(context.Background(), filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	var heartbeats, uploads atomic.Int32
	uploadsAllowed := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/client-sync/v1/heartbeat"):
			// 服务端在返回前读完正文，避免连接复用时把未读字节留给下一个请求。
			_, _ = io.Copy(io.Discard, r.Body)
			// 前两次心跳模拟服务端不可用，用于验证退避后仍能恢复。
			if heartbeats.Add(1) <= 2 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case strings.HasSuffix(r.URL.Path, "/client-sync/v1/events:batch"):
			// 心跳处于退避期间到达的事件必须立即上报，不能等待退避结束。
			select {
			case <-uploadsAllowed:
			default:
				t.Error("事件上报早于测试预期")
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
			_, _ = fmt.Fprintf(w, `{"receipts":[{"epoch":%q,"request_id":%q,"committed_through":%d}]}`, manifest.Epoch, manifest.RequestID, manifest.Sequence)
			// 完整读取 multipart 后才通知测试，避免测试过早取消正在发送的请求。
			uploads.Add(1)
		default:
			t.Errorf("意外的请求路径: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	notify := make(chan struct{}, 1)
	var reported atomic.Int32
	done := make(chan error, 1)
	go func() {
		done <- (syncclient.Runner{
			Queue: q, Sender: syncclient.Sender{Client: server.Client(), BaseURL: server.URL, Token: "test-token"},
			Notify: notify, RetryBase: time.Millisecond, RetryMax: 20 * time.Millisecond, Heartbeat: 5 * time.Millisecond,
			OnError: func(error) { reported.Add(1) },
		}).Run(ctx)
	}()
	// 等待心跳经历两次失败并成功恢复。
	deadline := time.After(5 * time.Second)
	for heartbeats.Load() < 3 {
		select {
		case <-deadline:
			t.Fatalf("心跳未按预期恢复，当前次数 %d", heartbeats.Load())
		case <-time.After(time.Millisecond):
		}
	}
	if reported.Load() < 2 {
		t.Fatalf("心跳故障未通过 OnError 报告，当前 %d", reported.Load())
	}
	// 在心跳下一次到期前投递事件，事件应先于心跳被处理。
	close(uploadsAllowed)
	if _, err = q.Append(ctx, "late-request", "request.started", "{}", nil); err != nil {
		t.Fatal(err)
	}
	if err = q.Finish(ctx, "late-request"); err != nil {
		t.Fatal(err)
	}
	notify <- struct{}{}
	for uploads.Load() == 0 {
		select {
		case <-deadline:
			t.Fatal("事件未在心跳退避期间上报")
		case <-time.After(time.Millisecond):
		}
	}
	cancel()
	if err = <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("同步循环异常退出: %v", err)
	}
}

// 用户手动重试时，卡住的发送应被取消，未确认的事件仍需重新发送并等待服务端确认。
func TestRetryInterruptsStalledUpload(t *testing.T) {
	key, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(context.Background(), filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if _, err = q.Append(context.Background(), "retry-test", "request.started", "{}", nil); err != nil {
		t.Fatal(err)
	}
	if err = q.Finish(context.Background(), "retry-test"); err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{})
	var attempts atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			_, _ = io.Copy(io.Discard, r.Body)
			close(started)
			<-r.Context().Done()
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
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = fmt.Fprintf(w, `{"receipts":[{"epoch":%q,"request_id":%q,"committed_through":%d}]}`, manifest.Epoch, manifest.RequestID, manifest.Sequence)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	retry := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- (syncclient.Runner{Queue: q, Sender: syncclient.Sender{Client: server.Client(), BaseURL: server.URL, Token: "test-token"}, RetryNow: retry}).Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("初次同步未开始")
	}
	retry <- struct{}{}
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
			t.Fatal("手动重试后事件未确认")
		case <-time.After(time.Millisecond):
		}
	}
	if attempts.Load() < 2 {
		t.Fatal("重试未重新发送事件")
	}
}

// 心跳持续失败期间到达的事件必须先于心跳被上报，不能等心跳恢复后才处理。
func TestRunnerHeartbeatFailureDoesNotDelayEvents(t *testing.T) {
	key, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(context.Background(), filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	var order []string
	var orderMu sync.Mutex
	record := func(step string) {
		orderMu.Lock()
		defer orderMu.Unlock()
		order = append(order, step)
	}
	snapshot := func() []string {
		orderMu.Lock()
		defer orderMu.Unlock()
		return append([]string(nil), order...)
	}
	uploadSeen := make(chan struct{})
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/client-sync/v1/heartbeat"):
			// 服务端在测试期间始终拒绝心跳，模拟接入端不可用但事件接口正常的分区故障。
			// 拒绝前仍读完正文，避免连接复用时把未读字节留给下一个请求。
			_, _ = io.Copy(io.Discard, r.Body)
			record("heartbeat")
			w.WriteHeader(http.StatusServiceUnavailable)
		case strings.HasSuffix(r.URL.Path, "/client-sync/v1/events:batch"):
			record("upload")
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
			_, _ = fmt.Fprintf(w, `{"receipts":[{"epoch":%q,"request_id":%q,"committed_through":%d}]}`, manifest.Epoch, manifest.RequestID, manifest.Sequence)
			close(uploadSeen)
		default:
			t.Errorf("意外的请求路径: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	notify := make(chan struct{}, 1)
	done := make(chan error, 1)
	go func() {
		done <- (syncclient.Runner{
			Queue: q, Sender: syncclient.Sender{Client: server.Client(), BaseURL: server.URL, Token: "test-token"},
			Notify: notify, RetryBase: time.Millisecond, RetryMax: time.Hour, Heartbeat: time.Millisecond,
		}).Run(ctx)
	}()
	// 等待心跳进入长时间退避，此时事件到达只能靠 notify 唤醒。
	deadline := time.After(5 * time.Second)
	for len(snapshot()) == 0 {
		select {
		case <-deadline:
			t.Fatal("心跳未发送")
		case <-time.After(time.Millisecond):
		}
	}
	if _, err = q.Append(ctx, "urgent", "request.started", "{}", nil); err != nil {
		t.Fatal(err)
	}
	if err = q.Finish(ctx, "urgent"); err != nil {
		t.Fatal(err)
	}
	notify <- struct{}{}
	select {
	case <-uploadSeen:
	case <-deadline:
		t.Fatalf("事件未在心跳故障期间上报，调用顺序: %v", snapshot())
	}
	cancel()
	if err = <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("同步循环异常退出: %v", err)
	}
}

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
