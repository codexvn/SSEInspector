// Package proxy 实现客户端显式配置目标的业务代理。
package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/config"
	"sseinspector/client/src/metrics"
	"sseinspector/client/src/routing"
)

// Direct 把请求直接发往所选上游，并在旁路录制请求、响应与指标供后台上报。
type Direct struct {
	Transport      *http.Transport
	Recorder       *capture.Recorder
	Rules          []routing.Rule
	ResolveHeaders func(selection routing.Resolved) ([]routing.HeaderRule, error)
	// Default 是未命中规则时的上游解析结果，供 WebSocket 消息级选路使用。
	Default         routing.Resolved
	SSEInspectorURL *url.URL
	// SSEInspectorToken 非空时，目标为 SSEInspector 的 WebSocket 轮次附带客户端身份以关联指标。
	SSEInspectorToken string
	NewID             func() (string, error)
	OnError           func(error)
}

type observedBody struct {
	io.ReadCloser
	onRead func([]byte)
	onEnd  func(error)
}

func (b observedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.onRead(p[:n])
	}
	if err != nil && b.onEnd != nil {
		b.onEnd(err)
	}
	return n, err
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) { return f(request) }

type proxyErrorLog struct{ report func(error) }

func (l proxyErrorLog) Write(message []byte) (int, error) {
	// 传输错误可能包含目标地址或请求内容，诊断接口只接收固定消息。
	l.report(errors.New("代理流传输失败"))
	return len(message), nil
}

// ServeHTTP 解析请求命中的上游并直连转发。Responses WebSocket 按每轮消息选路，因此交给消息级代理。
func (d Direct) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	model := ""
	websocketUpgrade := strings.EqualFold(strings.TrimSpace(req.Header.Get("Upgrade")), "websocket")
	if websocketUpgrade {
		if strings.HasSuffix(strings.TrimRight(req.URL.Path, "/"), "/responses") {
			d.serveResponsesWebSocket(w, req)
			return
		}
		model = req.URL.Query().Get("model")
	} else {
		_, body, err := readModel(req, d.Rules)
		if err != nil {
			http.Error(w, "请求正文读取失败", http.StatusBadRequest)
			return
		}
		model, _, _ = routing.RewriteModel(body, "")
	}
	selection := routing.Resolve(model, d.Rules)
	if selection.RuleIndex < 0 {
		selection = d.Default
	} else if selection.Target == "" {
		// 规则只提供模型改写与请求头，地址与压缩沿用默认上游。
		selection.Target, selection.UpstreamKind = d.Default.Target, d.Default.UpstreamKind
		selection.RequestCompression, selection.ResponseCompression = d.Default.RequestCompression, d.Default.ResponseCompression
		selection.ReturnCompressed, selection.WebSocketCompression = d.Default.ReturnCompressed, d.Default.WebSocketCompression
	}
	if websocketUpgrade {
		d.serveWebSocket(w, req, selection)
		return
	}
	if selection.UpstreamKind == config.SSEInspectorKind {
		// 经 SSEInspector 的转发需要附带客户端身份并上报链路指标，由 Through 入口负责。
		http.Error(w, "该上游需要经 SSEInspector 转发", http.StatusServiceUnavailable)
		return
	}
	d.serveHTTP(w, req, selection)
}

