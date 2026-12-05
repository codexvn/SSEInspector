// Package proxy 实现客户端显式配置目标的业务代理。
package proxy

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/config"
	"sseinspector/client/src/metrics"
	"sseinspector/client/src/routing"
)

// Through 是客户端代理入口：按每个请求命中的上游决定经 SSEInspector 转发还是直连。
// 未命中规则时使用 SSEInspector 上游；命中其他上游时交给 Direct 直连并上报。
type Through struct {
	// Target 是 SSEInspector 代理地址，仅在上游类型为 SSEInspector 时作为转发目标。
	Target         *url.URL
	Transport      *http.Transport
	Rules          []routing.Rule
	Direct         *Direct
	ResolveHeaders func(selection routing.Resolved) ([]routing.HeaderRule, error)
	// Default 是未命中规则时的上游解析结果，由 config.DefaultUpstream 生成。
	Default     routing.Resolved
	ClientToken string
	Recorder    *capture.Recorder
	NewID       func() (string, error)
	OnError     func(error)
}

func (p Through) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	// 本机时间从代理收到请求开始，包含正文读取、建连、转发和响应发送。
	requestTrace := metrics.New()
	if p.Target == nil || (p.Target.Scheme != "http" && p.Target.Scheme != "https") ||
		p.Target.Host == "" || p.Target.User != nil || p.Target.RawQuery != "" || p.Target.Fragment != "" ||
		p.Transport == nil || !p.Transport.DisableCompression || p.ClientToken == "" ||
		strings.ContainsAny(p.ClientToken, " \t\r\n") || p.OnError == nil {
		http.Error(w, "代理配置无效", http.StatusServiceUnavailable)
		return
	}
	if p.Direct == nil {
		p.Direct = &Direct{Transport: p.Transport, Recorder: p.Recorder, Default: p.Default,
			SSEInspectorURL: p.Target, SSEInspectorToken: p.ClientToken, NewID: p.NewID, OnError: p.OnError}
		if p.Direct.Recorder == nil {
			p.Direct.Recorder = capture.New(nil)
		}
		if p.Direct.NewID == nil {
			p.Direct.NewID = randomID
		}
	}
	isWebSocket := strings.EqualFold(strings.TrimSpace(req.Header.Get("Upgrade")), "websocket")
	// Responses WebSocket 的模型名出现在升级后的消息里，由消息级代理逐轮选路。
	if isWebSocket && strings.HasSuffix(strings.TrimRight(req.URL.Path, "/"), "/responses") {
		p.Direct.serveResponsesWebSocket(w, req)
		return
	}
	// 其他 WebSocket 连接在握手后传输帧，不存在可由 HTTP Content-Encoding 压缩的请求正文。
	model, body, err := readModel(req, p.Rules)
	if err != nil {
		p.OnError(errors.New("读取请求正文失败"))
		http.Error(w, "请求正文读取失败", http.StatusBadRequest)
		return
	}
	if isWebSocket {
		model = req.URL.Query().Get("model")
	}
	selection := routing.Resolve(model, p.Rules)
	if selection.RuleIndex < 0 {
		selection = p.Default
	} else if selection.Target == "" || selection.UpstreamKind == config.SSEInspectorKind {
		// 规则未指定上游或指定了 SSEInspector 时都沿用默认上游：规则自身只提供模型改写与请求头，
		// SSEInspector 的地址与压缩设置只有一份。
		selection.Target, selection.UpstreamKind = p.Default.Target, p.Default.UpstreamKind
		selection.RequestCompression, selection.ResponseCompression = p.Default.RequestCompression, p.Default.ResponseCompression
		selection.ReturnCompressed = p.Default.ReturnCompressed
	}
	// 命中非 SSEInspector 上游时由直连代理转发、采集并同步请求。
	if selection.UpstreamKind != config.SSEInspectorKind {
		if isWebSocket {
			p.Direct.serveWebSocket(w, req, selection)
		} else {
			p.Direct.serveHTTP(w, req, selection)
		}
		return
	}
	if p.ResolveHeaders != nil {
		selection.Headers, err = p.ResolveHeaders(selection)
		if err != nil {
			p.OnError(errors.New("请求头配置解密失败"))
			http.Error(w, "请求头配置无法用于转发", http.StatusBadGateway)
			return
		}
	}
	target := p.Target
	_, err = applyModelAlias(req, body, model, selection.UpstreamModel)
	if err != nil {
		p.OnError(errors.New("请求模型改写失败"))
		http.Error(w, "请求模型或正文无效", http.StatusBadRequest)
		return
	}
	algorithm := selection.RequestCompression
	if isWebSocket {
		algorithm = "identity"
	}
	if err := prepareClientRequest(req, p.ClientToken, algorithm, !isWebSocket); err != nil {
		p.OnError(errors.New("请求压缩初始化失败"))
		http.Error(w, "代理无法创建请求", http.StatusServiceUnavailable)
		return
	}
	var trace *metrics.Recorder
	clientRequestID := ""
	if !isWebSocket && p.Recorder != nil && p.NewID != nil {
		clientRequestID, err = p.NewID()
		if err != nil || clientRequestID == "" {
			p.OnError(errors.New("生成请求标识失败"))
			http.Error(w, "代理无法创建请求", http.StatusServiceUnavailable)
			return
		}
		trace = requestTrace
		if err := p.Recorder.Record(clientRequestID, "request.started", `{"mode":"through_sseinspector"}`, nil); err != nil {
			p.OnError(errors.New("客户端指标录制失败"))
		}
		defer func() {
			trace.Finish()
			encoded, encodeErr := json.Marshal(trace.Snapshot())
			if encodeErr == nil {
				encodeErr = p.Recorder.Record(clientRequestID, "metrics.completed", string(encoded), nil)
			}
			if encodeErr == nil {
				encodeErr = p.Recorder.Finish(clientRequestID)
			}
			if encodeErr != nil {
				p.OnError(errors.New("客户端指标录制无法结束"))
			}
		}()
	}
	var rewriteErr error
	proxy := httputil.ReverseProxy{
		ErrorLog:      log.New(proxyErrorLog{report: p.OnError}, "", 0),
		Transport:     p.Transport,
		FlushInterval: -1,
		ModifyResponse: func(response *http.Response) error {
			if trace != nil {
				response.Body = struct {
					io.Reader
					io.Closer
				}{trace.ResponseBody(response.Body), response.Body}
			}
			if model != "" && selection.RestoreResponseModel && req.Method != http.MethodHead {
				if err := restoreResponseModel(response, model); err != nil {
					return err
				}
			}
			if !isWebSocket {
				return adaptResponseEncoding(response, req, selection.ReturnCompressed)
			}
			return nil
		},
		Rewrite: func(out *httputil.ProxyRequest) {
			out.SetURL(target)
			out.Out.Header.Del("X-SSEI-Client-Request-ID")
			if isWebSocket {
				// WebSocket 扩展按连接协商；透传模式不协商逐消息压缩。
				out.Out.Header.Del("Sec-WebSocket-Extensions")
			}
			// 逐跳头已由 ReverseProxy 删除，配置规则不能把它们重新加入。
			out.Out.Header, rewriteErr = routing.ApplyHeaders(out.Out.Header, selection.Headers)
			if !isWebSocket && responseTransformAllowed(req) && len(selection.ResponseCompression) > 0 {
				out.Out.Header.Set("Accept-Encoding", strings.Join(selection.ResponseCompression, ", "))
			}
			for _, value := range out.In.Header.Values("Connection") {
				for _, name := range strings.Split(value, ",") {
					// ReverseProxy 已为 WebSocket 握手恢复 Upgrade，必须保留该逐跳头。
					if isWebSocket && strings.EqualFold(strings.TrimSpace(name), "Upgrade") {
						continue
					}
					out.Out.Header.Del(strings.TrimSpace(name))
				}
			}
			if !isWebSocket {
				out.Out.Header.Set("X-SSEI-Client-Token", p.ClientToken)
				if clientRequestID != "" {
					out.Out.Header.Set("X-SSEI-Client-Request-ID", clientRequestID)
				}
			} else {
				out.Out.Header.Del("X-SSEI-Client-Token")
				out.Out.Header.Del("X-SSEI-Transport-Encoding")
			}
			if trace != nil {
				out.Out = out.Out.WithContext(trace.Context(out.Out.Context()))
				if out.Out.Body != nil {
					out.Out.Body = struct {
						io.Reader
						io.Closer
					}{trace.RequestBody(out.Out.Body), out.Out.Body}
				}
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			p.OnError(errors.New("代理流传输失败"))
			http.Error(w, "上游请求失败", http.StatusBadGateway)
		},
	}
	proxy.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if rewriteErr != nil {
			return nil, rewriteErr
		}
		return p.Transport.RoundTrip(request)
	})
	proxy.ServeHTTP(w, req)
}

