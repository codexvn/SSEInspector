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
	RetryNow <-chan struct{}
	OnError  func(error)
	// OnState 接收不含凭据与请求内容的同步状态，供管理页面显示。
	OnState   func(state string, err error)
	RetryBase time.Duration
	Heartbeat time.Duration
	Now       func() time.Time
	// RetryMax 限制两次故障重试之间的间隔，不限制重试次数或持续时间。
	RetryMax time.Duration
}

const (
	defaultRetryMax  = 30 * time.Second
	defaultHeartbeat = 30 * time.Second
)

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
	heartbeat := r.Heartbeat
	if heartbeat <= 0 {
		heartbeat = defaultHeartbeat
	}
	now := r.Now
	if now == nil {
		now = time.Now
	}
	lastContact := now()
	notify := r.Notify
	retryNow := r.RetryNow
	blocked := make(map[string]struct{})
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// 事件优先：队列里有待发送事件时先上报，心跳只在队列为空时发送。
		event, err := r.Queue.NextExcluding(ctx, blocked)
		if err == nil {
			if r.OnState != nil {
				r.OnState("syncing", nil)
			}
			var retried bool
			retried, err = interruptible(ctx, &retryNow, func(attempt context.Context) error {
				return syncEvent(attempt, r.Queue, r.Sender, event)
			})
			if retried {
				clear(blocked)
				delay = base
				continue
			}
		}
		if err == nil {
			if r.OnState != nil {
				r.OnState("connected", nil)
			}
			lastContact = now()
			delay = base
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, sql.ErrNoRows) {
			delay = base
			// 队列为空时按固定间隔发送心跳，服务端据此判定客户端在线。
			// 心跳与事件上报共用故障退避：服务端不可达时不会在心跳路径上单独产生请求风暴。
			if now().Sub(lastContact) >= heartbeat {
				if r.OnState != nil {
					r.OnState("checking", nil)
				}
				retried, beatErr := interruptible(ctx, &retryNow, r.Sender.Heartbeat)
				if retried {
					clear(blocked)
					delay = base
					continue
				}
				if beatErr == nil {
					if r.OnState != nil {
						r.OnState("connected", nil)
					}
					lastContact = now()
					continue
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if r.OnError != nil {
					r.OnError(beatErr)
				}
				if r.OnState != nil {
					r.OnState("failed", beatErr)
				}
				var status *HTTPError
				if errors.As(beatErr, &status) && status.Status < 500 && status.Status != 408 && status.Status != 429 {
					return beatErr
				}
				// 退避期间仍监听新事件：事件到达时立即回到上报路径，心跳留到下一轮队列为空时再发。
				retry, waitErr := wait(ctx, &notify, &retryNow, delay)
				if waitErr != nil {
					return waitErr
				}
				if retry {
					delay = base
				} else if delay <= maximum/2 {
					delay *= 2
				} else {
					delay = maximum
				}
				continue
			}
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
		if r.OnState != nil {
			r.OnState("failed", err)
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

// interruptible 只在用户明确重试时取消当前尝试；未确认的事件保持在队列中。
func interruptible(ctx context.Context, retry *<-chan struct{}, operation func(context.Context) error) (bool, error) {
	attempt, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- operation(attempt) }()
	for {
		select {
		case err := <-done:
			return false, err
		case _, open := <-*retry:
			if !open {
				*retry = nil
				continue
			}
			cancel()
			<-done
			return true, nil
		case <-ctx.Done():
			cancel()
			<-done
			return false, ctx.Err()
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