// serveHTTP 把请求发往 selection 指定的上游；正文经规则改写后转发，原始字节进入录制。
func (d Direct) serveHTTP(w http.ResponseWriter, req *http.Request, selection routing.Resolved) {
	if d.Transport == nil || !d.Transport.DisableCompression || d.Recorder == nil || d.NewID == nil || d.OnError == nil {
		http.Error(w, "代理配置无效", http.StatusServiceUnavailable)
		return
	}
	originalHeaders := req.Header.Clone()
	model, body, err := readModel(req, d.Rules)
	if err != nil {
		d.OnError(errors.New("读取请求正文失败"))
		http.Error(w, "请求正文读取失败", http.StatusBadRequest)
		return
	}
	if d.ResolveHeaders != nil {
		selection.Headers, err = d.ResolveHeaders(selection)
		if err != nil {
			d.OnError(errors.New("请求头配置解密失败"))
			http.Error(w, "请求头配置无法用于转发", http.StatusBadGateway)
			return
		}
	}
	target, err := url.Parse(selection.Target)
	if err != nil || target.Host == "" || target.User != nil || target.RawQuery != "" || target.Fragment != "" ||
		(target.Scheme != "http" && target.Scheme != "https") {
		http.Error(w, "上游地址无效", http.StatusBadGateway)
		return
	}
	rewritten, err := applyModelAlias(req, body, model, selection.UpstreamModel)
	if err != nil {
		d.OnError(errors.New("请求模型改写失败"))
		http.Error(w, "请求模型或正文无效", http.StatusBadRequest)
		return
	}
	id, err := d.NewID()
	if err != nil || id == "" {
		d.OnError(errors.New("生成请求标识失败"))
		http.Error(w, "代理无法创建请求", http.StatusServiceUnavailable)
		return
	}
	recorder := metrics.New()
	var reported sync.Once
	var requestEnded, responseEnded atomic.Bool
	record := func(kind string, metadata any, payload []byte) {
		encoded, err := json.Marshal(metadata)
		if err == nil {
			err = d.Recorder.Record(id, kind, string(encoded), payload)
		}
		if err != nil {
			// Recorder 的错误文案是固定字符串，不含请求内容，可以原样上报。
			reported.Do(func() { d.OnError(fmt.Errorf("请求录制不可用: %w", err)) })
		}
	}
	record("request.started", map[string]any{
		"method": req.Method, "path": req.URL.RequestURI(), "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"upstream": target.String(), "headers": originalHeaders, "mode": "direct_report",
	}, nil)
	// 模型改写后转发的是新正文；观测数据仍记录调用方发出的原始字节，与请求头保持同一视图。
	if rewritten {
		record("request.body_chunk", struct{}{}, body)
		requestEnded.Store(true)
		record("request.body_completed", struct{}{}, nil)
	} else if req.Body != nil && req.Body != http.NoBody && req.ContentLength != 0 {
		req.Body = observedBody{ReadCloser: req.Body, onRead: func(bytes []byte) { record("request.body_chunk", struct{}{}, bytes) }, onEnd: func(err error) {
			if errors.Is(err, io.EOF) && requestEnded.CompareAndSwap(false, true) {
				record("request.body_completed", struct{}{}, nil)
			}
		}}
	} else {
		requestEnded.Store(true)
		record("request.body_completed", struct{}{}, nil)
	}
	// 在原始请求体采集之后安装压缩管道，上游收到压缩体，录制仍保留原始字节。
	algorithm := selection.RequestCompression
	if algorithm == "" && selection.ForceCompression {
		algorithm = "zstd"
	}
	if err := prepareClientRequest(req, "", algorithm, false); err != nil {
		d.OnError(errors.New("请求压缩初始化失败"))
		record("request.failed", map[string]any{"reason": "compression_error"}, nil)
		recorder.Finish()
		record("metrics.completed", recorder.Snapshot(), nil)
		if finishErr := d.Recorder.Finish(id); finishErr != nil {
			reported.Do(func() { d.OnError(errors.New("请求录制无法结束")) })
		}
		http.Error(w, "代理无法创建请求", http.StatusServiceUnavailable)
		return
	}
	var failed bool
	var rewriteErr error
	defer func() {
		failure := recover()
		if failure != nil || !requestEnded.Load() || (!failed && !responseEnded.Load()) {
			record("capture.incomplete", map[string]any{"reason": "stream_incomplete"}, nil)
		} else if !failed {
			record("response.completed", struct{}{}, nil)
		}
		recorder.Finish()
		record("metrics.completed", recorder.Snapshot(), nil)
		if err := d.Recorder.Finish(id); err != nil {
			reported.Do(func() { d.OnError(errors.New("请求录制无法结束")) })
		}
		if failure != nil {
			panic(failure)
		}
	}()
	proxy := httputil.ReverseProxy{
		ErrorLog: log.New(proxyErrorLog{report: d.OnError}, "", 0),
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if rewriteErr != nil {
				return nil, rewriteErr
			}
			return d.Transport.RoundTrip(request)
		}),
		FlushInterval: -1,
		Rewrite: func(out *httputil.ProxyRequest) {
			out.SetURL(target)
			// ReverseProxy 已删除逐跳头，再应用规则，不能把原始逐跳头加回去。
			out.Out.Header, rewriteErr = routing.ApplyHeaders(out.Out.Header, selection.Headers)
			if responseTransformAllowed(req) && len(selection.ResponseCompression) > 0 {
				out.Out.Header.Set("Accept-Encoding", strings.Join(selection.ResponseCompression, ", "))
			}
			for _, value := range out.In.Header.Values("Connection") {
				for _, name := range strings.Split(value, ",") {
					out.Out.Header.Del(strings.TrimSpace(name))
				}
			}
			out.Out = out.Out.WithContext(recorder.Context(out.Out.Context()))
			if out.Out.Body != nil {
				out.Out.Body = struct {
					io.Reader
					io.Closer
				}{recorder.RequestBody(out.Out.Body), out.Out.Body}
			}
		},
		ModifyResponse: func(response *http.Response) error {
			record("response.started", map[string]any{"status": response.StatusCode, "headers": response.Header}, nil)
			body := observedBody{ReadCloser: response.Body, onRead: func(bytes []byte) { record("response.body_chunk", struct{}{}, bytes) }, onEnd: func(err error) {
				if errors.Is(err, io.EOF) {
					responseEnded.Store(true)
				}
			}}
			response.Body = struct {
				io.Reader
				io.Closer
			}{recorder.ResponseBody(body), body}
			if model != "" && selection.RestoreResponseModel && req.Method != http.MethodHead {
				if err := restoreResponseModel(response, model); err != nil {
					return err
				}
			}
			return adaptResponseEncoding(response, req, selection.ReturnCompressed)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			failed = true
			record("request.failed", map[string]any{"reason": "upstream_error"}, nil)
			http.Error(w, "上游请求失败", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, req)
}

