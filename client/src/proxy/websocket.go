package proxy

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"sseinspector/client/src/chain"
	"sseinspector/client/src/metrics"
	"sseinspector/client/src/routing"
)

// wsTurn 将一个 response.create 与其响应和本机耗时关联，避免把整条长连接当成一次请求。
type wsTurn struct {
	id, model  string
	turnNumber uint64
	restore    bool
	upstream   *wsUpstream
	recorder   *metrics.Recorder
	finished   bool
	// released 标记该轮已提前恢复上报；终态不再重复释放暂缓状态。
	released bool
}

type wsUpstream struct {
	conn       *websocket.Conn
	turns      map[string]*wsTurn
	latest     *wsTurn
	turnCount  uint64
	chain      chain.Request
	linkedDown bool
}

// upstreamURL 把解析结果中的上游地址转成拨号使用的 URL；地址已由配置校验保证合法。
func upstreamURL(selection routing.Resolved) *url.URL {
	target, _ := url.Parse(selection.Target)
	return target
}

// serveResponsesWebSocket 以消息为单位选路；各上游连接独立协商 permessage-deflate。
func (d Direct) serveResponsesWebSocket(w http.ResponseWriter, req *http.Request) {
	// 每轮规则仍需匹配调用方的原始路径；握手选路会原地剥离前缀。
	originalURL := *req.URL
	originalRequest := req.Clone(req.Context())
	originalRequest.URL = &originalURL
	rules := d.ruleSet()
	_, _, hasPathRoute := resolveTarget(w, req, "", rules)
	if !hasPathRoute {
		// 握手时尚无模型名；只检查是否有可能匹配路径的模型规则，真正的选路留到首条消息。
		for _, rule := range rules {
			if !rule.Enabled || rule.PathPattern != "" || rule.ModelPattern == "" {
				continue
			}
			probe := rule
			probe.ModelPattern = ""
			probe.CompiledModel = nil
			if _, _, ok := resolveTarget(w, req, "", []routing.Rule{probe}); ok {
				rules = []routing.Rule{probe}
				break
			}
		}
	}
	pathSelection, pathTarget, ok := selectTarget(w, req, "", rules)
	if !ok {
		return
	}
	// 客户端连接只在至少一个可能的上游开启压缩时才提出协商，具体每段连接仍各自协商。
	allowCompression := pathSelection.WebSocketCompression
	for _, rule := range d.ruleSet() {
		allowCompression = allowCompression || (rule.Enabled && rule.WebSocketCompression)
	}
	upgrader := websocket.Upgrader{EnableCompression: allowCompression, Subprotocols: websocket.Subprotocols(req), CheckOrigin: func(*http.Request) bool { return true }}
	client, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		d.OnError(errors.New("WebSocket 客户端握手失败"))
		return
	}
	defer client.Close()
	var mu sync.Mutex
	var writeMu sync.Mutex
	var readers sync.WaitGroup
	connections := make(map[string]*wsUpstream)
	var current *wsUpstream
	var lastModel string
	lastSelection := routing.Resolved{RuleIndex: -1}
	var reportOnce sync.Once
	incoming, hasIncoming := incomingChain(req)
	record := func(id, kind string, metadata any, payload []byte) {
		encoded, encodeErr := json.Marshal(metadata)
		if encodeErr == nil {
			encodeErr = d.Recorder.Record(id, kind, string(encoded), payload)
		}
		if encodeErr != nil {
			reportOnce.Do(func() { d.OnError(errors.New("WebSocket 请求录制不可用")) })
		}
	}
	finish := func(turn *wsTurn, incomplete bool) {
		if turn == nil || turn.finished {
			return
		}
		turn.finished = true
		// 归属确认发生在握手阶段；后续每轮事件按该归属写入指标或完整记录。
		metricsMetadata, _ := json.Marshal(turn.recorder.Snapshot())
		if incomplete {
			record(turn.id, "capture.incomplete", map[string]any{"reason": "websocket_incomplete"}, nil)
		} else if !turn.upstream.linkedDown {
			record(turn.id, "response.completed", struct{}{}, nil)
		}
		turn.recorder.Finish()
		if turn.upstream.linkedDown {
			chainRequest := turn.upstream.chain
			chainRequest.Trace = fmt.Sprintf("%s:%d", chainRequest.Trace, turn.turnNumber)
			chainStart := chainMetricsMetadata(chainRequest)
			if err := d.Recorder.CompleteHeldMetrics(turn.id, chainStart, string(metricsMetadata)); err != nil {
				reportOnce.Do(func() { d.OnError(errors.New("WebSocket 链路指标转换失败")) })
			}
		} else {
			if !turn.released {
				if err := d.Recorder.ReleaseHeld(turn.id); err != nil {
					reportOnce.Do(func() { d.OnError(errors.New("WebSocket 完整记录恢复失败")) })
				}
			}
			record(turn.id, "metrics.completed", turn.recorder.Snapshot(), nil)
		}
		if !turn.upstream.linkedDown {
			if err := d.Recorder.Finish(turn.id); err != nil {
				reportOnce.Do(func() { d.OnError(errors.New("WebSocket 请求录制无法结束")) })
			}
		}
	}
	defer func() {
		mu.Lock()
		for _, upstream := range connections {
			for _, turn := range upstream.turns {
				finish(turn, true)
			}
			_ = upstream.conn.Close()
		}
		mu.Unlock()
		// 所有连接读取协程退出后才返回，避免关停期间继续写入录制队列。
		readers.Wait()
	}()

	open := func(target *url.URL, selection routing.Resolved, trace *metrics.Recorder) (*wsUpstream, error) {
		headers := req.Header.Clone()
		for _, key := range []string{"Connection", "Upgrade", "Sec-Websocket-Key", "Sec-Websocket-Version", "Sec-Websocket-Extensions", "Sec-Websocket-Protocol", "Host"} {
			headers.Del(key)
		}
		address := *target
		if address.Scheme == "https" {
			address.Scheme = "wss"
		} else {
			address.Scheme = "ws"
		}
		// 不同模型规则可能消费不同前缀，拨号路径必须使用该轮规则的前缀长度。
		forwardPath := originalURL.Path[selection.PrefixLength:]
		if !strings.HasPrefix(forwardPath, "/") {
			forwardPath = "/" + forwardPath
		}
		address.Path = strings.TrimRight(address.Path, "/") + forwardPath
		address.RawPath = ""
		address.RawQuery = req.URL.RawQuery
		outgoing, chainErr := outgoingChain(incoming, hasIncoming)
		if chainErr != nil {
			return nil, errors.New("生成链路标识失败")
		}
		writeChainHeaders(headers, outgoing, selection.HideChainHeaders)
		// 来自上一段客户端的连接沿用其认证；只有调用方直连时才写入本段配置的请求头。
		if !hasIncoming {
			applyUpstreamHeaders(headers, selection.Headers)
		}
		// HTTP 传输的 TLS 配置会协商 h2，而 WebSocket 握手只存在于 HTTP/1.1；
		// 直接复用该配置会让服务端按 h2 回应，gorilla 随即报协议不支持。
		tlsConfig := &tls.Config{}
		if base := d.Transport.TLSClientConfig; base != nil {
			tlsConfig = base.Clone()
		}
		tlsConfig.NextProtos = []string{"http/1.1"}
		dialer := websocket.Dialer{EnableCompression: selection.WebSocketCompression, Proxy: d.Transport.Proxy,
			NetDialContext: d.Transport.DialContext, TLSClientConfig: tlsConfig}
		if protocol := client.Subprotocol(); protocol != "" {
			dialer.Subprotocols = []string{protocol}
		}
		ctx := req.Context()
		if trace != nil {
			ctx = trace.WebSocketContext(ctx)
		}
		connection, response, dialErr := dialer.DialContext(ctx, address.String(), headers)
		if dialErr != nil {
			// 非 101 响应只会得到 bad handshake，带上上游状态码与地址才能定位是哪一层拒绝。
			if response != nil {
				status := response.StatusCode
				if response.Body != nil {
					_ = response.Body.Close()
				}
				return nil, fmt.Errorf("%w（上游 %s 返回 %d）", dialErr, address.String(), status)
			}
			return nil, fmt.Errorf("%w（拨号 %s 失败）", dialErr, address.String())
		}
		if client.Subprotocol() != connection.Subprotocol() {
			_ = connection.Close()
			return nil, errors.New("上游未接受客户端子协议")
		}
		// 链路头要在清除之前读取，清除后无法再判断相邻节点是否已记录。
		linked := linkedResponse(response.Header)
		chain.ClearHeaders(response.Header)
		return &wsUpstream{conn: connection, turns: make(map[string]*wsTurn), chain: outgoing, linkedDown: linked}, nil
	}

	readUpstream := func(upstream *wsUpstream) {
		for {
			kind, payload, readErr := upstream.conn.ReadMessage()
			if readErr != nil {
				mu.Lock()
				for _, turn := range upstream.turns {
					finish(turn, true)
				}
				for key, connection := range connections {
					if connection == upstream {
						delete(connections, key)
					}
				}
				active := current == upstream
				if active {
					current = nil
				}
				mu.Unlock()
				// 另一个模型已切换到不同上游时，旧连接关闭不能中断当前会话。
				if active {
					_ = client.Close()
				}
				return
			}
			var event struct {
				Type     string `json:"type"`
				StreamID string `json:"stream_id"`
				Message  struct {
					Type string `json:"type"`
				} `json:"message"`
			}
			_ = json.Unmarshal(payload, &event)
			mu.Lock()
			turn := upstream.turns[event.StreamID]
			// 部分上游会为未指定 stream_id 的请求分配标识，后续消息沿用该标识。
			if turn == nil && event.StreamID != "" && upstream.latest != nil && upstream.turns[""] == upstream.latest {
				turn = upstream.latest
				delete(upstream.turns, "")
				upstream.turns[event.StreamID] = turn
			}
			if turn == nil && event.StreamID == "" {
				turn = upstream.latest
			}
			out := payload
			terminalTurn := false
			if turn != nil && !turn.finished {
				turn.recorder.FirstResponse()
				_, _ = io.Copy(io.Discard, turn.recorder.ResponseBody(bytes.NewReader(payload)))
				// 保存解压后的原始消息；SSE 合并所需的格式由服务端展示层构造。
				if !turn.upstream.linkedDown {
					record(turn.id, "response.body_chunk", struct{}{}, append(append([]byte(nil), payload...), '\n'))
				}
				if turn.restore {
					out = rewriteResponseModel(payload, turn.model)
					out = rewriteModelPath(out, []string{"message", "response", "model"}, turn.model)
				}
				terminal := event.Type
				if terminal == "message" {
					terminal = event.Message.Type
				}
				if terminal == "response.completed" || terminal == "response.failed" || terminal == "response.incomplete" || terminal == "error" {
					terminalTurn = true
				}
			}
			mu.Unlock()
			writeMu.Lock()
			writeErr := client.WriteMessage(kind, out)
			writeMu.Unlock()
			if terminalTurn {
				mu.Lock()
				finish(turn, writeErr != nil)
				if upstream.turns[event.StreamID] == turn {
					delete(upstream.turns, event.StreamID)
				}
				mu.Unlock()
			}
			if writeErr != nil {
				_ = client.Close()
				return
			}
		}
	}
	startReader := func(upstream *wsUpstream) {
		readers.Add(1)
		go func() { defer readers.Done(); readUpstream(upstream) }()
	}

	for {
		kind, payload, readErr := client.ReadMessage()
		if readErr != nil {
			return
		}
		var event struct {
			Type     string `json:"type"`
			Model    string `json:"model"`
			StreamID string `json:"stream_id"`
		}
		if kind != websocket.TextMessage || json.Unmarshal(payload, &event) != nil || event.Type != "response.create" {
			mu.Lock()
			active := current
			mu.Unlock()
			if active == nil {
				if !hasPathRoute {
					return
				}
				// 非 Responses 消息仍须转发，不能因缺少模型字段而丢弃；没有上一轮时发往握手路径选中的上游。
				selection := pathSelection
				active, err = open(pathTarget, selection, nil)
				if err != nil {
					d.OnError(fmt.Errorf("WebSocket 上游连接失败: %w", err))
					return
				}
				mu.Lock()
				connections[fmt.Sprintf("%s\x00%d", pathTarget.String(), selection.RuleIndex)] = active
				current = active
				mu.Unlock()
				startReader(active)
			}
			if active != nil {
				if err := active.conn.WriteMessage(kind, payload); err != nil {
					return
				}
			}
			continue
		}
		model := event.Model
		turnMetrics := metrics.New()
		selection := lastSelection
		if model != "" {
			// 使用原始路径匹配，避免握手剥离前缀后模型规则不再命中。
			resolved, _, resolvedOK := resolveTarget(w, originalRequest, model, d.ruleSet())
			if !resolvedOK {
				// 未命中规则：没有可去的上游，关闭连接让调用方得到明确失败。
				_ = client.Close()
				return
			}
			selection = resolved
			lastModel, lastSelection = model, selection
		} else {
			model = lastModel
			// 从未出现过模型名时沿用握手路径选中的上游。
			if lastSelection.RuleIndex < 0 {
				if !hasPathRoute {
					return
				}
				selection = pathSelection
			}
		}
		target, err := url.Parse(selection.Target)
		if err != nil || target.Host == "" {
			d.OnError(errors.New("上游地址无效"))
			return
		}
		// 同一地址的不同规则可能配置了不同的压缩方式，应分别协商。
		key := fmt.Sprintf("%s\x00%d", target.String(), selection.RuleIndex)
		mu.Lock()
		upstream := connections[key]
		mu.Unlock()
		if upstream == nil {
			upstream, err = open(target, selection, turnMetrics)
			if err != nil {
				d.OnError(fmt.Errorf("WebSocket 上游连接失败: %w", err))
				return
			}
			mu.Lock()
			connections[key] = upstream
			mu.Unlock()
			startReader(upstream)
		} else {
			turnMetrics.ReusedConnection()
		}
		mu.Lock()
		current = upstream
		mu.Unlock()
		upstream.turnCount++
		id := fmt.Sprintf("%s:%d", upstream.chain.Trace, upstream.turnCount)
		turn := &wsTurn{id: id, model: model, turnNumber: upstream.turnCount,
			restore: selection.RestoreResponseModel && model != "", upstream: upstream, recorder: turnMetrics}
		mu.Lock()
		if previous := upstream.turns[event.StreamID]; previous != nil {
			finish(previous, true)
		}
		upstream.turns[event.StreamID] = turn
		upstream.latest = turn
		start := map[string]any{"method": "WS", "path": req.URL.RequestURI(),
			"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "upstream": target.String(),
			"headers": recordedRequestHeaders(req), "mode": "direct_report", "protocol": "websocket",
			"trace_id": id}
		startMetadata, startErr := json.Marshal(start)
		if startErr != nil {
			d.OnError(errors.New("WebSocket 请求录制元数据无效"))
			return
		}
		// 与 HTTP 相同：完整采集先暂缓，归属在握手阶段已确定，结束时转换为指标或释放。
		if err := d.Recorder.RecordHeld(id, "request.started", string(startMetadata), nil); err != nil {
			reportOnce.Do(func() { d.OnError(errors.New("WebSocket 请求录制不可用")) })
		}
		_, _ = io.Copy(io.Discard, turn.recorder.RequestBody(bytes.NewReader(payload)))
		if !upstream.linkedDown {
			record(id, "request.body_chunk", struct{}{}, payload)
			record(id, "request.body_completed", struct{}{}, nil)
			record(id, "response.started", map[string]any{"status": 101, "headers": map[string]string{}}, nil)
			// 直连轮次无需等待连接结束：立即恢复上报，服务端按消息增量展示。
			if releaseErr := d.Recorder.ReleaseHeld(id); releaseErr != nil {
				reportOnce.Do(func() { d.OnError(errors.New("WebSocket 完整记录恢复失败")) })
			} else {
				turn.released = true
			}
		}
		mu.Unlock()
		if event.Model != "" && selection.UpstreamModel != "" {
			_, rewritten, rewriteErr := routing.RewriteModel(payload, selection.UpstreamModel)
			if rewriteErr != nil {
				d.OnError(errors.New("WebSocket 模型改写失败"))
				return
			}
			payload = rewritten
		}
		mu.Lock()
		writeErr := upstream.conn.WriteMessage(kind, payload)
		if writeErr == nil {
			turn.recorder.RequestWritten()
		}
		mu.Unlock()
		if writeErr != nil {
			return
		}
	}
}
