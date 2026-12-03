package syncclient

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"sseinspector/client/src/queue"
)

// Runner 在后台持续同步；停止时不丢弃尚未确认的事件。
type Runner struct {
	Queue  *queue.Queue
	Sender Sender
	Notify <-chan struct{}
	// RetryNow 供网络恢复或用户手动重试时唤醒，不应与新事件通知复用。
	RetryNow  <-chan struct{}
	OnError   func(error)
	RetryBase time.Duration
	// RetryMax 限制两次故障重试之间的间隔，不限制重试次数或持续时间。
	RetryMax time.Duration
}

const defaultRetryMax = 30 * time.Second

// RequestError 标识需要处理的请求；错误不携带请求正文或凭据。
type RequestError struct {
	RequestID string
	Err       error
}

func (e *RequestError) Error() string { return "同步请求失败: " + e.Err.Error() }
func (e *RequestError) Unwrap() error { return e.Err }

// Run 在可恢复故障时退避重试；认证、协议和数据冲突交由调用方修复。
func (r Runner) Run(ctx context.Context) error {
	if r.Queue == nil {
		return errors.New("同步队列未配置")
	}
	base := r.RetryBase
	if base <= 0 {
		base = 250 * time.Millisecond
	}
	maximum := r.RetryMax
	if maximum <= 0 {
		maximum = defaultRetryMax
	}
	if maximum < base {
		maximum = base
	}
	delay := base
	notify := r.Notify
	retryNow := r.RetryNow
	blocked := make(map[string]struct{})
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		event, err := r.Queue.NextExcluding(ctx, blocked)
		if err == nil {
			err = syncEvent(ctx, r.Queue, r.Sender, event)
		}
		if err == nil {
			delay = base
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, sql.ErrNoRows) {
			delay = base
			retry, waitErr := wait(ctx, &notify, &retryNow, time.Second)
			if waitErr != nil {
				return waitErr
			}
			if retry {
				clear(blocked)
			}
			continue
		}
		if r.OnError != nil {
			r.OnError(&RequestError{RequestID: event.RequestID, Err: err})
		}
		var status *HTTPError
		if errors.Is(err, ErrMissingSequence) || (errors.As(err, &status) && (status.Status == 400 || status.Status == 409 || status.Status == 422)) {
			blocked[event.RequestID] = struct{}{}
			delay = base
			continue
		}
		if errors.As(err, &status) && status.Status < 500 && status.Status != 408 && status.Status != 429 {
			return err
		}
		// 新事件不能绕过故障退避，否则持续写入会导致忙重试。
		var noWake <-chan struct{}
		retry, waitErr := wait(ctx, &noWake, &retryNow, delay)
		if waitErr != nil {
			return waitErr
		}
		if retry {
			clear(blocked)
			delay = base
			continue
		}
		// 控制单次等待，避免长期离线后恢复仍需等待数年；不限制重试次数。
		if delay <= maximum/2 {
			delay *= 2
		} else {
			delay = maximum
		}
	}
}

func wait(ctx context.Context, notify, retry *<-chan struct{}, delay time.Duration) (bool, error) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case _, open := <-*notify:
		if !open {
			*notify = nil
		}
		return false, nil
	case _, open := <-*retry:
		if !open {
			*retry = nil
			return false, nil
		}
		return true, nil
	case <-timer.C:
		return false, nil
	}
}
