// Package metrics 记录客户端进程内可直接测量的 HTTP 阶段。
package metrics

import (
	"context"
	"crypto/tls"
	"io"
	"net/http/httptrace"
	"sync"
	"time"
)

// Snapshot 仅包含本进程单调时钟测得的耗时；缺失阶段用 nil 表示。
type Snapshot struct {
	StartedAt        time.Time      `json:"started_at"`
	Total            time.Duration  `json:"total_ns"`
	DNS              *time.Duration `json:"dns_ns,omitempty"`
	Connect          *time.Duration `json:"connect_ns,omitempty"`
	TLS              *time.Duration `json:"tls_ns,omitempty"`
	RequestSent      *time.Duration `json:"request_sent_ns,omitempty"`
	FirstByte        *time.Duration `json:"first_byte_ns,omitempty"`
	ConnectionReused *bool          `json:"connection_reused,omitempty"`
	RequestBytes     int64          `json:"request_bytes"`
	ResponseBytes    int64          `json:"response_bytes"`
}

// Recorder 的回调可以由 HTTP 传输层并发调用；字节数只统计读取的正文。
type Recorder struct {
	mu                                 sync.Mutex
	started                            time.Time
	ended                              time.Time
	dnsStart, tlsStart                 time.Time
	connectStarts                      map[string]time.Time
	dns, connect, tls, sent, firstByte *time.Duration
	reused                             *bool
	requestBytes, responseBytes        int64
}

// New 保存同时具有 UTC 展示值和单调时钟部分的本地起点。
func New() *Recorder {
	return &Recorder{started: time.Now(), connectStarts: make(map[string]time.Time)}
}

func duration(start, end time.Time) *time.Duration {
	if start.IsZero() {
		return nil
	}
	value := end.Sub(start)
	return &value
}

// 快照不应暴露 Recorder 内部持有的指针，避免调用方修改已记录的值。
func copyValue[T any](value *T) *T {
	if value == nil {
		return nil
	}
	result := *value
	return &result
}

// Context 安装连接回调；不推算其他机器的时间或模型内部耗时。
func (r *Recorder) Context(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, r.clientTrace(true))
}

// WebSocket 握手的首包和发送时间不代表消息轮次，故只采集连接阶段。
func (r *Recorder) WebSocketContext(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, r.clientTrace(false))
}

func (r *Recorder) clientTrace(httpRequest bool) *httptrace.ClientTrace {
	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) { r.mu.Lock(); defer r.mu.Unlock(); r.dnsStart = time.Now() },
		DNSDone: func(httptrace.DNSDoneInfo) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.dns = duration(r.dnsStart, time.Now())
		},
		ConnectStart: func(network, address string) {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.connectStarts[network+"\x00"+address] = time.Now()
		},
		ConnectDone: func(network, address string, err error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			key := network + "\x00" + address
			if err == nil {
				r.connect = duration(r.connectStarts[key], time.Now())
			}
			delete(r.connectStarts, key)
		},
		TLSHandshakeStart: func() { r.mu.Lock(); defer r.mu.Unlock(); r.tlsStart = time.Now() },
		TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if err == nil {
				r.tls = duration(r.tlsStart, time.Now())
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			r.mu.Lock()
			defer r.mu.Unlock()
			value := info.Reused
			r.reused = &value
		},
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			r.mu.Lock()
			defer r.mu.Unlock()
			if info.Err == nil {
				r.sent = duration(r.started, time.Now())
			}
		},
		GotFirstResponseByte: func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.firstByte == nil {
				r.firstByte = duration(r.started, time.Now())
			}
		},
	}
	if !httpRequest {
		trace.WroteRequest = nil
		trace.GotFirstResponseByte = nil
	}
	return trace
}

// WebSocket 连接复用由消息代理识别，单独标记以避免重复计算建连阶段。
func (r *Recorder) ReusedConnection() {
	r.mu.Lock()
	defer r.mu.Unlock()
	reused := true
	r.reused = &reused
}

// RequestWritten 与 FirstResponse 用于不经过 net/http Transport 的 WebSocket 消息。
func (r *Recorder) RequestWritten() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = duration(r.started, time.Now())
}

func (r *Recorder) FirstResponse() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.firstByte == nil {
		r.firstByte = duration(r.started, time.Now())
	}
}

type countingReader struct {
	reader io.Reader
	add    func(int)
}

func (r countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.add(n)
	return n, err
}

// RequestBody 和 ResponseBody 只包装读取；原始流仍由调用方关闭。
func (r *Recorder) RequestBody(reader io.Reader) io.Reader {
	return countingReader{reader, func(n int) { r.mu.Lock(); r.requestBytes += int64(n); r.mu.Unlock() }}
}

func (r *Recorder) ResponseBody(reader io.Reader) io.Reader {
	return countingReader{reader, func(n int) { r.mu.Lock(); r.responseBytes += int64(n); r.mu.Unlock() }}
}

// Finish 冻结总耗时；调用方应在响应发送结束或失败时调用。
func (r *Recorder) Finish() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ended.IsZero() {
		r.ended = time.Now()
	}
}

// Snapshot 返回当前快照；未结束时总耗时持续增长。
func (r *Recorder) Snapshot() Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	end := r.ended
	if end.IsZero() {
		end = time.Now()
	}
	return Snapshot{StartedAt: r.started.UTC(), Total: end.Sub(r.started), DNS: copyValue(r.dns), Connect: copyValue(r.connect),
		TLS: copyValue(r.tls), RequestSent: copyValue(r.sent), FirstByte: copyValue(r.firstByte), ConnectionReused: copyValue(r.reused),
		RequestBytes: r.requestBytes, ResponseBytes: r.responseBytes}
}
