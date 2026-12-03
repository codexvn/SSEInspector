// Package transport 处理 C 与 SSEInspector 之间的传输封装。
package transport

import (
	"fmt"
	"io"

	"github.com/klauspost/compress/zstd"
)

// Encoding 独立于调用方的 Content-Encoding 和 Accept-Encoding。
type Encoding string

const (
	Identity Encoding = "identity"
	Zstd     Encoding = "zstd"
)

// Encoder 允许流式响应在需要时主动刷新，不关闭底层连接。
type Encoder interface {
	io.WriteCloser
	Flush() error
}

type identityWriter struct{ io.Writer }

func (w identityWriter) Close() error { return nil }
func (w identityWriter) Flush() error {
	if f, ok := w.Writer.(interface{ Flush() error }); ok {
		return f.Flush()
	}
	return nil
}

// NewEncoder 创建外层编码器；调用方仍拥有底层写入器。
func NewEncoder(w io.Writer, encoding Encoding) (Encoder, error) {
	switch encoding {
	case Identity:
		return identityWriter{w}, nil
	case Zstd:
		encoder, err := zstd.NewWriter(w)
		if err != nil {
			return nil, fmt.Errorf("初始化 zstd 编码器失败: %w", err)
		}
		return encoder, nil
	default:
		return nil, fmt.Errorf("不支持的传输编码: %q", encoding)
	}
}

// NewDecoder 返回流式解码器，解码器关闭时不关闭底层读取器。
func NewDecoder(r io.Reader, encoding Encoding) (io.ReadCloser, error) {
	switch encoding {
	case Identity:
		return io.NopCloser(r), nil
	case Zstd:
		// 使用格式允许的最大窗口，避免将库默认窗口误当作正文大小限制。
		const maxWindow = (1 << 41) + 7*(1<<38)
		decoder, err := zstd.NewReader(r, zstd.WithDecoderMaxMemory(1<<63), zstd.WithDecoderMaxWindow(maxWindow))
		if err != nil {
			return nil, fmt.Errorf("初始化 zstd 解码器失败: %w", err)
		}
		return decoder.IOReadCloser(), nil
	default:
		return nil, fmt.Errorf("不支持的传输编码: %q", encoding)
	}
}
