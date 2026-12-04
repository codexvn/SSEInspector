package proxy

import (
	"compress/gzip"
	"compress/zlib"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

// responseTransformAllowed 与服务端保持一致，条件请求和范围请求不得变更表示。
func responseTransformAllowed(request *http.Request) bool {
	for _, name := range []string{"Range", "If-Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since"} {
		if _, exists := request.Header[http.CanonicalHeaderKey(name)]; exists {
			return false
		}
	}
	return !hasNoTransform(request.Header.Get("Cache-Control"))
}

func hasNoTransform(value string) bool {
	for _, part := range strings.Split(value, ",") {
		if strings.EqualFold(strings.TrimSpace(part), "no-transform") {
			return true
		}
	}
	return false
}

func encodingWeights(header string) map[string]float64 {
	weights := make(map[string]float64)
	for _, part := range strings.Split(header, ",") {
		parameters := strings.Split(strings.ToLower(strings.TrimSpace(part)), ";")
		if parameters[0] == "" {
			continue
		}
		weight := 1.0
		for _, parameter := range parameters[1:] {
			parameter = strings.TrimSpace(parameter)
			if strings.HasPrefix(parameter, "q=") {
				value, err := strconv.ParseFloat(strings.TrimSpace(parameter[2:]), 64)
				if err != nil || math.IsNaN(value) || math.IsInf(value, 0) || value < 0 || value > 1 {
					weight = 0
				} else {
					weight = value
				}
				break
			}
		}
		weights[parameters[0]] = weight
	}
	return weights
}

func encodingWeight(weights map[string]float64, name string) float64 {
	if weight, ok := weights[name]; ok {
		return weight
	}
	if name == "gzip" {
		if weight, ok := weights["x-gzip"]; ok {
			return weight
		}
	}
	if name == "x-gzip" {
		if weight, ok := weights["gzip"]; ok {
			return weight
		}
	}
	return weights["*"]
}

// adaptResponseEncoding 参考服务端的权重与 no-transform 规则，流式转换正文。
func adaptResponseEncoding(response *http.Response, request *http.Request, returnCompressed bool) error {
	if request.Method == http.MethodHead || response.StatusCode == 204 || response.StatusCode == 205 || response.StatusCode == 304 {
		return nil
	}
	headerValues, declared := request.Header["Accept-Encoding"]
	header := strings.Join(headerValues, ",")
	allowed := responseTransformAllowed(request)
	blocked := !allowed || hasNoTransform(response.Header.Get("Cache-Control")) || response.StatusCode == 206 || response.Header.Get("Content-Range") != ""
	if allowed {
		vary := response.Header.Get("Vary")
		found := false
		for _, value := range strings.Split(vary, ",") {
			if strings.EqualFold(strings.TrimSpace(value), "accept-encoding") || strings.TrimSpace(value) == "*" {
				found = true
			}
		}
		if !found {
			if vary == "" {
				response.Header.Set("Vary", "Accept-Encoding")
			} else {
				response.Header.Set("Vary", vary+", Accept-Encoding")
			}
		}
	}
	var codings []string
	for _, value := range strings.Split(strings.ToLower(response.Header.Get("Content-Encoding")), ",") {
		value = strings.TrimSpace(value)
		if value != "" && value != "identity" {
			codings = append(codings, value)
		}
	}
	decodeSupported := true
	for _, coding := range codings {
		if coding != "gzip" && coding != "x-gzip" && coding != "deflate" && coding != "br" && coding != "zstd" {
			decodeSupported = false
		}
	}
	output := ""
	if !declared {
		if returnCompressed || !allowed || len(codings) == 0 {
			return nil
		}
	} else {
		weights := encodingWeights(header)
		best := 0.0
		for _, coding := range []string{"gzip", "br", "zstd", "deflate"} {
			if weight := encodingWeight(weights, coding); weight > best {
				best, output = weight, coding
			}
		}
		if identity, exists := weights["identity"]; exists && identity > 0 && identity > best {
			output = ""
		}
		identityAllowed := true
		if identity, exists := weights["identity"]; exists {
			identityAllowed = identity > 0
		} else if wildcard, exists := weights["*"]; exists && wildcard == 0 {
			identityAllowed = false
		}
		accepted := len(codings) > 0
		for _, coding := range codings {
			if encodingWeight(weights, coding) <= 0 {
				accepted = false
			}
		}
		if accepted && (blocked || !decodeSupported || (output != "" && (len(codings) > 1 || encodingWeight(weights, codings[0]) >= best))) {
			return nil
		}
		if output == "" && !identityAllowed {
			return rejectEncoding(response, http.StatusNotAcceptable, "客户端不接受任何可用的内容编码")
		}
		if len(codings) == 0 && output == "" {
			return nil
		}
		if blocked && len(codings) == 0 && identityAllowed {
			return nil
		}
	}
	if blocked {
		return rejectEncoding(response, http.StatusBadGateway, "上游禁止转换或返回了部分压缩内容")
	}
	if !decodeSupported {
		return rejectEncoding(response, http.StatusBadGateway, "上游返回了无法解码的内容编码")
	}
	return transformContentEncoding(response, codings, output)
}

func rejectEncoding(response *http.Response, status int, message string) error {
	if err := response.Body.Close(); err != nil {
		return err
	}
	response.StatusCode = status
	response.Status = strconv.Itoa(status) + " " + http.StatusText(status)
	response.Header = http.Header{"Content-Type": []string{"text/plain; charset=utf-8"}, "Vary": []string{"Accept-Encoding"}}
	response.Body = io.NopCloser(strings.NewReader(message))
	response.ContentLength = int64(len(message))
	return nil
}

// 转换协程逐块冲刷编码器，避免流式响应一直停留在压缩缓冲区。
func transformContentEncoding(response *http.Response, codings []string, output string) error {
	source := response.Body
	reader, writer := io.Pipe()
	response.Body = &responseModelBody{PipeReader: reader, source: source}
	response.ContentLength = -1
	for _, name := range []string{"Content-Length", "Content-Md5", "Digest", "Content-Digest", "Repr-Digest", "Signature", "Signature-Input", "ETag"} {
		response.Header.Del(name)
	}
	if output == "" {
		response.Header.Del("Content-Encoding")
	} else {
		response.Header.Set("Content-Encoding", output)
	}
	go func() {
		defer source.Close()
		var input io.Reader = source
		var closers []io.Closer
		var err error
		for i := len(codings) - 1; i >= 0; i-- {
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
			if err != nil {
				break
			}
		}
		defer func() {
			for _, closer := range closers {
				_ = closer.Close()
			}
		}()
		var encoder io.WriteCloser
		if err == nil {
			switch output {
			case "gzip":
				encoder = gzip.NewWriter(writer)
			case "deflate":
				encoder = zlib.NewWriter(writer)
			case "br":
				encoder = brotli.NewWriter(writer)
			case "zstd":
				encoder, err = zstd.NewWriter(writer)
			}
		}
		var destination io.Writer = writer
		if encoder != nil {
			destination = encoder
		}
		buffer := make([]byte, 32*1024)
		for err == nil {
			var n int
			n, err = input.Read(buffer)
			if n > 0 {
				if _, writeErr := destination.Write(buffer[:n]); writeErr != nil {
					err = writeErr
					break
				}
				if flusher, ok := encoder.(interface{ Flush() error }); ok {
					if flushErr := flusher.Flush(); flushErr != nil {
						err = flushErr
						break
					}
				}
			}
			if errors.Is(err, io.EOF) {
				err = nil
				break
			}
		}
		if encoder != nil {
			if closeErr := encoder.Close(); err == nil {
				err = closeErr
			}
		}
		_ = writer.CloseWithError(err)
	}()
	return nil
}
