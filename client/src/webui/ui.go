// Package webui 提供仅通过回环地址访问的客户端管理页面。
package webui

import (
	"context"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"

	"sseinspector/client/src/config"
	"sseinspector/client/src/queue"
)

// Snapshot 是页面可展示的本地配置和队列概况，不包含凭据。
type Snapshot struct {
	Mode    string      `json:"mode"`
	Target  string      `json:"target"`
	SyncURL string      `json:"sync_url"`
	Queue   queue.Stats `json:"queue"`
}

// SealRequest 描述一次请求头值加密：明文经主密钥加密后，密文绑定到指定规则位置的请求头。
type SealRequest struct {
	RuleIndex   int    `json:"rule_index"`
	HeaderIndex int    `json:"header_index"`
	Name        string `json:"name"`
	Value       string `json:"value"`
}

// SealFunc 使用主密钥加密请求头值，返回可写入配置文件 secret 字段的 JSON 文本。
type SealFunc func(ctx context.Context, index, position int, name string, plaintext []byte) (string, error)

// Handler 将管理页面和状态接口挂在独立路径下；业务代理请求不会进入这里。
type Handler struct {
	Config     string
	SealHeader SealFunc
	Load       func(context.Context) (Snapshot, error)
	Retry      func() error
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
	case r.URL.Path == "/api/config" && r.Method == http.MethodGet:
		if h.Config == "" {
			writeError(w, http.StatusServiceUnavailable, "配置接口未配置")
			return
		}
		edit, err := config.ReadEditable(h.Config)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "读取客户端配置失败")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(edit)
	case r.URL.Path == "/api/config" && r.Method == http.MethodPut:
		if h.Config == "" {
			writeError(w, http.StatusServiceUnavailable, "配置接口未配置")
			return
		}
		// 与配置文件读取保持一致，拒绝未知字段，避免页面提交的拼写错误被静默忽略。
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		var edit config.Editable
		if err := decoder.Decode(&edit); err != nil || decoder.Decode(new(any)) != io.EOF {
			writeError(w, http.StatusBadRequest, "请求体不是合法的配置 JSON")
			return
		}
		if err := config.Update(h.Config, edit); err != nil {
			var validation *config.ValidationError
			if errors.As(err, &validation) {
				writeError(w, http.StatusBadRequest, validation.Message)
				return
			}
			writeError(w, http.StatusBadRequest, "无法保存配置")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/api/seal" && r.Method == http.MethodPost:
		if h.SealHeader == nil {
			writeError(w, http.StatusServiceUnavailable, "加密接口未配置")
			return
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		var request SealRequest
		if err := decoder.Decode(&request); err != nil || request.RuleIndex < 0 || request.HeaderIndex < 0 || request.Name == "" || request.Value == "" {
			writeError(w, http.StatusBadRequest, "加密请求不完整")
			return
		}
		sealed, err := h.SealHeader(r.Context(), request.RuleIndex, request.HeaderIndex, request.Name, []byte(request.Value))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "加密失败")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]string{"secret": sealed})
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
.card{padding:20px;border:1px solid #dfe5f0;border-radius:14px;background:white;box-shadow:0 8px 30px #1720330a}.label{color:#62708b;font-size:13px}.value{font-size:22px;font-weight:650;margin-top:8px;overflow-wrap:anywhere}.wide{grid-column:1/-1}.row{display:flex;align-items:center;justify-content:space-between;gap:16px;margin-top:20px}button{border:0;border-radius:9px;padding:10px 16px;background:#4f5bd5;color:white;cursor:pointer;font:inherit}button:disabled{opacity:.6;cursor:default}.hint{color:#62708b;font-size:13px}.error{color:#b42318}.mono{font-family:ui-monospace,SFMono-Regular,Consolas,monospace;font-size:14px}.form{display:grid;grid-template-columns:repeat(auto-fit,minmax(220px,1fr));gap:14px;margin-top:16px}.form label{display:flex;flex-direction:column;gap:6px;font-size:13px;color:#62708b}.form input,.form select,.form textarea{padding:9px 12px;border:1px solid #dfe5f0;border-radius:8px;font:inherit;background:#fff}.form textarea{font-family:ui-monospace,Consolas,monospace;font-size:13px}.form .wide{grid-column:1/-1}pre.secret{background:#f8f9fd;border:1px dashed #b8c1d9;border-radius:8px;padding:12px;white-space:pre-wrap;overflow-wrap:anywhere;font-size:13px;margin:12px 0 0}@media(max-width:600px){body{padding:24px 12px}h1{font-size:25px}}
</style></head><body><main class="shell"><div class="eyebrow">SSEInspector Client</div><h1>本机代理状态</h1><p class="sub">只展示非敏感配置与服务端接收前的本地队列数量。</p>
<div class="grid"><section class="card"><div class="label">运行模式</div><div class="value" id="mode">-</div></section><section class="card"><div class="label">待同步请求</div><div class="value" id="requests">-</div></section><section class="card"><div class="label">待同步事件</div><div class="value" id="events">-</div></section><section class="card"><div class="label">待同步正文</div><div class="value" id="bytes">-</div></section>
<section class="card wide"><div class="label">业务目标</div><div class="value mono" id="target">-</div></section><section class="card wide"><div class="label">同步服务</div><div class="value mono" id="sync">-</div></section></div><div class="row"><span class="hint" id="message">每 5 秒刷新</span><button id="retry">立即重试同步</button></div>
<section class="card wide" style="margin-top:24px"><h2 style="font-size:18px;margin:0 0 6px">可编辑配置</h2>
<p class="hint">修改后保存到配置文件，重启客户端生效。密钥、队列路径和凭据不在此处修改。</p>
<form id="config" class="form">
<label>运行模式<select name="mode"><option value="direct_report">内网直连上报</option><option value="through_sseinspector">经 SSEInspector 中转</option></select></label>
<label>监听地址<input name="listen" required placeholder="127.0.0.1:28474"></label>
<label>业务目标<input name="target" required placeholder="http://127.0.0.1:8000"></label>
<label>同步服务<input name="sync_url" required placeholder="http://127.0.0.1:3000"></label>
<label>请求压缩<select name="request_compression"><option value="zstd">zstd</option><option value="identity">不压缩</option></select></label>
<label class="wide">模型规则（JSON 数组）<textarea name="rules" rows="10" class="mono" spellcheck="false"></textarea></label>
<div class="row"><span class="hint error" id="config-error"></span><button type="submit" id="save">保存配置</button></div>
</form></section>
<section class="card wide" style="margin-top:24px"><h2 style="font-size:18px;margin:0 0 6px">加密请求头值</h2>
<p class="hint">密文绑定到规则序号和请求头名称，粘贴到对应规则的 headers 项的 secret 字段。同一密文不能挪到其他位置使用。</p>
<form id="seal" class="form">
<label>规则序号（从 0 开始）<input name="rule_index" type="number" min="0" step="1" required value="0"></label>
<label>请求头序号（从 0 开始）<input name="header_index" type="number" min="0" step="1" required value="0"></label>
<label>请求头名称<input name="name" required placeholder="Authorization"></label>
<label class="wide">明文值<input name="value" type="password" required autocomplete="off"></label>
<div class="row"><span class="hint error" id="seal-error"></span><button type="submit" id="seal-button">生成密文</button></div>
<pre class="secret mono" id="sealed" hidden></pre>
</form></section></main>
<script>const $=id=>document.getElementById(id);const fmt=n=>new Intl.NumberFormat('zh-CN').format(n);async function load(){try{const r=await fetch('./api/status',{cache:'no-store'});if(!r.ok)throw 0;const v=await r.json();$('mode').textContent=v.mode;$('requests').textContent=fmt(v.queue.Requests);$('events').textContent=fmt(v.queue.Events);$('bytes').textContent=fmt(v.queue.PayloadBytes)+' 字节';$('target').textContent=v.target;$('sync').textContent=v.sync_url;$('message').textContent='更新于 '+new Date().toLocaleTimeString()}catch{$('message').textContent='状态读取失败';$('message').className='hint error'}}document.getElementById('retry').onclick=async(event)=>{const b=event.currentTarget;b.disabled=true;try{const r=await fetch('./api/retry',{method:'POST'});if(!r.ok)throw 0;await load()}catch{$('message').textContent='无法触发同步重试'}finally{b.disabled=false}};
const form=document.getElementById('config');const err=$('config-error');
async function loadConfig(){try{const r=await fetch('./api/config',{cache:'no-store'});if(!r.ok)throw 0;const c=await r.json();form.mode.value=c.mode||'direct_report';form.listen.value=c.listen||'';form.target.value=c.target||'';form.sync_url.value=c.sync_url||'';form.request_compression.value=c.request_compression||'zstd';form.rules.value=JSON.stringify(c.rules||[],null,2)}catch{err.textContent='配置读取失败'}}
form.onsubmit=async(e)=>{e.preventDefault();err.textContent='';const b=$('save');b.disabled=true;try{let rules;try{rules=JSON.parse(form.rules.value||'[]')}catch{throw new Error('模型规则不是合法的 JSON 数组')}const body={version:1,mode:form.mode.value,listen:form.listen.value,target:form.target.value,sync_url:form.sync_url.value,request_compression:form.request_compression.value,rules};const r=await fetch('./api/config',{method:'PUT',headers:{'content-type':'application/json'},body:JSON.stringify(body)});if(!r.ok){const j=await r.json().catch(()=>({}));throw new Error(j.error||'保存失败')}err.textContent='';$('message').textContent='已保存，重启客户端后生效'}catch(x){err.textContent=x.message||'保存失败'}finally{b.disabled=false}};
const seal=document.getElementById('seal');const sealErr=$('seal-error');const sealed=$('sealed');
seal.onsubmit=async(e)=>{e.preventDefault();sealErr.textContent='';sealed.hidden=true;sealed.textContent='';const b=$('seal-button');b.disabled=true;try{const body={rule_index:Number(seal.rule_index.value),header_index:Number(seal.header_index.value),name:seal.name.value,value:seal.value.value};const r=await fetch('./api/seal',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify(body)});const j=await r.json().catch(()=>({}));if(!r.ok)throw new Error(j.error||'加密失败');sealed.textContent=j.secret;sealed.hidden=false;seal.value.value='';$('message').textContent='密文已生成，点击密文可复制'}catch(x){sealErr.textContent=x.message||'加密失败'}finally{b.disabled=false}};
sealed.onclick=async()=>{try{await navigator.clipboard.writeText(sealed.textContent);$('message').textContent='已复制到剪贴板'}catch{$('message').textContent='复制失败，请手动选择密文'}};
load();loadConfig();setInterval(load,5000)</script></body></html>`))
