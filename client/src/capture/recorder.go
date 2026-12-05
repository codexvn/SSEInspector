// Package capture 将业务流观察到的事件按顺序写入加密队列。
package capture

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"sseinspector/client/src/queue"
)

type item struct {
	requestID string
	kind      string
	metadata  string
	payload   []byte
	finish    bool
	hold      bool
	release   bool
	metrics   string
	compact   bool
}

// Recorder 的内存缓冲只表示等待写入，不代表已经持久化。
// Run 的所有者必须等待其返回，并向用户报告写入失败或未排空状态。
type Recorder struct {
	Queue      *queue.Queue
	Notify     chan<- struct{}
	OnError    func(error)
	RetryDelay time.Duration

	mu       sync.Mutex
	items    []item
	head     int
	requests map[string]bool
	held     map[string]bool
	closing  bool
	running  bool
	wake     chan struct{}
}

// New 创建一个录制器；数据库的关闭由调用方在 Run 返回后负责。
func New(q *queue.Queue) *Recorder {
	return &Recorder{Queue: q, requests: make(map[string]bool), held: make(map[string]bool), wake: make(chan struct{}, 1)}
}

// Record 异步接收一个事件，并取得载荷副本以避免调用方复用缓冲区。
func (r *Recorder) Record(requestID, kind, metadata string, payload []byte) error {
	return r.record(requestID, kind, metadata, payload, false)
}

// RecordHeld 原子暂缓首个事件的上报，直到下游处理方式确定。
func (r *Recorder) RecordHeld(requestID, kind, metadata string, payload []byte) error {
	return r.record(requestID, kind, metadata, payload, true)
}

func (r *Recorder) record(requestID, kind, metadata string, payload []byte, hold bool) error {
	if requestID == "" || kind == "" || !json.Valid([]byte(metadata)) || !strings.HasPrefix(strings.TrimSpace(metadata), "{") {
		return errors.New("录制事件格式无效")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing || r.requests[requestID] {
		return errors.New("录制器已关闭或请求已结束")
	}
	if _, exists := r.requests[requestID]; hold && exists {
		return errors.New("只能暂缓尚未开始的录制请求")
	}
	r.requests[requestID] = false
	if hold {
		r.held[requestID] = true
	}
	r.items = append(r.items, item{requestID: requestID, kind: kind, metadata: metadata, payload: append([]byte(nil), payload...), hold: hold})
	r.signal()
	return nil
}

// ReleaseHeld 按录制顺序恢复上报，确保请求正文不会早于暂缓状态被同步。
func (r *Recorder) ReleaseHeld(requestID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing || !r.held[requestID] {
		return errors.New("录制请求没有处于暂缓状态")
	}
	delete(r.held, requestID)
	r.items = append(r.items, item{requestID: requestID, release: true})
	r.signal()
	return nil
}

// CompleteHeldMetrics 按事件顺序结束暂缓请求，并将完整事件转换为指标事件。
func (r *Recorder) CompleteHeldMetrics(requestID, startMetadata, metricsMetadata string) error {
	for _, metadata := range []string{startMetadata, metricsMetadata} {
		if !json.Valid([]byte(metadata)) || !strings.HasPrefix(strings.TrimSpace(metadata), "{") {
			return errors.New("链路指标元数据无效")
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closing || !r.held[requestID] || r.requests[requestID] {
		return errors.New("录制请求没有处于可转换的暂缓状态")
	}
	delete(r.held, requestID)
	r.requests[requestID] = true
	r.items = append(r.items, item{requestID: requestID, metadata: startMetadata, metrics: metricsMetadata, compact: true})
	r.signal()
	return nil
}

// Finish 只在此前事件之后标记请求完成，之后不再接收该请求的新事件。
func (r *Recorder) Finish(requestID string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	finished, exists := r.requests[requestID]
	if r.closing || !exists || finished {
		return errors.New("录制请求不存在或已结束")
	}
	r.requests[requestID] = true
	r.items = append(r.items, item{requestID: requestID, finish: true})
	r.signal()
	return nil
}

// CloseInput 停止接收新事件；Run 会排空已经接收的事件后正常返回。
func (r *Recorder) CloseInput() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closing = true
	r.signal()
}

func (r *Recorder) signal() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Run 串行持久化事件。数据库异常时保留队首并持续重试，直到恢复或上下文取消。
func (r *Recorder) Run(ctx context.Context) error {
	if r.Queue == nil {
		return errors.New("录制队列未配置")
	}
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return errors.New("录制器已经运行")
	}
	r.running = true
	r.mu.Unlock()
	defer func() { r.mu.Lock(); r.running = false; r.mu.Unlock() }()
	delay := r.RetryDelay
	if delay <= 0 {
		delay = time.Second
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.mu.Lock()
		if r.head == len(r.items) {
			r.items = nil
			r.head = 0
			closing := r.closing
			r.mu.Unlock()
			if closing {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-r.wake:
				continue
			}
		}
		current := r.items[r.head]
		r.mu.Unlock()
		var err error
		if current.compact {
			err = r.Queue.CompleteHeldMetrics(ctx, current.requestID, current.metadata, current.metrics)
		} else if current.release {
			err = r.Queue.ReleaseHeld(ctx, current.requestID)
		} else if current.finish {
			err = r.Queue.Finish(ctx, current.requestID)
		} else if current.hold {
			_, err = r.Queue.AppendHeld(ctx, current.requestID, current.kind, current.metadata, current.payload)
		} else {
			_, err = r.Queue.Append(ctx, current.requestID, current.kind, current.metadata, current.payload)
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if r.OnError == nil {
				return fmt.Errorf("录制事件持久化失败: %w", err)
			}
			r.OnError(fmt.Errorf("录制事件持久化失败: %w", err))
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}
		r.mu.Lock()
		r.items[r.head] = item{}
		r.head++
		// 持续写入时也释放已处理的数组前缀，避免切片容量随运行时间增长。
		if r.head > 0 && r.head >= len(r.items)-r.head {
			r.items = append([]item(nil), r.items[r.head:]...)
			r.head = 0
		}
		r.mu.Unlock()
		if r.Notify != nil {
			select {
			case r.Notify <- struct{}{}:
			default:
			}
		}
	}
}
