package proxy

import (
	"bytes"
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

	"sseinspector/client/src/config"
	"sseinspector/client/src/metrics"
	"sseinspector/client/src/routing"
)

// wsTurn 将一个 response.create 与其响应和本机耗时关联，避免把整条长连接当成一次请求。
type wsTurn struct {
	id, model string
	restore   bool
	linked    bool
	recorder  *metrics.Recorder
	finished  bool
}

type wsUpstream struct {
	conn         *websocket.Conn
	turns        map[string]*wsTurn
	latest       *wsTurn
	connectionID string
	turnCount    uint64
}

// defaultURL 把解析结果中的上游地址转成拨号使用的 URL；地址已由配置校验保证合法。
func defaultURL(selection routing.Resolved) *url.URL {
	target, _ := url.Parse(selection.Target)
	return target
}

// serveResponsesWebSocket 以消息为单位选路；各上游连接独立协商 permessage-deflate。
func (d Direct) serveResponsesWebSocket(w http.ResponseWriter, req *http.Request) {
	// 客户端连接只在至少一个可能的上游开启压缩时才提出协商，具体每段连接仍各自协商。
	allowCompression := d.Default.WebSocketCompression
	for _, rule := range d.Rules {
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
		if incomplete {
			record(turn.id, "capture.incomplete", map[string]any{"reason": "websocket_incomplete"}, nil)
		} else if !turn.linked {
			record(turn.id, "response.completed", struct{}{}, nil)
		}
		turn.recorder.Finish()
		record(turn.id, "metrics.completed", turn.recorder.Snapshot(), nil)
		if err := d.Recorder.Finish(turn.id); err != nil {
			reportOnce.Do(func() { d.OnError(errors.New("WebSocket 请求录制无法结束")) })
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
		headers.Del("X-SSEI-Client-Token")
		headers.Del("X-SSEI-Transport-Encoding")
		headers.Del("X-SSEI-Client-Request-ID")
		headers.Del("X-SSEI-Client-Connection-ID")
		headers, err = routing.ApplyHeaders(headers, selection.Headers)
		if err != nil {
			return nil, err
		}
		address := *target
		if address.Scheme == "https" {
			address.Scheme = "wss"
		} else {
			address.Scheme = "ws"
		}
		address.Path = strings.TrimRight(address.Path, "/") + req.URL.Path
		address.RawQuery = req.URL.RawQuery
		// 目标为 SSEInspector 时附带客户端身份，使服务端能把每一轮记录与本地指标关联。
		through := selection.UpstreamKind == config.SSEInspectorKind && d.SSEInspectorToken != ""
		connectionID := ""
		if through {
			connectionID, err = d.NewID()
			if err != nil || connectionID == "" {
				return nil, errors.New("生成连接标识失败")
			}
			headers.Set("X-SSEI-Client-Token", d.SSEInspectorToken)
			headers.Set("X-SSEI-Client-Connection-ID", connectionID)
		}
		dialer := websocket.Dialer{EnableCompression: selection.WebSocketCompression, Proxy: d.Transport.Proxy,
			NetDialContext: d.Transport.DialContext, TLSClientConfig: d.Transport.TLSClientConfig}
		if protocol := client.Subprotocol(); protocol != "" {
			dialer.Subprotocols = []string{protocol}
		}
		ctx := req.Context()
		if trace != nil {
			ctx = trace.WebSocketContext(ctx)
		}
		connection, response, dialErr := dialer.DialContext(ctx, address.String(), headers)
		if dialErr != nil {
			if response != nil && response.Body != nil {
				_ = response.Body.Close()
			}
			return nil, dialErr
		}
		if client.Subprotocol() != connection.Subprotocol() {
			_ = connection.Close()
			return nil, errors.New("上游未接受客户端子协议")
		}
		return &wsUpstream{conn: connection, turns: make(map[string]*wsTurn), connectionID: connectionID}, nil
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
				if !turn.linked {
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
				// 非 Responses 消息仍须转发，不能因缺少模型字段而丢弃；没有上一轮时发往默认上游。
				selection := d.Default
				active, err = open(defaultURL(d.Default), selection, nil)
				if err != nil {
					d.OnError(errors.New("WebSocket 上游连接失败"))
					return
				}
				mu.Lock()
				connections[fmt.Sprintf("%s\x00%d", selection.Target, selection.RuleIndex)] = active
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
			selection = routing.Resolve(model, d.Rules)
			if selection.RuleIndex < 0 {
				selection = d.Default
			} else if selection.Target == "" || selection.UpstreamKind == config.SSEInspectorKind {
				// 规则只提供模型改写与请求头，地址和压缩沿用 SSEInspector 上游。
				selection.Target, selection.UpstreamKind = d.Default.Target, d.Default.UpstreamKind
				selection.WebSocketCompression = d.Default.WebSocketCompression
			}
			lastModel, lastSelection = model, selection
		} else {
			model = lastModel
		}
		if d.ResolveHeaders != nil {
			selection.Headers, err = d.ResolveHeaders(selection)
			if err != nil {
				d.OnError(errors.New("请求头配置解密失败"))
				return
			}
		}
		target, err := url.Parse(selection.Target)
		if err != nil || target.Host == "" {
			d.OnError(errors.New("上游地址无效"))
			return
		}
		// 相同地址但不同请求头规则必须使用各自握手，避免凭据串用。
		key := fmt.Sprintf("%s\x00%d", target.String(), selection.RuleIndex)
		mu.Lock()
		upstream := connections[key]
		mu.Unlock()
		if upstream == nil {
			upstream, err = open(target, selection, turnMetrics)
			if err != nil {
				d.OnError(errors.New("WebSocket 上游连接失败"))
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
		id := ""
		var idErr error
		if upstream.connectionID != "" {
			upstream.turnCount++
			id = fmt.Sprintf("%s:%d", upstream.connectionID, upstream.turnCount)
		} else {
			id, idErr = d.NewID()
		}
		if idErr != nil || id == "" {
			d.OnError(errors.New("生成请求标识失败"))
			return
		}
		turn := &wsTurn{id: id, model: model,
			restore: selection.RestoreResponseModel && model != "", linked: upstream.connectionID != "", recorder: turnMetrics}
		mu.Lock()
		if previous := upstream.turns[event.StreamID]; previous != nil {
			finish(previous, true)
		}
		upstream.turns[event.StreamID] = turn
		upstream.latest = turn
		if turn.linked {
			record(id, "request.started", map[string]any{"mode": "through_sseinspector", "protocol": "websocket"}, nil)
		} else {
			record(id, "request.started", map[string]any{"method": "WS", "path": req.URL.RequestURI(),
				"timestamp": time.Now().UTC().Format(time.RFC3339Nano), "upstream": target.String(),
				"headers": req.Header, "mode": "direct_report", "protocol": "websocket"}, nil)
		}
		_, _ = io.Copy(io.Discard, turn.recorder.RequestBody(bytes.NewReader(payload)))
		if !turn.linked {
			record(id, "request.body_chunk", struct{}{}, payload)
			record(id, "request.body_completed", struct{}{}, nil)
			record(id, "response.started", map[string]any{"status": 101, "headers": map[string]string{}}, nil)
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
