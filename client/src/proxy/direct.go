// Package proxy 实现客户端显式配置目标的业务代理。
package proxy

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"crypto/subtle"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/chain"
	"sseinspector/client/src/metrics"
	"sseinspector/client/src/routing"
)

// Direct 把请求直接发往所选上游，并在旁路录制请求、响应与指标供后台上报。
type Direct struct {
	Transport *http.Transport
	Recorder  *capture.Recorder
	Rules     []routing.Rule
	// RulesFunc 在非空时优先于 Rules，供管理页面保存后无需重启即可切换规则。
	RulesFunc func() []routing.Rule
	// DecryptHeaders 在转发前就地解密带标识的请求头；为空时不解密。
	DecryptHeaders func(header http.Header) error
	// AuthKeys 是允许访问本机客户端的密钥；至少一把，为空时拒绝全部请求。
	// AuthKeysFunc 非空时优先使用它，保存配置后无需重启即可生效。
	AuthKeys     []string
	AuthKeysFunc func() []string
	NewID        func() (string, error)
	OnError      func(error)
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

type proxyErrorLog struct{ report func(error) }

type originalHeadersKey struct{}

// 解密请求副本，供签名判断、选路和转发使用；采集仍读取调用方发送的原始头。
func decryptRequestHeaders(req *http.Request, decrypt func(http.Header) error) (*http.Request, error) {
	if decrypt == nil {
		return req, nil
	}
	original := req.Header.Clone()
	copy := req.Clone(context.WithValue(req.Context(), originalHeadersKey{}, original))
	if err := decrypt(copy.Header); err != nil {
		return nil, err
	}
	return copy, nil
}

func recordedRequestHeaders(req *http.Request) http.Header {
	if original, ok := req.Context().Value(originalHeadersKey{}).(http.Header); ok {
		return original
	}
	return req.Header.Clone()
}

func (l proxyErrorLog) Write(message []byte) (int, error) {
	// 传输错误可能包含目标地址或请求内容，诊断接口只接收固定消息。
	l.report(errors.New("代理流传输失败"))
	return len(message), nil
}

// authorize 校验调用方访问密钥；未配置密钥时拒绝全部请求，避免本机代理成为开放转发端。
func (d Direct) authorize(req *http.Request) bool {
	keys := d.AuthKeys
	if d.AuthKeysFunc != nil {
		keys = d.AuthKeysFunc()
	}
	if len(keys) == 0 {
		return false
	}
	value := strings.TrimSpace(req.Header.Get("Authorization"))
	if len(value) > 7 && strings.EqualFold(value[:7], "Bearer ") {
		value = strings.TrimSpace(value[7:])
	}
	for _, key := range keys {
		if subtle.ConstantTimeCompare([]byte(key), []byte(value)) == 1 {
			return true
		}
	}
	return false
}

func (d Direct) effectiveAuthKeys() []string {
	if d.AuthKeysFunc != nil {
		return d.AuthKeysFunc()
	}
	return d.AuthKeys
}

// ruleSet 返回当前生效的规则快照；保存配置后 RulesFunc 指向新的切片。
func (d Direct) ruleSet() []routing.Rule {
	if d.RulesFunc != nil {
		return d.RulesFunc()
	}
	return d.Rules
}

func (d Direct) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	var err error
	// 先解密请求头，再校验访问密钥，使加密保存的凭据也能参与认证。
	req, err = decryptRequestHeaders(req, d.DecryptHeaders)
	if err != nil {
		if d.OnError != nil {
			d.OnError(errors.New("请求头解密失败"))
		}
		http.Error(w, "请求头解密失败", http.StatusBadRequest)
		return
	}
	// 每一段客户端都校验访问密钥；链路头只用于记录关联，不承担身份认证。
	if !d.authorize(req) {
		if len(d.effectiveAuthKeys()) == 0 {
			http.Error(w, "未配置访问密钥，请在管理页面添加", http.StatusUnauthorized)
		} else {
			http.Error(w, "访问密钥无效", http.StatusUnauthorized)
		}
		return
	}
	model := ""
	// requestBody 保存入口读出的原始正文；规则未要求读取时保持 nil。
	var requestBody []byte
	websocketUpgrade := strings.EqualFold(strings.TrimSpace(req.Header.Get("Upgrade")), "websocket")
	if websocketUpgrade {
		if strings.HasSuffix(strings.TrimRight(req.URL.Path, "/"), "/responses") {
			d.serveResponsesWebSocket(w, req)
			return
		}
		model = req.URL.Query().Get("model")
	} else {
		var body []byte
		model, body, err = readModel(req, d.ruleSet())
		if err != nil {
			http.Error(w, "请求正文读取失败", http.StatusBadRequest)
			return
		}
		// 规则未要求读取正文时 body 为 nil，此时只按路径前缀选路。
		requestBody = body
	}
	selection, _, ok := selectTarget(w, req, model, d.ruleSet())
	if !ok {
		return
	}
	if websocketUpgrade {
		d.serveWebSocket(w, req, selection)
		return
	}
	d.serveHTTP(w, req, selection, requestBody)
}

