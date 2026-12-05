package proxy

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// terminalWindow 保留解码流末尾的窗口，用于命中跨网络块的终止事件。
const terminalWindow = 8 * 1024

// sseTerminalMarkers 是各流协议的终止事件标记。命中任意一个表示响应已按协议结束，
// 不依赖 TCP 读取是否返回 EOF；调用方提前关闭连接时不会收到 EOF。
var sseTerminalMarkers = [][]byte{
	[]byte("event: response.completed"),
	[]byte("event: response.failed"),
	[]byte("event: response.incomplete"),
	[]byte(`"type":"response.completed"`),
	[]byte(`"type": "response.completed"`),
	[]byte(`"type":"response.failed"`),
	[]byte(`"type": "response.failed"`),
	[]byte(`"type":"response.incomplete"`),
	[]byte(`"type": "response.incomplete"`),
	[]byte("event: message_stop"),
	[]byte(`"type":"message_stop"`),
	[]byte(`"type": "message_stop"`),
	[]byte("event: error"),
	[]byte("data: [DONE]"),
	[]byte("data:[DONE]"),
}

// terminalWatcher 在旁路解码响应流并识别终止事件，供完整性判定使用。
// 只对 text/event-stream 生效；其他响应仍以正文是否读完为准。
type terminalWatcher struct {
	active bool

	writer *io.PipeWriter
	done   chan struct{}
	once   sync.Once

	mu     sync.Mutex
	window []byte
	found  bool
}

// newTerminalWatcher 为 SSE 响应创建监听器；编码不支持时返回未激活实例。
func newTerminalWatcher(contentType, contentEncoding string) *terminalWatcher {
	w := &terminalWatcher{}
	if !strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return w
	}
	codings := splitCodings(contentEncoding)
	if !decodeSupported(codings) {
		return w
	}
	w.active = true
	w.done = make(chan struct{})
	reader, writer := io.Pipe()
	w.writer = writer
	go w.run(reader, codings)
	return w
}

// splitCodings 按应用顺序列出内容编码，跳过 identity。
func splitCodings(value string) []string {
	var codings []string
	for _, part := range strings.Split(strings.ToLower(value), ",") {
		part = strings.TrimSpace(part)
		if part != "" && part != "identity" {
			codings = append(codings, part)
		}
	}
	return codings
}

func decodeSupported(codings []string) bool {
	for _, coding := range codings {
		switch coding {
		case "gzip", "x-gzip", "deflate", "br", "zstd":
		default:
			return false
		}
	}
	return true
}

// run 解码流并扫描终止标记；读取到管道关闭后结束。
func (w *terminalWatcher) run(reader io.Reader, codings []string) {
	defer close(w.done)
	// 解码协程中止时必须关闭读端，否则后续 Feed 的写入会永久阻塞代理主路径。
	defer func() {
		if closer, ok := reader.(io.Closer); ok {
			_ = closer.Close()
		}
	}()
	var input io.Reader = reader
	var closers []io.Closer
	var err error
	for i := len(codings) - 1; i >= 0 && err == nil; i-- {
		switch codings[i] {
		case "gzip", "x-gzip":
			var decoder *gzip.Reader
			decoder, err = gzip.NewReader(input)
			if err == nil {
				input = decoder
				closers = append(closers, decoder)
			}
		case "deflate":
			var decoder io.ReadCloser
			decoder, err = zlib.NewReader(input)
			if err == nil {
				input = decoder
				closers = append(closers, decoder)
			}
		case "br":
			input = brotli.NewReader(input)
		case "zstd":
			var decoder *zstd.Decoder
			decoder, err = zstd.NewReader(input)
			if err == nil {
				input = decoder
				closers = append(closers, decoder.IOReadCloser())
			}
		}
	}
	defer func() {
		for _, closer := range closers {
			_ = closer.Close()
		}
	}()
	if err != nil {
		// 解码初始化失败：由 defer 关闭读端，让后续写入立即返回。
		return
	}
	buffer := make([]byte, 32*1024)
	for {
		n, readErr := input.Read(buffer)
		if n > 0 {
			w.scan(buffer[:n])
		}
		if readErr != nil {
			return
		}
	}
}

// Feed 把上游原始字节送入解码管道；未激活时直接丢弃。
func (w *terminalWatcher) Feed(raw []byte) {
	if !w.active || len(raw) == 0 {
		return
	}
	_, _ = w.writer.Write(raw)
}

// Close 关闭写入端并等待解码协程排空，之后 Terminal 的结果是最终值。
func (w *terminalWatcher) Close() {
	if !w.active {
		return
	}
	w.once.Do(func() {
		_ = w.writer.Close()
		<-w.done
	})
}

// Active 表示该响应具备基于终止事件的完整性判定能力。
func (w *terminalWatcher) Active() bool { return w != nil && w.active }

// Terminal 表示已观察到协议终止事件。
func (w *terminalWatcher) Terminal() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.found
}

// scan 在末尾窗口内查找终止标记，窗口长度保证跨块标记仍可命中。
func (w *terminalWatcher) scan(chunk []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.found {
		return
	}
	trimmed := chunk
	if len(trimmed) > terminalWindow {
		trimmed = trimmed[len(trimmed)-terminalWindow:]
		w.window = nil
	}
	combined := make([]byte, 0, len(w.window)+len(trimmed))
	combined = append(combined, w.window...)
	combined = append(combined, trimmed...)
	if len(combined) > terminalWindow {
		combined = combined[len(combined)-terminalWindow:]
	}
	w.window = combined
	for _, marker := range sseTerminalMarkers {
		if bytes.Contains(w.window, marker) {
			w.found = true
			return
		}
	}
}

// incompleteReason 区分调用方提前断开与上游中断：前者由请求上下文取消标记。
func incompleteReason(req *http.Request) string {
	if req != nil && req.Context().Err() != nil {
		return "client_closed"
	}
	return "upstream_interrupted"
}

// bodyLengthComplete 对非 SSE 响应按声明长度判定正文是否读完；
// 最后一次读取可能返回数据而不返回 EOF，因此长度足够即可视为完整。
func bodyLengthComplete(response *http.Response, method string, read int64) bool {
	if response == nil {
		return false
	}
	if method == http.MethodHead || response.StatusCode == http.StatusNoContent ||
		response.StatusCode == http.StatusResetContent || response.StatusCode == http.StatusNotModified {
		return true
	}
	return response.ContentLength >= 0 && read >= response.ContentLength
}