// randomID 为未注入标识生成器的调用方提供随机请求标识。
func randomID() (string, error) {
	var data [16]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(data[:]), nil
}

// readModel 读取 JSON 正文并返回顶层 model。没有规则、或正文不允许改写时不读取，返回的 body 为 nil；
// 读取后无法识别模型时返回空模型和已读出的正文，由调用方决定是否改写，不因此拒绝转发。
func readModel(req *http.Request, rules []routing.Rule) (string, []byte, error) {
	if len(rules) == 0 || req.Body == nil || req.Body == http.NoBody || req.ContentLength == 0 ||
		!routing.CanRewriteBody(req.Header) ||
		!strings.Contains(strings.ToLower(req.Header.Get("Content-Type")), "json") ||
		(req.Header.Get("Content-Encoding") != "" && !strings.EqualFold(req.Header.Get("Content-Encoding"), "identity")) {
		return "", nil, nil
	}
	body, err := io.ReadAll(req.Body)
	closeErr := req.Body.Close()
	if err = errors.Join(err, closeErr); err != nil {
		return "", nil, err
	}
	// 无论是否改写，正文都已经消费，必须放回请求供后续压缩和转发读取。
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Length", strconv.FormatInt(req.ContentLength, 10))
	model, _, err := routing.RewriteModel(body, "")
	if err != nil {
		return "", body, nil
	}
	return model, body, nil
}