// serveWebSocket 透明转发 WebSocket 握手和双向帧流，并把两个方向的原始帧写入本地队列。
func (d Direct) serveWebSocket(w http.ResponseWriter, req *http.Request, selection routing.Resolved) {
	if d.ResolveHeaders != nil {
		var err error
		selection.Headers, err = d.ResolveHeaders(selection)
		if err != nil {
			d.OnError(errors.New("请求头配置解密失败"))
			http.Error(w, "请求头配置无法用于转发", http.StatusBadGateway)
			return
		}
	}
	target, err := url.Parse(selection.Target)
	if err != nil || target.Host == "" || target.User != nil || target.RawQuery != "" || target.Fragment != "" ||
		(target.Scheme != "http" && target.Scheme != "https") {
		http.Error(w, "上游地址无效", http.StatusBadGateway)
		return
	}
	id, err := d.NewID()
	if err != nil || id == "" {
		d.OnError(errors.New("生成请求标识失败"))
		http.Error(w, "代理无法创建请求", http.StatusServiceUnavailable)
		return
	}
	recorder := metrics.New()
	var reported sync.Once
	var requestEnded, responseEnded atomic.Bool
	var failed atomic.Bool
	record := func(kind string, metadata any, payload []byte) {
		encoded, encodeErr := json.Marshal(metadata)
		if encodeErr == nil {
			encodeErr = d.Recorder.Record(id, kind, string(encoded), payload)
		}
		if encodeErr != nil {
			reported.Do(func() { d.OnError(fmt.Errorf("请求录制不可用: %w", encodeErr)) })
		}
	}
	originalHeaders := req.Header.Clone()
	record("request.started", map[string]any{
		"method": req.Method, "path": req.URL.RequestURI(), "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"upstream": target.String(), "headers": originalHeaders, "mode": "direct_report", "protocol": "websocket",
	}, nil)
	defer func() {
		if !requestEnded.Load() || !responseEnded.Load() || failed.Load() {
			record("capture.incomplete", map[string]any{"reason": "websocket_incomplete"}, nil)
		} else {
			// WebSocket 升级后的双向数据在连接关闭时结束；同步协议需要显式的请求终态。
			record("request.body_completed", struct{}{}, nil)
			record("response.completed", struct{}{}, nil)
		}
		recorder.Finish()
		record("metrics.completed", recorder.Snapshot(), nil)
		if finishErr := d.Recorder.Finish(id); finishErr != nil {
			reported.Do(func() { d.OnError(errors.New("请求录制无法结束")) })
		}
	}()
	var rewriteErr error
	proxy := httputil.ReverseProxy{
		ErrorLog: log.New(proxyErrorLog{report: d.OnError}, "", 0),
		Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
			if rewriteErr != nil {
				return nil, rewriteErr
			}
			return d.Transport.RoundTrip(request)
		}),
		FlushInterval: -1,
		Rewrite: func(out *httputil.ProxyRequest) {
			out.SetURL(target)
			// 非 Responses 连接不改写帧，让两端自行协商 WebSocket 扩展。
			out.Out.Header, rewriteErr = routing.ApplyHeaders(out.Out.Header, selection.Headers)
			for _, value := range out.In.Header.Values("Connection") {
				for _, name := range strings.Split(value, ",") {
					// ReverseProxy 为升级握手恢复的 Upgrade 头不能在此删除。
					if strings.EqualFold(strings.TrimSpace(name), "Upgrade") {
						continue
					}
					out.Out.Header.Del(strings.TrimSpace(name))
				}
			}
			out.Out = out.Out.WithContext(recorder.Context(out.Out.Context()))
		},
		ModifyResponse: func(response *http.Response) error {
			record("response.started", map[string]any{"status": response.StatusCode, "headers": response.Header, "protocol": "websocket"}, nil)
			if response.StatusCode == http.StatusSwitchingProtocols {
				connection, ok := response.Body.(io.ReadWriteCloser)
				if !ok {
					return errors.New("上游 WebSocket 连接类型无效")
				}
				response.Body = &observedDuplex{ReadWriteCloser: connection,
					onRead: func(payload []byte) {
						record("response.body_chunk", struct{}{}, payload)
						_, _ = io.Copy(io.Discard, recorder.ResponseBody(bytes.NewReader(payload)))
					},
					onWrite: func(payload []byte) {
						record("request.body_chunk", struct{}{}, payload)
						_, _ = io.Copy(io.Discard, recorder.RequestBody(bytes.NewReader(payload)))
					},
					onReadEnd: func(err error) {
						if errors.Is(err, io.EOF) {
							responseEnded.Store(true)
						}
					},
					onWriteEnd: func(err error) {
						if err != nil {
							requestEnded.Store(true)
						}
					},
					onClose: func() { requestEnded.Store(true); responseEnded.Store(true) },
				}
				return nil
			}
			body := observedBody{ReadCloser: response.Body, onRead: func(payload []byte) {
				record("response.body_chunk", struct{}{}, payload)
			}, onEnd: func(readErr error) {
				if errors.Is(readErr, io.EOF) {
					responseEnded.Store(true)
				}
			}}
			response.Body = struct {
				io.Reader
				io.Closer
			}{recorder.ResponseBody(body), body}
			requestEnded.Store(true)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			failed.Store(true)
			requestEnded.Store(true)
			responseEnded.Store(true)
			record("request.failed", map[string]any{"reason": "upstream_error"}, nil)
			http.Error(w, "上游请求失败", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, req)
}

// observedDuplex 同时保留 WebSocket 上游连接的读写接口，并观察两个方向的原始字节。
type observedDuplex struct {
	io.ReadWriteCloser
	onRead     func([]byte)
	onWrite    func([]byte)
	onReadEnd  func(error)
	onWriteEnd func(error)
	onClose    func()
	closeOnce  sync.Once
}

func (b *observedDuplex) Read(p []byte) (int, error) {
	n, err := b.ReadWriteCloser.Read(p)
	if n > 0 {
		b.onRead(p[:n])
	}
	if err != nil && b.onReadEnd != nil {
		b.onReadEnd(err)
	}
	return n, err
}

func (b *observedDuplex) Write(p []byte) (int, error) {
	n, err := b.ReadWriteCloser.Write(p)
	if n > 0 {
		b.onWrite(p[:n])
	}
	if err != nil && b.onWriteEnd != nil {
		b.onWriteEnd(err)
	}
	return n, err
}

func (b *observedDuplex) Close() error {
	err := b.ReadWriteCloser.Close()
	b.closeOnce.Do(b.onClose)
	return err
}