// applyUpstreamHeaders 把配置的认证与请求头写入发往上游的请求，覆盖同名头。
func applyUpstreamHeaders(header http.Header, list []routing.Header) {
	for _, item := range list {
		header.Set(item.Name, item.Value)
	}
}

// incomingChain 返回上游客户端发来的链路身份；链路头在选路前保存，转发时替换为本段的新值。
func incomingChain(req *http.Request) (chain.Request, bool) {
	incoming, ok := chain.ParseRequest(req.Header)
	if ok {
		chain.ClearHeaders(req.Header)
	}
	return incoming, ok
}

// outgoingChain 生成或延续链路身份；本段编号为相邻上游客户端编号加一。
func outgoingChain(incoming chain.Request, hasIncoming bool) (chain.Request, error) {
	id := [16]byte{}
	if _, err := rand.Read(id[:]); err != nil {
		return chain.Request{}, err
	}
	hop := 0
	if hasIncoming {
		hop = incoming.Hop + 1
	}
	return chain.Request{Trace: hex.EncodeToString(id[:]), Hop: hop}, nil
}

func setOutgoingChain(header http.Header, outgoing chain.Request) {
	header.Set(chain.VersionHeader, chain.Version)
	header.Set(chain.TraceHeader, outgoing.Trace)
	header.Set(chain.HopHeader, strconv.Itoa(outgoing.Hop))
}

// writeChainHeaders 按上游开关决定是否写入链路标识头。
// 隐藏时调用方看不到客户端特征，但也会失去与下游节点的链路去重。
func writeChainHeaders(header http.Header, outgoing chain.Request, hide bool) {
	if hide {
		return
	}
	setOutgoingChain(header, outgoing)
}

// linkedResponse 判断相邻节点是否声明自己已负责完整记录。
func linkedResponse(header http.Header) bool {
	versions := header.Values(chain.VersionHeader)
	nodes := header.Values(chain.NodeHeader)
	return len(versions) == 1 && versions[0] == chain.Version && len(nodes) == 1 &&
		(nodes[0] == chain.ServerNode || nodes[0] == chain.ClientNode)
}

// chainMetricsMetadata 生成链路指标模式的首个事件；归属确认后队列用它替换完整采集事件。
func chainMetricsMetadata(outgoing chain.Request) string {
	return `{"mode":"chain_metrics","trace_id":"` + outgoing.Trace + `","hop":` + strconv.Itoa(outgoing.Hop) + `}`
}

