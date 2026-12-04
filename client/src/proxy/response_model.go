package proxy

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// rewriteResponseModel 只替换已知协议位置的模型字段，保留其他字段的原始字节。
func rewriteResponseModel(body []byte, original string) []byte {
	for _, path := range [][]string{{"model"}, {"response", "model"}, {"message", "model"}} {
		body = rewriteModelPath(body, path, original)
	}
	return body
}

func rewriteModelPath(body []byte, path []string, original string) []byte {
	if !json.Valid(body) || len(path) == 0 {
		return body
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return body
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return body
		}
		key, ok := token.(string)
		if !ok {
			return body
		}
		start := int(decoder.InputOffset())
		for start < len(body) && (body[start] == ':' || body[start] == ' ' || body[start] == '\n' || body[start] == '\r' || body[start] == '\t') {
			start++
		}
		var value json.RawMessage
		if decoder.Decode(&value) != nil {
			return body
		}
		end := int(decoder.InputOffset())
		if key != path[0] {
			continue
		}
		var replacement []byte
		if len(path) == 1 {
			var model string
			if json.Unmarshal(value, &model) != nil {
				return body
			}
			replacement, _ = json.Marshal(original)
		} else {
			replacement = rewriteModelPath(value, path[1:], original)
		}
		if bytes.Equal(value, replacement) {
			return body
		}
		result := make([]byte, 0, len(body)-end+start+len(replacement))
		result = append(result, body[:start]...)
		result = append(result, replacement...)
		return append(result, body[end:]...)
	}
	return body
}

// restoreResponseModel 以流式方式解码、改写和重新编码；调用前的响应体仍可用于原始字节录制。
func restoreResponseModel(response *http.Response, original string) error {
	mediaType, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if mediaType != "application/json" && mediaType != "text/event-stream" {
		return nil
	}
	if strings.Contains(strings.ToLower(response.Header.Get("Cache-Control")), "no-transform") || response.StatusCode == http.StatusPartialContent {
		return errors.New("响应禁止转换")
	}
	encoding := strings.ToLower(strings.TrimSpace(response.Header.Get("Content-Encoding")))
	if encoding != "" && encoding != "identity" && encoding != "gzip" && encoding != "deflate" && encoding != "br" && encoding != "zstd" {
		return errors.New("响应编码不支持模型名称回填")
	}
	source := response.Body
	pipeReader, pipeWriter := io.Pipe()
	// 客户端提前断开时同时关闭上游，避免转换协程持续等待上游数据。
	response.Body = &responseModelBody{PipeReader: pipeReader, source: source}
	response.ContentLength = -1
	response.Header.Del("Content-Length")
	response.Header.Del("Content-MD5")
	response.Header.Del("Digest")
	response.Header.Del("Content-Digest")
	response.Header.Del("Repr-Digest")
	response.Header.Del("Signature")
	response.Header.Del("Signature-Input")
	response.Header.Del("ETag")
	go func() {
		defer source.Close()
		var input io.Reader = source
		var decoder io.Closer
		var err error
		switch encoding {
		case "gzip":
			var d *gzip.Reader
			d, err = gzip.NewReader(source)
			if err == nil {
				input, decoder = d, d
			}
		case "deflate":
			var d io.ReadCloser
			d, err = zlib.NewReader(source)
			if err == nil {
				input, decoder = d, d
			}
		case "zstd":
			var d *zstd.Decoder
			d, err = zstd.NewReader(source)
			if err == nil {
				input, decoder = d, d.IOReadCloser()
			}
		case "br":
			input = brotli.NewReader(source)
		}
		if err != nil {
			_ = pipeWriter.CloseWithError(err)
			return
		}
		if decoder != nil {
			defer decoder.Close()
		}
		var output io.Writer = pipeWriter
		var encoder io.WriteCloser
		switch encoding {
		case "gzip":
			encoder = gzip.NewWriter(pipeWriter)
		case "deflate":
			encoder = zlib.NewWriter(pipeWriter)
		case "br":
			encoder = brotli.NewWriter(pipeWriter)
		case "zstd":
			encoder, err = zstd.NewWriter(pipeWriter)
		}
		if err != nil {
			_ = pipeWriter.CloseWithError(err)
			return
		}
		if encoder != nil {
			output = encoder
		}
		if mediaType == "application/json" {
			var data []byte
			data, err = io.ReadAll(input)
			if err == nil {
				_, err = output.Write(rewriteResponseModel(data, original))
			}
		} else {
			reader := bufio.NewReader(input)
			var event [][]byte
			for {
				var line []byte
				line, err = reader.ReadBytes('\n')
				if len(line) > 0 {
					event = append(event, line)
				}
				// SSE 的多行 data 字段需先拼成一个事件，才能改写其中的 JSON。
				if bytes.Equal(line, []byte("\n")) || bytes.Equal(line, []byte("\r\n")) || err != nil {
					if len(event) > 0 {
						if _, writeErr := output.Write(rewriteSSEEvent(event, original)); writeErr != nil {
							err = writeErr
							break
						}
						event = nil
						if flusher, ok := encoder.(interface{ Flush() error }); ok {
							if flushErr := flusher.Flush(); flushErr != nil {
								err = flushErr
								break
							}
						}
					}
				}
				if err != nil {
					if errors.Is(err, io.EOF) {
						err = nil
					}
					break
				}
			}
		}
		if encoder != nil {
			if closeErr := encoder.Close(); err == nil {
				err = closeErr
			}
		}
		_ = pipeWriter.CloseWithError(err)
	}()
	return nil
}

// rewriteSSEEvent 仅在模型发生变化时重组 data 字段，其他事件保持字节不变。
func rewriteSSEEvent(lines [][]byte, original string) []byte {
	var data [][]byte
	for _, line := range lines {
		content := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if bytes.Equal(content, []byte("data")) {
			data = append(data, nil)
		} else if bytes.HasPrefix(content, []byte("data:")) {
			value := content[len("data:"):]
			if len(value) > 0 && value[0] == ' ' {
				value = value[1:]
			}
			data = append(data, value)
		}
	}
	joined := bytes.Join(data, []byte("\n"))
	rewritten := rewriteResponseModel(joined, original)
	if bytes.Equal(joined, rewritten) {
		return bytes.Join(lines, nil)
	}
	var result []byte
	written := false
	for _, line := range lines {
		content := bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if bytes.Equal(content, []byte("data")) || bytes.HasPrefix(content, []byte("data:")) {
			if !written {
				for _, value := range bytes.Split(rewritten, []byte("\n")) {
					result = append(result, []byte("data: ")...)
					result = append(result, value...)
					result = append(result, '\n')
				}
				written = true
			}
			continue
		}
		result = append(result, line...)
	}
	return result
}

type responseModelBody struct {
	*io.PipeReader
	source io.Closer
}

func (body *responseModelBody) Close() error {
	return errors.Join(body.PipeReader.Close(), body.source.Close())
}
