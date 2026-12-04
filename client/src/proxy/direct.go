// Package proxy 实现客户端显式配置目标的业务代理。
package proxy

import (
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
	"sseinspector/client/src/metrics"
	"sseinspector/client/src/routing"
)

// Direct 将请求发送到预先配置的内网目标，并将观察事件交给异步录制器。
type Direct struct {
	Target    *url.URL
	Transport *http.Transport
	Recorder  *capture.Recorder
	Rules     []routing.Rule
	NewID     func() (string, error)
	OnError   func(error)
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

// ServeHTTP 不修改客户端和上游之间的正文编码；WebSocket 需要独立的帧级采集。
func (d Direct) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if d.Target == nil || (d.Target.Scheme != "http" && d.Target.Scheme != "https") ||
		d.Target.Host == "" || d.Target.User != nil || d.Target.RawQuery != "" || d.Target.Fragment != "" ||
		d.Transport == nil || !d.Transport.DisableCompression || d.Recorder == nil || d.NewID == nil || d.OnError == nil {
		http.Error(w, "代理配置无效", http.StatusServiceUnavailable)
		return
	}
	if strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "此代理暂不支持 WebSocket", http.StatusNotImplemented)
		return
	}
	originalHeaders := req.Header.Clone()
	model, body, err := readModel(req, d.Rules)
	if err != nil {
		d.OnError(errors.New("读取请求正文失败"))
		http.Error(w, "请求正文读取失败", http.StatusBadRequest)
		return
	}
	selection := routing.Resolve(model, d.Rules)
	target := d.Target
	if selection.Target != "" {
		if target, err = url.Parse(selection.Target); err != nil {
			http.Error(w, "规则目标地址无效", http.StatusBadRequest)
			return
		}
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
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			failed = true
			record("request.failed", map[string]any{"reason": "upstream_error"}, nil)
			http.Error(w, "上游请求失败", http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, req)
}
