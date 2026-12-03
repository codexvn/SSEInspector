//go:build libsqlite3

package capture_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/vault"
)

// 事件先进入内存，结束录制后才以入队顺序落入加密队列。
func TestRecorderDrainsEventsInOrder(t *testing.T) {
	ctx := context.Background()
	key, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(ctx, filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	r := capture.New(q)
	data := []byte("first")
	if err = r.Record("request", "request.body_chunk", "{}", data); err != nil {
		t.Fatal(err)
	}
	data[0] = 'x'
	if err = r.Record("request", "response.body_chunk", "{}", []byte("second")); err != nil {
		t.Fatal(err)
	}
	if err = r.Finish("request"); err != nil {
		t.Fatal(err)
	}
	if err = r.Record("request", "response.body_chunk", "{}", nil); err == nil {
		t.Fatal("结束后不能追加")
	}
	r.CloseInput()
	if err = r.Run(ctx); err != nil {
		t.Fatal(err)
	}
	for i, expected := range []string{"first", "second"} {
		event, err := q.Next(ctx)
		if err != nil || event.Sequence != int64(i) || string(event.Payload) != expected {
			t.Fatalf("事件内容或顺序不正确: %+v, %v", event, err)
		}
		if err = q.Acknowledge(ctx, "request", event.Sequence); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = q.Next(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("所有事件应已确认: %v", err)
	}
	if err = r.Record("other", "request.started", "{}", nil); err == nil {
		t.Fatal("关闭后不能追加")
	}
}

// 上下文取消不得把尚未持久化的事件误报为成功。
func TestRecorderReportsPersistenceFailure(t *testing.T) {
	ctx := context.Background()
	key, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(ctx, filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	r := capture.New(q)
	if err = r.Record("request", "request.started", "not-json", nil); err == nil {
		t.Fatal("非法元数据应在入队前拒绝")
	}
	if err = r.Record("request", "request.started", "{}", nil); err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	failed := make(chan error, 1)
	r.OnError = func(err error) { failed <- err }
	r.RetryDelay = time.Hour
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- r.Run(runCtx) }()
	select {
	case err = <-failed:
		if err == nil {
			t.Fatal("应报告写入失败")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("没有报告写入失败")
	}
	cancel()
	if err = <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("取消应返回错误: %v", err)
	}
}