func marshalMetadata(metadata any) (string, bool) {
	encoded, err := json.Marshal(metadata)
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

// serveHTTP 把请求发往 selection 指定的上游；body 是入口已经读出的原始正文，未读取时为 nil。
// 正文经规则改写后转发，原始字节进入录制。
func (d Direct) serveHTTP(w http.ResponseWriter, req *http.Request, selection routing.Resolved, body []byte) {
	if d.Transport == nil || !d.Transport.DisableCompression || d.Recorder == nil || d.NewID == nil || d.OnError == nil {
		http.Error(w, "代理配置无效", http.StatusServiceUnavailable)
		return
	}
	originalHeaders := recordedRequestHeaders(req)
	// 路径规则不涉及模型名，省去一次正文解析。
	model := ""
	if !selection.PathRule {
		model, _, _ = routing.RewriteModel(body, "")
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
	incoming, hasIncoming := incomingChain(req)
	// 请求来自链路中的上一段客户端时，认证与请求头已由它配置；本段跳过覆盖，避免覆盖调用方的凭据。
	if !hasIncoming {
		applyUpstreamHeaders(req.Header, selection.Headers)
	}
	outgoing, err := outgoingChain(incoming, hasIncoming)
	if err != nil {
		d.OnError(errors.New("生成链路标识失败"))
		http.Error(w, "代理无法创建请求", http.StatusServiceUnavailable)
		return
	}
	writeChainHeaders(req.Header, outgoing, selection.HideChainHeaders)
	recorder := metrics.New()
	var reported sync.Once
	var requestEnded, responseEnded atomic.Bool
	// 完整性以协议终止事件为准：调用方收到终止事件后会立即关闭连接，届时上游读取不会返回 EOF。
	var responseBytesRead atomic.Int64
	var upstreamResponse *http.Response
	terminal := &terminalWatcher{}
	startMetadata := map[string]any{
		"method": req.Method, "path": req.URL.RequestURI(), "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"upstream": target.String(), "headers": originalHeaders, "mode": "direct_report", "trace_id": outgoing.Trace,
	}
	start, ok := marshalMetadata(startMetadata)
	if !ok {
		d.OnError(errors.New("请求录制元数据编码失败"))
		http.Error(w, "代理无法创建请求", http.StatusServiceUnavailable)
		return
	}
	// 完整采集先暂缓上报；下游返回节点标识后转换为指标，未识别时释放为完整记录。
	if err := d.Recorder.RecordHeld(id, "request.started", start, nil); err != nil {
		reported.Do(func() { d.OnError(fmt.Errorf("请求录制不可用: %w", err)) })
	}
	record := func(kind string, metadata any, payload []byte) {
		encoded, encodeErr := json.Marshal(metadata)
		if encodeErr == nil {
			encodeErr = d.Recorder.Record(id, kind, string(encoded), payload)
		}
		if encodeErr != nil {
			// Recorder 的错误文案是固定字符串，不含请求内容，可以原样上报。
			reported.Do(func() { d.OnError(fmt.Errorf("请求录制不可用: %w", encodeErr)) })
		}
	}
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
	if err := prepareClientRequest(req, algorithm); err != nil {
		d.OnError(errors.New("请求压缩初始化失败"))
		record("request.failed", map[string]any{"reason": "compression_error"}, nil)
		recorder.Finish()
		record("metrics.completed", recorder.Snapshot(), nil)
		if releaseErr := d.Recorder.ReleaseHeld(id); releaseErr != nil {
			reported.Do(func() { d.OnError(errors.New("完整记录恢复失败")) })
		}
		if finishErr := d.Recorder.Finish(id); finishErr != nil {
			reported.Do(func() { d.OnError(errors.New("请求录制无法结束")) })
		}
		http.Error(w, "代理无法创建请求", http.StatusServiceUnavailable)
		return
	}
	var failed bool
	var linked bool
	// 直连请求在确认上游不负责记录后立即恢复上报，使服务端能在响应结束前收到增量事件。
	var released bool
	defer func() {
		failure := recover()
		// 先关闭监听器并等待排空，再读取终止标记，避免遗漏最后一个网络块。
		terminal.Close()
		completed := false
		reason := ""
		switch {
		case failure != nil:
			reason = "proxy_panic"
		case !requestEnded.Load():
			reason = "request_incomplete"
		case failed:
			// 上游失败已由 request.failed 表示，不再重复标记采集状态。
		case terminal.Active():
			completed = terminal.Terminal()
			if !completed {
				reason = incompleteReason(req)
			}
		default:
			completed = responseEnded.Load() || bodyLengthComplete(upstreamResponse, req.Method, responseBytesRead.Load())
			if !completed {
				reason = incompleteReason(req)
			}
		}
		if reason != "" {
			record("capture.incomplete", map[string]any{"reason": reason}, nil)
		} else if completed {
			record("response.completed", struct{}{}, nil)
		}
		recorder.Finish()
		record("metrics.completed", recorder.Snapshot(), nil)
		// 队列只能转换尚未确认上报的暂缓事件，失败时保留完整记录避免数据丢失。
		if linked {
			metricsMetadata, ok := marshalMetadata(recorder.Snapshot())
			if !ok {
				d.OnError(errors.New("链路指标编码失败"))
			} else if err := d.Recorder.CompleteHeldMetrics(id, chainMetricsMetadata(outgoing), metricsMetadata); err != nil {
				reported.Do(func() { d.OnError(errors.New("链路指标转换失败")) })
			}
		} else {
			if !released {
				if err := d.Recorder.ReleaseHeld(id); err != nil {
					reported.Do(func() { d.OnError(errors.New("完整记录恢复失败")) })
				}
			}
			if err := d.Recorder.Finish(id); err != nil {
				reported.Do(func() { d.OnError(errors.New("请求录制无法结束")) })
			}
		}
		if failure != nil {
			panic(failure)
		}
	}()
	proxy := httputil.ReverseProxy{
		ErrorLog:      log.New(proxyErrorLog{report: d.OnError}, "", 0),
		Transport:     d.Transport,
		FlushInterval: -1,
		Rewrite: func(out *httputil.ProxyRequest) {
			out.SetURL(target)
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
			// 链路头要在清除之前读取，清除后无法再判断相邻节点是否已记录。
			linked = linkedResponse(response.Header)
			chain.ClearHeaders(response.Header)
			if !linked {
				if err := d.Recorder.ReleaseHeld(id); err != nil {
					reported.Do(func() { d.OnError(errors.New("完整记录恢复失败")) })
				} else {
					released = true
				}
			}
			record("response.started", map[string]any{"status": response.StatusCode, "headers": response.Header}, nil)
			upstreamResponse = response
			terminal = newTerminalWatcher(response.Header.Get("Content-Type"), response.Header.Get("Content-Encoding"))
			body := observedBody{ReadCloser: response.Body, onRead: func(payload []byte) {
				record("response.body_chunk", struct{}{}, payload)
				responseBytesRead.Add(int64(len(payload)))
				terminal.Feed(payload)
			}, onEnd: func(err error) {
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
	incoming, hasIncoming := incomingChain(req)
	outgoing, chainErr := outgoingChain(incoming, hasIncoming)
	if chainErr != nil {
		d.OnError(errors.New("生成链路标识失败"))
		http.Error(w, "代理无法创建请求", http.StatusServiceUnavailable)
		return
	}
	writeChainHeaders(req.Header, outgoing, selection.HideChainHeaders)
	var linked bool
	var released bool
	// 非 101 的握手响应仍按 HTTP 正文判定完整性，规则与普通请求一致。
	var handshakeResponse *http.Response
	var handshakeBytesRead atomic.Int64
	record := func(kind string, metadata any, payload []byte) {
		encoded, encodeErr := json.Marshal(metadata)
		if encodeErr == nil {
			encodeErr = d.Recorder.Record(id, kind, string(encoded), payload)
		}
		if encodeErr != nil {
			reported.Do(func() { d.OnError(fmt.Errorf("请求录制不可用: %w", encodeErr)) })
		}
	}
	originalHeaders := recordedRequestHeaders(req)
	startMetadata := map[string]any{
		"method": req.Method, "path": req.URL.RequestURI(), "timestamp": time.Now().UTC().Format(time.RFC3339Nano),
		"upstream": target.String(), "headers": originalHeaders, "mode": "direct_report", "protocol": "websocket",
		"trace_id": outgoing.Trace,
	}
	start, ok := marshalMetadata(startMetadata)
	if !ok {
		d.OnError(errors.New("请求录制元数据编码失败"))
		http.Error(w, "代理无法创建请求", http.StatusServiceUnavailable)
		return
	}
	// 与 HTTP 路径一致：完整采集先暂缓，上游声明负责记录时转换为链路指标。
	if err := d.Recorder.RecordHeld(id, "request.started", start, nil); err != nil {
		reported.Do(func() { d.OnError(fmt.Errorf("请求录制不可用: %w", err)) })
	}
	defer func() {
		switch {
		case !requestEnded.Load():
			record("capture.incomplete", map[string]any{"reason": "request_incomplete"}, nil)
		case failed.Load():
			// 上游失败已由 request.failed 表示，不再重复标记采集状态。
		case !responseEnded.Load() && !bodyLengthComplete(handshakeResponse, req.Method, handshakeBytesRead.Load()):
			record("capture.incomplete", map[string]any{"reason": incompleteReason(req)}, nil)
		default:
			// WebSocket 升级后的双向数据在连接关闭时结束；同步协议需要显式的请求终态。
			record("request.body_completed", struct{}{}, nil)
			record("response.completed", struct{}{}, nil)
		}
		recorder.Finish()
		record("metrics.completed", recorder.Snapshot(), nil)
		if linked {
			metricsMetadata, metricsOK := marshalMetadata(recorder.Snapshot())
			if !metricsOK {
				d.OnError(errors.New("链路指标编码失败"))
			} else if heldErr := d.Recorder.CompleteHeldMetrics(id, chainMetricsMetadata(outgoing), metricsMetadata); heldErr != nil {
				reported.Do(func() { d.OnError(errors.New("链路指标转换失败")) })
			}
		} else {
			if !released {
				if releaseErr := d.Recorder.ReleaseHeld(id); releaseErr != nil {
					reported.Do(func() { d.OnError(errors.New("完整记录恢复失败")) })
				}
			}
			if finishErr := d.Recorder.Finish(id); finishErr != nil {
				reported.Do(func() { d.OnError(errors.New("请求录制无法结束")) })
			}
		}
	}()
	proxy := httputil.ReverseProxy{
		ErrorLog:      log.New(proxyErrorLog{report: d.OnError}, "", 0),
		Transport:     d.Transport,
		FlushInterval: -1,
		Rewrite: func(out *httputil.ProxyRequest) {
			out.SetURL(target)
			// 与 HTTP 路径一致：来自上一段客户端的连接沿用其认证，本段不覆盖。
			if !hasIncoming {
				applyUpstreamHeaders(out.Out.Header, selection.Headers)
			}
			// 非 Responses 连接不改写帧，让两端自行协商 WebSocket 扩展。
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
			// 链路头要在清除之前读取，清除后无法再判断相邻节点是否已记录。
			linked = linkedResponse(response.Header)
			chain.ClearHeaders(response.Header)
			if !linked {
				if err := d.Recorder.ReleaseHeld(id); err != nil {
					reported.Do(func() { d.OnError(errors.New("完整记录恢复失败")) })
				} else {
					released = true
				}
			}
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
			handshakeResponse = response
			body := observedBody{ReadCloser: response.Body, onRead: func(payload []byte) {
				record("response.body_chunk", struct{}{}, payload)
				handshakeBytesRead.Add(int64(len(payload)))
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