// applyModelAlias 在 replacement 非空且与原模型不同时改写正文中的 model 字段，返回是否真的改写；
// body 为 nil 表示请求没有可改写的正文，此时跳过改写，上游和请求头规则仍然生效。
func applyModelAlias(req *http.Request, body []byte, model, replacement string) (bool, error) {
	if body == nil || replacement == "" || replacement == model {
		return false, nil
	}
	_, rewritten, err := routing.RewriteModel(body, replacement)
	if err != nil {
		return false, err
	}
	req.Body = io.NopCloser(bytes.NewReader(rewritten))
	req.ContentLength = int64(len(rewritten))
	req.Header.Set("Content-Length", strconv.FormatInt(req.ContentLength, 10))
	return true, nil
}

func prepareClientRequest(req *http.Request, token, algorithm string, authenticate bool) error {
	req.Header.Del("X-SSEI-Client-Token")
	req.Header.Del("X-SSEI-Transport-Encoding")
	if authenticate {
		req.Header.Set("X-SSEI-Client-Token", token)
	}
	encoding := strings.TrimSpace(req.Header.Get("Content-Encoding"))
	if algorithm == "" || algorithm == "identity" || req.Body == nil || req.Body == http.NoBody || req.ContentLength == 0 || (encoding != "" && !strings.EqualFold(encoding, "identity")) {
		return nil
	}
	// 外层压缩只改变传输形态，但签名和校验头仍按原始字节计算，这类请求不能压缩。
	if !routing.CanRewriteBody(req.Header) {
		return nil
	}
	reader, writer := io.Pipe()
	source := req.Body
	var encoder io.WriteCloser
	switch algorithm {
	case "gzip":
		encoder = gzip.NewWriter(writer)
	case "deflate":
		encoder = zlib.NewWriter(writer)
	case "br":
		encoder = brotli.NewWriter(writer)
	case "zstd":
		var err error
		encoder, err = zstd.NewWriter(writer)
		if err != nil {
			_ = reader.Close()
			_ = writer.CloseWithError(err)
			return err
		}
	default:
		_ = reader.Close()
		_ = writer.Close()
		return errors.New("请求压缩算法不受支持")
	}
	req.Body = reader
	req.ContentLength = -1
	req.Header.Del("Content-Length")
	req.Header.Set("Content-Encoding", algorithm)
	if authenticate {
		req.Header.Set("X-SSEI-Transport-Encoding", algorithm)
	}
	go func() {
		_, copyErr := io.Copy(encoder, source)
		if closeErr := encoder.Close(); copyErr == nil {
			copyErr = closeErr
		}
		if closeErr := source.Close(); copyErr == nil {
			copyErr = closeErr
		}
		_ = writer.CloseWithError(copyErr)
	}()
	return nil
}
