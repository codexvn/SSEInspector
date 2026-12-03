package syncclient

import (
	"context"
	"errors"
	"fmt"

	"sseinspector/client/src/queue"
)

// ErrMissingSequence 表示服务端尚未确认当前事件，队列必须保留。
var ErrMissingSequence = errors.New("服务端尚未连续确认事件")

// SyncOnce 仅在服务端确认事务提交后清理事件；失败时保留本地数据。
func SyncOnce(ctx context.Context, q *queue.Queue, sender Sender) error {
	event, err := q.Next(ctx)
	if err != nil {
		return err
	}
	return syncEvent(ctx, q, sender, event)
}

func syncEvent(ctx context.Context, q *queue.Queue, sender Sender, event queue.Event) error {
	receipt, err := sender.Send(ctx, q.Epoch(), event)
	if err != nil {
		return err
	}
	if receipt.CommittedThrough < event.Sequence {
		return ErrMissingSequence
	}
	// 服务端的连续位置可能包含旧备份或其他先前到达的事件。当前请求只校验了
	// 本次上传事件的摘要，不能据此删除本地尚未逐一核验的后续事件。
	if err = q.Acknowledge(ctx, event.RequestID, event.Sequence); err != nil {
		return fmt.Errorf("保存服务端确认失败: %w", err)
	}
	return nil
}
