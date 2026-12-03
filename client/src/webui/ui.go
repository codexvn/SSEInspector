// Package webui 提供仅通过回环地址访问的客户端管理页面。
package webui

import (
	"context"
	"encoding/json"
	"html/template"
	"net/http"

	"sseinspector/client/src/queue"
)

// Snapshot 是页面可展示的本地配置和队列概况，不包含凭据。
type Snapshot struct {
	Mode    string      `json:"mode"`
	Target  string      `json:"target"`
	SyncURL string      `json:"sync_url"`
	Queue   queue.Stats `json:"queue"`
}

// Handler 将管理页面和状态接口挂在独立路径下；业务代理请求不会进入这里。
type Handler struct {
	Load  func(context.Context) (Snapshot, error)
	Retry func() error
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case (r.URL.Path == "/" || r.URL.Path == "/index.html") && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = page.Execute(w, nil)
	case r.URL.Path == "/api/status" && r.Method == http.MethodGet:
		if h.Load == nil {
			writeError(w, http.StatusServiceUnavailable, "状态接口未配置")
			return
		}
		value, err := h.Load(r.Context())
		if err != nil {
			writeError(w, http.StatusServiceUnavailable, "读取客户端状态失败")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(value)
	case r.URL.Path == "/api/retry" && r.Method == http.MethodPost:
		if h.Retry == nil {
			writeError(w, http.StatusServiceUnavailable, "重试接口未配置")
			return
		}
		if err := h.Retry(); err != nil {
			writeError(w, http.StatusServiceUnavailable, "无法触发同步重试")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		writeError(w, http.StatusNotFound, "页面不存在")
	}
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

var page = template.Must(template.New("client").Parse(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>SSEInspector Client</title>
<style>
:root{font-family:Inter,"Noto Sans SC",system-ui,sans-serif;color:#172033;background:#f4f6fb}*{box-sizing:border-box}
body{margin:0;padding:40px 20px}.shell{max-width:920px;margin:auto}.eyebrow{color:#62708b;font-size:13px;letter-spacing:.08em}
h1{font-size:30px;margin:8px 0 6px}.sub{color:#62708b;margin:0 0 26px}.grid{display:grid;grid-template-columns:repeat(auto-fit,minmax(180px,1fr));gap:14px}
.card{padding:20px;border:1px solid #dfe5f0;border-radius:14px;background:white;box-shadow:0 8px 30px #1720330a}.label{color:#62708b;font-size:13px}.value{font-size:22px;font-weight:650;margin-top:8px;overflow-wrap:anywhere}.wide{grid-column:1/-1}.row{display:flex;align-items:center;justify-content:space-between;gap:16px;margin-top:20px}button{border:0;border-radius:9px;padding:10px 16px;background:#4f5bd5;color:white;cursor:pointer;font:inherit}.hint{color:#62708b;font-size:13px}.error{color:#b42318}.mono{font-family:ui-monospace,SFMono-Regular,Consolas,monospace;font-size:14px}@media(max-width:600px){body{padding:24px 12px}h1{font-size:25px}}
</style></head><body><main class="shell"><div class="eyebrow">SSEInspector Client</div><h1>本机代理状态</h1><p class="sub">只展示非敏感配置与服务端接收前的本地队列数量。</p>
<div class="grid"><section class="card"><div class="label">运行模式</div><div class="value" id="mode">-</div></section><section class="card"><div class="label">待同步请求</div><div class="value" id="requests">-</div></section><section class="card"><div class="label">待同步事件</div><div class="value" id="events">-</div></section><section class="card"><div class="label">待同步正文</div><div class="value" id="bytes">-</div></section>
<section class="card wide"><div class="label">业务目标</div><div class="value mono" id="target">-</div></section><section class="card wide"><div class="label">同步服务</div><div class="value mono" id="sync">-</div></section></div><div class="row"><span class="hint" id="message">每 5 秒刷新</span><button id="retry">立即重试同步</button></div></main>
<script>const $=id=>document.getElementById(id);const fmt=n=>new Intl.NumberFormat('zh-CN').format(n);async function load(){try{const r=await fetch('./api/status',{cache:'no-store'});if(!r.ok)throw 0;const v=await r.json();$('mode').textContent=v.mode;$('requests').textContent=fmt(v.queue.Requests);$('events').textContent=fmt(v.queue.Events);$('bytes').textContent=fmt(v.queue.PayloadBytes)+' 字节';$('target').textContent=v.target;$('sync').textContent=v.sync_url;$('message').textContent='更新于 '+new Date().toLocaleTimeString()}catch{$('message').textContent='状态读取失败';$('message').className='hint error'}}document.getElementById('retry').onclick=async(event)=>{const b=event.currentTarget;b.disabled=true;try{const r=await fetch('./api/retry',{method:'POST'});if(!r.ok)throw 0;await load()}catch{$('message').textContent='无法触发同步重试'}finally{b.disabled=false}};load();setInterval(load,5000)</script></body></html>`))
