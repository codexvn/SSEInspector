package proxy

import (
	"bytes"
	"compress/gzip"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
)

func zstdBytes(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer, err := zstd.NewWriter(&buf)
	if err != nil {
		t.Fatalf("zstd writer: %v", err)
	}
	if _, err = writer.Write(payload); err != nil {
		t.Fatalf("zstd write: %v", err)
	}
	if err = writer.Close(); err != nil {
		t.Fatalf("zstd close: %v", err)
	}
	return buf.Bytes()
}

func gzipBytes(t *testing.T, payload []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := gzip.NewWriter(&buf)
	if _, err := writer.Write(payload); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func feedChunks(w *terminalWatcher, data []byte, size int) {
	for start := 0; start < len(data); start += size {
		end := start + size
		if end > len(data) {
			end = len(data)
		}
		w.Feed(data[start:end])
	}
}

// 终止事件即使被压缩、拆成多个网络块，也必须在 Close 后判定为完整。
func TestTerminalWatcherFindsCompressedTerminalEvent(t *testing.T) {
	stream := []byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n" +
		"event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{}}\n\n")
	cases := []struct {
		name     string
		encoding string
		body     []byte
	}{
		{name: "zstd", encoding: "zstd", body: zstdBytes(t, stream)},
		{name: "gzip", encoding: "gzip", body: gzipBytes(t, stream)},
		{name: "identity", encoding: "", body: stream},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			watcher := newTerminalWatcher("text/event-stream; charset=utf-8", tc.encoding)
			if !watcher.Active() {
				t.Fatalf("watcher should be active for %q", tc.encoding)
			}
			feedChunks(watcher, tc.body, 3)
			watcher.Close()
			if !watcher.Terminal() {
				t.Fatal("terminal event was not detected across chunk boundaries")
			}
		})
	}
}

// 没有终止事件时必须判为未完成，不能因为管道关闭而误判。
func TestTerminalWatcherWithoutTerminalEvent(t *testing.T) {
	stream := []byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"partial\"}\n\n")
	watcher := newTerminalWatcher("text/event-stream", "zstd")
	feedChunks(watcher, zstdBytes(t, stream), 5)
	watcher.Close()
	if watcher.Terminal() {
		t.Fatal("stream without terminal event must not be reported complete")
	}
}

// 非 SSE 响应不具备终止事件语义，监听器保持未激活。
func TestTerminalWatcherInactiveForJSON(t *testing.T) {
	watcher := newTerminalWatcher("application/json", "zstd")
	if watcher.Active() {
		t.Fatal("JSON responses must use length based completeness")
	}
	watcher.Feed([]byte("anything"))
	watcher.Close()
	if watcher.Terminal() {
		t.Fatal("inactive watcher must not report terminal")
	}
}

// 未激活实例与空指针的查询必须安全。
func TestTerminalWatcherZeroValueIsSafe(t *testing.T) {
	var watcher *terminalWatcher
	if watcher.Active() || watcher.Terminal() {
		t.Fatal("nil watcher must be inactive and non terminal")
	}
	watcher = &terminalWatcher{}
	watcher.Feed([]byte("data"))
	watcher.Close()
	if watcher.Active() || watcher.Terminal() {
		t.Fatal("zero value watcher must stay inactive")
	}
}

// 解码失败时必须立刻解除写入阻塞，且保守判为未完成。
func TestTerminalWatcherCorruptStreamDoesNotBlock(t *testing.T) {
	watcher := newTerminalWatcher("text/event-stream", "zstd")
	finished := make(chan struct{})
	go func() {
		watcher.Feed([]byte{0x00, 0x01, 0x02, 0x03})
		watcher.Feed(make([]byte, 4096))
		watcher.Close()
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(3 * time.Second):
		t.Fatal("解码失败后 Feed 仍阻塞")
	}
	if watcher.Terminal() {
		t.Fatal("损坏的流不能判定为完整")
	}
}

// 超过窗口长度的长流仍能在末尾识别终止事件。
func TestTerminalWatcherLongStreamKeepsTail(t *testing.T) {
	var stream bytes.Buffer
	for i := 0; i < 2000; i++ {
		stream.WriteString("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"x\"}\n\n")
	}
	stream.WriteString("event: response.completed\ndata: {\"type\":\"response.completed\"}\n\n")
	watcher := newTerminalWatcher("text/event-stream", "zstd")
	feedChunks(watcher, zstdBytes(t, stream.Bytes()), 1024)
	watcher.Close()
	if !watcher.Terminal() {
		t.Fatal("长流末尾的终止事件未被识别")
	}
}
