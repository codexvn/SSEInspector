//go:build libsqlite3

package queue_test

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"sseinspector/client/src/queue"
	"sseinspector/client/src/vault"
)

func mustMaster(t *testing.T) []byte {
	t.Helper()
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	return master
}

// 未确认下游时先持久化但不能发送；确认失败或进程重启后保留完整记录。
func TestHeldRequestsDoNotBlockOtherRequestsAndRecover(t *testing.T) {
	ctx := context.Background()
	key := mustMaster(t)
	path := filepath.Join(t.TempDir(), "queue.db")
	q, err := queue.Open(ctx, path, key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if q != nil {
			_ = q.Close()
		}
	}()
	if _, err = q.AppendHeld(ctx, "held", "request.started", `{}`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = q.Append(ctx, "held", "request.body_chunk", `{}`, []byte("body")); err != nil {
		t.Fatal(err)
	}
	if _, err = q.Append(ctx, "other", "request.started", `{}`, nil); err != nil {
		t.Fatal(err)
	}
	if got, err := q.Next(ctx); err != nil || got.RequestID != "other" {
		t.Fatalf("暂缓请求不应阻塞其他请求: %+v %v", got, err)
	}
	if _, err = q.NextExcluding(ctx, map[string]struct{}{"other": {}}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("暂缓事件不能提前发送: %v", err)
	}
	if err = q.ReleaseHeld(ctx, "held"); err != nil {
		t.Fatal(err)
	}
	if got, err := q.Next(ctx); err != nil || got.RequestID != "held" || got.Sequence != 0 {
		t.Fatalf("恢复后应从首个事件发送: %+v %v", got, err)
	}
	if _, err = q.AppendHeld(ctx, "restart", "request.started", `{}`, nil); err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = queue.Open(ctx, path, key, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = q.RecoverUnfinished(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := q.NextExcluding(ctx, map[string]struct{}{"held": {}, "other": {}})
	if err != nil || got.RequestID != "restart" || got.Sequence != 0 {
		t.Fatalf("重启后暂缓事件应恢复上报: %+v %v", got, err)
	}
}

// 已确认由下游保存完整记录后，队列只发送链路指标；转换失败必须保留原始正文。
func TestCompleteHeldMetricsIsAtomic(t *testing.T) {
	ctx := context.Background()
	q, err := queue.Open(ctx, filepath.Join(t.TempDir(), "queue.db"), mustMaster(t), true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if _, err = q.AppendHeld(ctx, "request", "request.started", `{}`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = q.Append(ctx, "request", "request.body_chunk", `{}`, []byte("original")); err != nil {
		t.Fatal(err)
	}
	if err = q.CompleteHeldMetrics(ctx, "request", `not-json`, `{}`); err == nil {
		t.Fatal("无效元数据不能转换请求")
	}
	if _, err = q.Next(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("转换失败后暂缓状态必须保留")
	}
	start := `{"mode":"chain_metrics","trace_id":"0123456789abcdef0123456789abcdef","hop":0}`
	if err = q.CompleteHeldMetrics(ctx, "request", start, `{"total_ns":123}`); err != nil {
		t.Fatal(err)
	}
	for i, kind := range []string{"request.started", "metrics.completed"} {
		event, nextErr := q.Next(ctx)
		if nextErr != nil || event.Kind != kind || event.Sequence != int64(i) || len(event.Payload) != 0 {
			t.Fatalf("转换后的指标事件不正确: %+v %v", event, nextErr)
		}
		if err = q.Acknowledge(ctx, "request", event.Sequence); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = q.Next(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("原始正文不应发送: %v", err)
	}
}

func TestEncryptedQueueRecoveryAndAcknowledgement(t *testing.T) {
	ctx := context.Background()
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	key, err := vault.QueueKey(master)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "queue.db")
	q, err := queue.Open(ctx, path, key, true)
	if err != nil {
		t.Fatal(err)
	}
	epoch := q.Epoch()
	if epoch == "" {
		t.Fatal("队列世代不能为空")
	}
	first, err := q.Append(ctx, "request", "request.body_chunk", "{}", []byte("sensitive-test-content"))
	if err != nil || first.Sequence != 0 {
		t.Fatalf("写入第一个事件失败: %v", err)
	}
	second, err := q.Append(ctx, "request", "response.body_chunk", "{}", []byte("response"))
	if err != nil || second.Sequence != 1 {
		t.Fatalf("写入第二个事件失败: %v", err)
	}
	if err = q.Acknowledge(ctx, "request", 2); err == nil {
		t.Fatal("超出已持久化序号的确认应被拒绝")
	}
	if err = q.Acknowledge(ctx, "request", 1); err == nil {
		t.Fatal("不能跳过尚未验证的事件")
	}
	if got, err := q.Next(ctx); err != nil || got.EventID != first.EventID {
		t.Fatalf("非法确认后事件必须保留: %v", err)
	}
	for _, file := range []string{path, path + "-wal"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(data, []byte("sensitive-test-content")) {
			t.Fatalf("数据库文件包含正文: %s", filepath.Base(file))
		}
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	wrong, _ := vault.GenerateMaster()
	if wrongQueue, err := queue.Open(ctx, path, wrong, false); err == nil {
		wrongQueue.Close()
		t.Fatal("错误密钥不应打开队列")
	}
	q, err = queue.Open(ctx, path, key, false)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if q.Epoch() != epoch {
		t.Fatal("重启后队列世代发生变化")
	}
	got, err := q.Next(ctx)
	if err != nil || got.EventID != first.EventID || !bytes.Equal(got.Payload, first.Payload) {
		t.Fatalf("重启后未恢复待同步事件: %v", err)
	}
	if err = q.Finish(ctx, "request"); err != nil {
		t.Fatal(err)
	}
	if err = q.Acknowledge(ctx, "request", 0); err != nil {
		t.Fatal(err)
	}
	got, err = q.Next(ctx)
	if err != nil || got.EventID != second.EventID {
		t.Fatalf("确认后事件顺序不正确: %v", err)
	}
	if err = q.Acknowledge(ctx, "request", 1); err != nil {
		t.Fatal(err)
	}
	if _, err = q.Next(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("确认后队列应为空: %v", err)
	}
	if _, err = q.Append(ctx, "request", "request.started", "{}", nil); err == nil {
		t.Fatal("不能在同一队列世代中重复使用已完成的请求标识")
	}
	if empty, err := q.Append(ctx, "empty-request", "request.started", "{}", nil); err != nil || len(empty.Payload) != 0 {
		t.Fatalf("没有正文的事件应当可以持久化: %v", err)
	}
}

// 进程异常退出后，恢复流程必须保留请求，并为完整和不完整生命周期补写终态。
func TestQueueRecoversUnfinishedRequestsAfterRestart(t *testing.T) {
	ctx := context.Background()
	key, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "queue.db")
	q, err := queue.Open(ctx, path, key, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"partial", "complete"} {
		if _, err = q.Append(ctx, id, "request.started", `{}`, nil); err != nil {
			t.Fatal(err)
		}
		if _, err = q.Append(ctx, id, "request.body_completed", `{}`, nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = q.Append(ctx, "complete", "response.started", `{}`, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = q.Append(ctx, "complete", "response.completed", `{}`, nil); err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	q, err = queue.Open(ctx, path, key, false)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	count, err := q.RecoverUnfinished(ctx)
	if err != nil || count != 2 {
		t.Fatalf("恢复请求数量不正确: %d, %v", count, err)
	}
	if count, err = q.RecoverUnfinished(ctx); err != nil || count != 0 {
		t.Fatalf("重复恢复不得追加事件: %d, %v", count, err)
	}
	kinds := make(map[string]map[string]bool)
	for {
		event, nextErr := q.Next(ctx)
		if errors.Is(nextErr, sql.ErrNoRows) {
			break
		}
		if nextErr != nil {
			t.Fatal(nextErr)
		}
		if kinds[event.RequestID] == nil {
			kinds[event.RequestID] = make(map[string]bool)
		}
		kinds[event.RequestID][event.Kind] = true
		if err = q.Acknowledge(ctx, event.RequestID, event.Sequence); err != nil {
			t.Fatal(err)
		}
	}
	if !kinds["partial"]["capture.incomplete"] || !kinds["partial"]["metrics.completed"] {
		t.Fatal("未完成请求缺少明确的不完整终态")
	}
	if kinds["complete"]["capture.incomplete"] || !kinds["complete"]["metrics.completed"] {
		t.Fatal("已完成响应只能补写指标，不能标记不完整")
	}
}

// 前一个连接关闭后立即重开，WAL 必须已合并，事件不能丢失。
func TestQueueReopenAfterClosePreservesEvents(t *testing.T) {
	ctx := context.Background()
	key, err := vault.QueueKey(mustMaster(t))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "queue.db")
	q, err := queue.Open(ctx, path, key, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = q.Append(ctx, "request", "request.started", `{}`, []byte("payload")); err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	// Close 返回后目录应可立即清理；这里通过再次独占打开来验证句柄已释放。
	reopened, err := queue.Open(ctx, path, key, false)
	if err != nil {
		t.Fatalf("关闭后重开队列失败: %v", err)
	}
	defer reopened.Close()
	event, err := reopened.Next(ctx)
	if err != nil || string(event.Payload) != "payload" {
		t.Fatalf("重开后事件丢失: %v", err)
	}
}

// 多个请求交错写入时，应按实际入队顺序发送并保留各自序号。
func TestQueueSchedulesByInsertionOrder(t *testing.T) {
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
	for _, id := range []string{"z", "a", "z"} {
		if _, err = q.Append(ctx, id, "request.body_chunk", "{}", nil); err != nil {
			t.Fatal(err)
		}
	}
	for _, expected := range []struct {
		id       string
		sequence int64
	}{{"z", 0}, {"a", 0}, {"z", 1}} {
		event, err := q.Next(ctx)
		if err != nil || event.RequestID != expected.id || event.Sequence != expected.sequence {
			t.Fatalf("事件顺序不正确: %+v, %v", event, err)
		}
		if err = q.Acknowledge(ctx, event.RequestID, event.Sequence); err != nil {
			t.Fatal(err)
		}
	}
}

// 概况随确认变化，但未结束请求在清空事件后仍应计入请求数。
func TestQueueStatsReflectPendingData(t *testing.T) {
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
	for _, id := range []string{"first", "second"} {
		if _, err = q.Append(ctx, id, "request.body_chunk", "{}", []byte("hello")); err != nil {
			t.Fatal(err)
		}
	}
	stats, err := q.Stats(ctx)
	if err != nil || stats != (queue.Stats{Requests: 2, Events: 2, PayloadBytes: 10}) {
		t.Fatalf("待同步统计不正确: %+v, %v", stats, err)
	}
	if err = q.Finish(ctx, "first"); err != nil {
		t.Fatal(err)
	}
	if err = q.Acknowledge(ctx, "first", 0); err != nil {
		t.Fatal(err)
	}
	if err = q.Acknowledge(ctx, "second", 0); err != nil {
		t.Fatal(err)
	}
	stats, err = q.Stats(ctx)
	if err != nil || stats != (queue.Stats{Requests: 1}) {
		t.Fatalf("确认后未完成请求的统计不正确: %+v, %v", stats, err)
	}
	if err = q.Finish(ctx, "second"); err != nil {
		t.Fatal(err)
	}
	stats, err = q.Stats(ctx)
	if err != nil || stats != (queue.Stats{}) {
		t.Fatalf("完成后队列应为空: %+v, %v", stats, err)
	}
}
