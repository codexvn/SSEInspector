// Package webui 提供仅通过回环地址访问的客户端管理页面。
package webui

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"net/http"
	"os"

	"sseinspector/client/src/config"
	"sseinspector/client/src/queue"
)

// 组件构建自 SSEInspector 前端，随客户端二进制分发。
//
//go:embed assets/compression.js
var compressionJS []byte

//go:embed assets/compression.css
var compressionCSS []byte

// Snapshot 是页面可展示的队列概况，不包含凭据。
type Snapshot struct {
	Queue queue.Stats `json:"queue"`
	Sync  SyncStatus  `json:"sync"`
}

// SyncStatus 只包含同步状态和安全的错误摘要，不包含凭据或请求数据。
type SyncStatus struct {
	State  string `json:"state"`
	Since  string `json:"since,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// Handler 将管理页面和状态接口挂在独立路径下；业务代理请求不会进入这里。
type Handler struct {
	Config string
	// Secrets 用于在保存配置时加密令牌和请求头，并在读取时回显请求头名称。
	Secrets config.SecretCodec
	Load    func(context.Context) (Snapshot, error)
	Retry   func() error
	// Apply 在配置写回后立即让新配置生效；失败时页面还原文件并保留运行中的配置。
	Apply   func() error
	OnError func(error)
}

func (h Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/assets/compression.js" && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(compressionJS)
	case r.URL.Path == "/assets/compression.css" && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		_, _ = w.Write(compressionCSS)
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
		edit, err := config.ReadEditable(h.Config, h.Secrets)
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
		previous, readErr := os.ReadFile(h.Config)
		if readErr != nil {
			previous = nil
		}
		if err := config.Update(r.Context(), h.Config, edit, h.Secrets); err != nil {
			var validation *config.ValidationError
			// 只有用户提交的内容不合法才返回 400；文件读写失败属于服务端问题。
			if errors.As(err, &validation) {
				writeError(w, http.StatusBadRequest, validation.Message)
				return
			}
			writeError(w, http.StatusInternalServerError, "无法保存配置")
			return
		}
		if h.Apply != nil {
			if err := h.Apply(); err != nil {
				if previous != nil {
					_ = os.WriteFile(h.Config, previous, 0o600)
				}
				writeError(w, http.StatusConflict, "配置未能生效，已还原："+err.Error())
				return
			}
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
<title>SSEInspector 客户端</title><link rel="stylesheet" href="./assets/compression.css"><script src="./assets/compression.js"></script>
<style>
:root{font-family:Inter,"Noto Sans SC",system-ui,sans-serif;color:#172033;background:#f4f6fa;--muted:#66738a;--soft:#8a96aa;--line:#e3e8f0;--primary:#515bd4;--primary-soft:#eef0ff;--surface:#fff;--green:#12805c;--green-soft:#e9f7f1;--amber:#85500e;--amber-soft:#fff5e7;--border:#e3e8f0;--text-primary:#172033;--text-secondary:#48546a;--text-muted:#66738a;--bg-inset:#f4f6fa;--accent:#515bd4;--font-mono:ui-monospace,Consolas,monospace}*{box-sizing:border-box}
body{margin:0;padding:26px 24px 96px}.shell{max-width:1160px;margin:auto}.brandbar{display:flex;align-items:center;justify-content:space-between;margin-bottom:30px}.brand{display:flex;align-items:center;gap:11px}.brand-icon{display:grid;place-items:center;width:38px;height:38px;border-radius:12px;background:#5146ce;color:#fff;font-weight:750}.brand-name{font-size:15px;font-weight:730}.brand-label{font-size:12px;color:var(--muted);margin-top:2px}.page-head{display:flex;justify-content:space-between;align-items:flex-end;gap:20px;margin-bottom:20px}.eyebrow{margin:0 0 7px;color:var(--primary);font-size:12px;font-weight:650;letter-spacing:.06em}h1{font-size:27px;line-height:1.25;letter-spacing:-.03em;margin:0 0 7px}.sub{color:var(--muted);margin:0;font-size:14px}.status-pill{display:inline-flex;align-items:center;gap:8px;padding:7px 11px;border:1px solid #d9ebe2;border-radius:999px;background:#f5fbf8;color:var(--green);font-size:12px;white-space:nowrap}.status-dot{width:8px;height:8px;border-radius:50%;background:#98a2b3}.status-pill.online .status-dot{background:#18a873}.status-pill.offline{border-color:#f0d3d3;background:#fff8f8;color:#b42318}.status-pill.offline .status-dot{background:#d14343}
.workspace{display:grid;grid-template-columns:minmax(0,1fr) 280px;gap:18px;align-items:start}.main-column{min-width:0}.panel{padding:20px;border:1px solid var(--line);border-radius:15px;background:var(--surface);box-shadow:0 8px 28px #17203308;margin-bottom:15px}.section-head{display:flex;justify-content:space-between;align-items:flex-start;gap:16px;margin-bottom:16px}.section-head h2,.routes-head h2,.summary h2{font-size:16px;margin:0 0 5px;letter-spacing:-.02em}.section-head p{color:var(--muted);font-size:12px;line-height:1.5;margin:0}.restart-note{padding:6px 10px;border-radius:8px;background:#f7f8fc;color:var(--muted);font-size:11px;white-space:nowrap}.mode-grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:10px}.mode-card{display:flex;align-items:flex-start;gap:10px;padding:13px;border:1px solid var(--line);border-radius:11px;cursor:pointer}.mode-card.selected{border-color:#a7afff;background:var(--primary-soft)}.mode-card input{width:16px;height:16px;flex:none;margin:2px 0 0;accent-color:var(--primary)}.mode-card strong{display:block;font-size:13px}.mode-card small{display:block;margin-top:4px;color:var(--muted);font-size:11px;line-height:1.45}.setting-grid{display:grid;grid-template-columns:1fr 1fr;gap:12px;margin-top:14px}.field{display:flex;flex-direction:column;gap:6px;min-width:0}.field>span,.field>label{font-size:12px;font-weight:620;color:#48546a}.field input,.field select{height:39px;width:100%;padding:0 10px;border:1px solid #d8deea;border-radius:8px;font:inherit;font-size:12px;background:#fff;color:#172033}.field input:focus,.field select:focus{outline:3px solid #dfe2ff;border-color:#929cf2}.field input::placeholder{color:#98a2b3}.field input[type=checkbox]{height:16px;width:16px;padding:0;accent-color:var(--primary)}.alias-toggle{display:flex!important;flex-direction:row!important;align-items:center;gap:7px!important;font-size:11px!important;color:#48546a}.mono{font-family:ui-monospace,SFMono-Regular,Consolas,monospace}.help{font-size:11px;color:var(--soft);line-height:1.45}.notice{display:flex;gap:10px;padding:11px 12px;border:1px solid #f2dfbd;background:var(--amber-soft);border-radius:10px;color:var(--amber);font-size:11px;line-height:1.5;margin-bottom:15px}.notice-icon{display:grid;place-items:center;width:18px;height:18px;border-radius:50%;flex:none;background:#f0d8ae;color:#895613;font-weight:750}.notice strong{font-size:11px}
button{border:0;border-radius:8px;padding:9px 12px;background:var(--primary);color:white;cursor:pointer;font:inherit;font-size:12px;font-weight:650}button.secondary,.tiny{background:#fff;border:1px solid var(--line);color:#465268}button:disabled{opacity:.46;cursor:default}button:focus-visible,input:focus-visible,select:focus-visible{outline:3px solid #c7ccff;outline-offset:2px}.routes-head{display:flex;justify-content:space-between;align-items:center;gap:12px;margin-bottom:12px}.routes-head h2{margin:0}.route-count{color:var(--muted);font-size:11px;font-weight:400;margin-left:7px}.add-rule{background:#fff;border:1px solid #cbd1f9;color:#414bbb}.rule-card{border:1px solid var(--line);border-radius:11px;margin:10px 0;overflow:hidden}.rule-head{display:flex;align-items:center;justify-content:space-between;gap:10px;padding:10px 12px;background:#fafbfe;border-bottom:1px solid var(--line)}.rule-title{display:flex;align-items:center;gap:8px;min-width:0;font-size:12px;font-weight:680}.rule-title-text{overflow:hidden;text-overflow:ellipsis;white-space:nowrap}.rule-number{font-size:10px;color:var(--muted);font-variant-numeric:tabular-nums}.rule-badge{border-radius:999px;padding:4px 7px;font-size:10px;font-weight:650;color:var(--green);background:var(--green-soft)}.rule-badge.off{background:#f1f3f6;color:#687386}.rule-actions{display:flex;align-items:center;gap:5px;flex:none}.tiny{padding:4px 7px;font-size:11px}.tiny.delete{color:#9f3541}.rule-body{padding:13px}.required-mark{font-weight:500;color:#b42318;font-size:10px}.header-row{display:grid;grid-template-columns:minmax(0,1fr) minmax(0,1fr) auto;gap:8px;margin-bottom:8px;align-items:center}.header-row input{height:36px;width:100%;padding:0 10px;border:1px solid #d8deea;border-radius:8px;font-size:12px;background:#fff;color:#172033}.header-row input:focus{outline:3px solid #dfe2ff;border-color:#929cf2}.rule-fields{display:grid;grid-template-columns:1fr 1fr;gap:11px 12px}.alias-toggle{display:flex;align-items:center;gap:7px;font-size:11px;color:#48546a}.alias-toggle input{width:16px;height:16px;flex:none;margin:0;accent-color:var(--primary)}.destination{border-top:1px solid #edf0f5;margin-top:12px;padding-top:11px}.destination-title{font-size:12px;font-weight:650;margin-bottom:9px}.destination-grid{display:grid;grid-template-columns:1fr 1fr;gap:10px}.compression-row{display:grid;grid-template-columns:minmax(210px,1fr) 1fr;align-items:end;gap:12px;margin-top:11px;padding:10px;background:#f8f9fc;border:1px solid #edf0f5;border-radius:9px}.compression-note{font-size:10px;line-height:1.45;color:var(--muted);padding-bottom:2px}.editor-note{margin:11px 0 0;font-size:11px;color:var(--muted);line-height:1.5}.error{color:#b42318}.summary{position:sticky;top:16px;padding:17px}.summary h2{font-size:14px;margin-bottom:10px}.summary-row{display:flex;justify-content:space-between;align-items:center;gap:8px;padding:9px 0;border-top:1px solid #edf0f5;font-size:11px}.summary-row span{color:var(--muted)}.summary-row strong{font-size:12px;text-align:right}.summary-note{margin-top:10px;padding:10px;border-radius:8px;background:#f6f7fb;color:var(--muted);font-size:10px;line-height:1.5}.summary-actions{display:flex;flex-direction:column;gap:5px;margin-top:12px}.message{font-size:10px;color:var(--muted);line-height:1.4}#retry-help{display:block;color:var(--soft)}.savebar{position:fixed;z-index:5;left:0;right:0;bottom:0;display:flex;align-items:center;justify-content:space-between;gap:14px;padding:10px max(20px,calc((100vw - 1160px)/2 + 20px));border-top:1px solid var(--line);background:#ffffffed;backdrop-filter:blur(10px)}.save-status{font-size:11px;color:var(--muted)}.save-status strong{color:#a45b0a;font-weight:650}.save-actions{display:flex;gap:7px}.save-error{font-size:11px;color:#b42318;margin-right:auto}[hidden]{display:none!important}

@media(max-width:900px){.workspace{grid-template-columns:1fr}.summary{position:static;order:2}.summary-grid{display:grid;grid-template-columns:1fr 1fr;gap:0 14px}.summary h2,.summary-note,.summary-actions{grid-column:1/-1}}
.field-wide{grid-column:1/-1}.icon-edit{margin-left:-2px;padding:2px 5px;border:1px solid transparent;border-radius:6px;background:transparent;color:#8a93a6;font-size:12px;line-height:1;cursor:pointer}.icon-edit:hover{background:#eef0f9;border-color:#d5d9f5;color:#414bbb}.rule-title-input{height:26px;min-width:150px;max-width:320px;padding:0 6px;border:1px solid #929cf2;border-radius:6px;font:inherit;font-size:12px;background:#fff;color:#172033}
@media(max-width:620px){body{padding:18px 13px 84px}.brandbar{margin-bottom:22px}.page-head{align-items:flex-start}.workspace{gap:10px}.panel{padding:15px;margin-bottom:11px}.section-head{flex-direction:column}.restart-note{white-space:normal}.mode-grid,.setting-grid,.rule-fields,.destination-grid{grid-template-columns:1fr}.compression-row{grid-template-columns:1fr}.rule-actions{gap:3px}.tiny{padding:4px 6px}.savebar{padding:9px 12px}.save-status{max-width:43%}.save-actions{gap:5px}.save-actions button{padding:8px 9px}}
.route-layout{display:grid;grid-template-columns:minmax(190px,240px) minmax(0,1fr);gap:16px;align-items:start}#rules-tree{border:1px solid var(--line);border-radius:11px;padding:8px;min-width:0}#rules-list{min-width:0}#rules-list .rule-card{margin:0}.tree-group+.tree-group{margin-top:6px;padding-top:6px;border-top:1px solid #eef1f7}.tree-prefix{position:relative;padding:10px 8px 5px 10px;font-size:12px;font-weight:650;overflow-wrap:anywhere}.tree-prefix::after{content:"";position:absolute;left:10px;top:calc(100% - 1px);height:7px;border-left:1px solid #d7dde9}.tree-children{position:relative;margin:2px 0 0 10px;padding-left:13px;border-left:1px solid #d7dde9}.tree-children>*{position:relative}.tree-children>.tree-node::before,.tree-children>.tree-section::before,.tree-children>.tiny::before{content:"";position:absolute;left:-13px;top:50%;width:10px;border-top:1px solid #d7dde9}.tree-children>.tiny::before{border-top-style:dashed}.tree-section{padding:10px 0 3px;font-size:12px;font-weight:650;color:#48546a}.tree-node{width:100%;display:flex;align-items:center;gap:8px;text-align:left;background:transparent;color:#465268;padding:10px 8px 10px 6px;font-weight:500}.tree-node:hover{background:#f3f4fa}.tree-node.selected{background:var(--primary-soft);color:#414bbb}.tree-index{font-size:10px;color:var(--muted)}.tree-label{min-width:0;overflow-wrap:anywhere}.tree-off{margin-left:auto;font-size:10px;color:var(--muted)}.tree-empty{margin:8px}@media(max-width:620px){.route-layout{grid-template-columns:1fr}}
</style></head><body><div class="shell">
<div class="brandbar"><div class="brand"><div class="brand-icon" aria-hidden="true">SI</div><div><div class="brand-name">SSEInspector</div><div class="brand-label">客户端代理</div></div></div><span class="status-pill" id="connection-state"><span class="status-dot"></span><span id="connection-label">正在连接</span></span></div>
<header class="page-head"><div><div class="eyebrow">代理配置</div><h1>请求转发</h1><p class="sub">维护上游服务，并按路径前缀、模型名称或路径指定转发目标。</p></div></header>
<div class="workspace"><form id="config" class="main-column" novalidate>
<section class="panel" aria-labelledby="mode-heading"><div class="section-head"><div><h2 id="mode-heading">代理地址</h2></div><span class="restart-note">保存后立即生效</span></div>
<div class="setting-grid"><label class="field"><span>本机代理地址</span><input name="listen" required class="mono" placeholder="127.0.0.1:28474"></label></div></section>
<section class="panel" aria-labelledby="access-heading"><div class="routes-head"><div><h2 id="access-heading">访问密钥</h2></div><button class="add-rule" type="button" id="add-access">＋ 添加密钥</button></div><div id="access-list"></div><p class="editor-note">调用方连接本机代理时必须携带其中一把密钥（Authorization: Bearer）。至少配置一把；未配置时所有代理请求都会被拒绝。</p></section>
<section class="panel" aria-labelledby="upstreams-heading"><div class="routes-head"><h2 id="upstreams-heading">上游服务</h2><button class="add-rule" type="button" id="add-upstream">＋ 添加上游</button></div><div id="upstreams-list"></div></section>
<section class="panel" aria-labelledby="routes-heading"><div class="routes-head"><div><h2 id="routes-heading">转发规则 <span class="route-count" id="rule-count">0 条规则</span></h2></div><button class="add-rule" type="button" id="add-rule">＋ 新建前缀</button></div><div class="route-layout"><nav id="rules-tree" aria-label="转发规则"></nav><div id="rules-list"></div></div><p class="editor-note">按前缀分组，前缀内先匹配具体节点，「/* 默认路由」最后兜底；未命中时返回 404。</p><p class="error help" id="route-error" role="alert"></p></section>
</form>
<aside class="panel summary" aria-labelledby="summary-heading"><h2 id="summary-heading">运行概况</h2><div class="summary-grid"><div class="summary-row"><span>同步状态</span><strong id="sync-state">—</strong></div><div class="summary-row"><span>待同步请求</span><strong id="requests">—</strong></div><div class="summary-row"><span>待同步事件</span><strong id="events">—</strong></div><div class="summary-row"><span>待同步数据</span><strong id="bytes">—</strong></div></div><div class="summary-note" id="sync-detail">正在读取同步状态。</div><div class="summary-actions"><span class="message" id="message" role="status" aria-live="polite">状态每 5 秒自动刷新</span><small class="help" id="retry-help" hidden>当前没有可重试的同步事件；待同步事件生成后即可重试。</small><button class="secondary" id="retry" type="button" disabled>立即重试同步</button></div></aside></div></div>
<footer class="savebar"><div class="save-status"><strong id="unsaved" hidden>更改尚未保存，保存后立即生效</strong></div><span class="save-error help" id="config-error" role="alert"></span><div class="save-actions"><button class="secondary" id="reset" type="button" disabled>还原</button><button type="submit" id="save" form="config" disabled>保存配置</button></div></footer>
<script>
const $=id=>document.getElementById(id);
const fmt=n=>new Intl.NumberFormat('zh-CN').format(n);
const form=document.getElementById('config');
const err=$('config-error');
const rulesList=$('rules-list');
let selectedRuleId='';
let selectedPrefix=null;
let rules=[];
let upstreams=[];
let accessKeys=[];
let savedDraft='';
let isDirty=false;

function escapeHtml(value){
  return String(value??'').replace(/[&<>"']/g,character=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[character]));
}

function draftSnapshot(){
  return JSON.stringify({listen:form.elements.listen.value,upstreams,rules});
}

function configPayload(){
  return {version:3,listen:form.elements.listen.value,upstreams,rules,access_keys:accessKeys};
}

function updateSaveState(){
  const draft=draftSnapshot();
  isDirty=Boolean(savedDraft)&&draft!==savedDraft;
  $('save').disabled=!isDirty;
  $('reset').disabled=!isDirty;
  $('unsaved').hidden=!isDirty;
}

function stableId(){return crypto.randomUUID()}
function ensureStableIds(rule){
  if(!rule.id)rule.id=stableId();
  if(rule.upstream_id&&rule.target)rule.target='';
}
let compressionUnmount=[];
// headerRows 生成一个上游的请求头编辑行；值只显示是否已保存，不回显明文。
function headerRows(upstream,index){
  const rows=(upstream.headers||[]).map((header,headerIndex)=>{
    const placeholder=header.has_value?'已保存，留空保持不变':'值';
    return '<div class="header-row" data-header-index="'+headerIndex+'">'+
      '<input data-header-field="name" class="mono" value="'+escapeHtml(header.name||'')+'" placeholder="请求头名称" aria-label="请求头名称">'+
      '<input data-header-field="value" class="mono" type="password" autocomplete="new-password" value="" placeholder="'+placeholder+'" aria-label="请求头值">'+
      '<button type="button" class="tiny delete" data-remove-header>删除</button></div>';
  }).join('');
  return '<div data-headers-index="'+index+'">'+rows+'</div><button type="button" class="tiny" data-add-header>＋ 添加请求头</button>';
}
// renderAccessKeys 渲染访问密钥卡片；已保存的令牌只显示“已设置”，不回显。
function renderAccessKeys(){
  if(!accessKeys.length){
    $('access-list').innerHTML='<p class="editor-note" role="alert">尚未配置访问密钥，代理请求会被拒绝。请添加一把密钥并保存。</p>';
    return;
  }
  $('access-list').innerHTML=accessKeys.map((key,index)=>
    '<article class="rule-card" data-access-index="'+index+'"><header class="rule-head"><div class="rule-title"><span class="rule-number">'+String(index+1).padStart(2,'0')+'</span><span class="rule-title-text">'+escapeHtml(key.name||'未命名密钥')+'</span>'+(key.has_token?'<span class="rule-badge">已设置</span>':'')+'</div><div class="rule-actions"><button type="button" class="tiny delete" data-remove-access>删除</button></div></header><div class="rule-body"><div class="rule-fields">'+
    '<label class="field"><span>名称</span><input data-access-field="name" value="'+escapeHtml(key.name||'')+'" placeholder="例如 Codex"></label>'+
    '<label class="field"><span>令牌</span><input data-access-field="token" type="password" autocomplete="new-password" value="" placeholder="'+(key.has_token?'已保存，留空保持不变':'填写调用方使用的密钥')+'"></label>'+
    '</div></div></article>').join('');
}

function renderUpstreams(){
  compressionUnmount.forEach(unmount=>unmount());
  compressionUnmount=[];
  const cards=upstreams.map((upstream,index)=>{
    const tokenPlaceholder=upstream.has_auth_token?'已保存，留空保持不变':'必填，仅保存密文';
    return '<article class="rule-card" data-upstream-index="'+index+'"><header class="rule-head"><div class="rule-title"><span class="rule-number">'+String(index+1).padStart(2,'0')+'</span><span class="rule-title-text">'+escapeHtml(upstream.name||'未命名上游')+'</span></div><div class="rule-actions"><button type="button" class="tiny delete" data-remove-upstream>删除</button></div></header><div class="rule-body"><div class="rule-fields">'+
      '<label class="field"><span>别名</span><input data-upstream-field="name" value="'+escapeHtml(upstream.name||'')+'" placeholder="例如 模型服务"></label>'+
      '<label class="field"><span>地址</span><input data-upstream-field="url" class="mono" value="'+escapeHtml(upstream.url||'')+'" placeholder="https://example.com"></label>'+
      '<div class="field field-wide"><span>客户端标识</span><label class="alias-toggle"><input data-upstream-field="hide_chain_headers" type="checkbox" '+(upstream.hide_chain_headers?'checked':'')+'>隐藏客户端标识头（X-Ssei-*）</label><span class="help" data-identity-hint '+(upstream.hide_chain_headers?'':'hidden')+'>开启后转发请求不带 X-Ssei-* 链路头，第三方上游看不到本机客户端。转发到 SSEInspector 时不要开启：那样服务端和本机都会各记录一次，列表里会出现两条。</span></div>'+'</div><details><summary>认证 <span data-auth-summary>'+escapeHtml(upstream.has_auth_token?'已设置':'未设置 · 必填')+'</span></summary><div class="rule-fields">'+
      '<label class="field"><span>认证方案</span><input data-upstream-field="auth_scheme" class="mono" value="'+escapeHtml(upstream.auth_scheme||'')+'" placeholder="Bearer（默认）"></label>'+
      '<label class="field"><span>令牌（Token）</span><input data-upstream-field="auth_token" type="password" autocomplete="new-password" value="" placeholder="'+tokenPlaceholder+'"></label>'+
      '</div></details><details><summary>请求头 <span>'+(upstream.headers||[]).length+' 项</span></summary>'+headerRows(upstream,index)+'</details>'+
      '<details><summary>压缩设置 <span data-compression-summary>'+escapeHtml(compressionSummary(upstream))+'</span></summary><div data-compression-index="'+index+'"></div></details></div></article>';
  }).join('');
  $('upstreams-list').innerHTML=cards;
  upstreams.forEach((upstream,index)=>{
    const element=$('upstreams-list').querySelector('[data-compression-index="'+index+'"]');
    if(!element)return;
    compressionUnmount.push(window.mountSSEICompression(element,{request:!upstream.request_compression||upstream.request_compression==='identity'?null:upstream.request_compression,response:upstream.response_compression||[],returnCompressed:!!upstream.return_compressed,websocket:!!upstream.websocket_compression},value=>{
      upstream.request_compression=value.request||'identity';upstream.response_compression=value.response;upstream.return_compressed=value.returnCompressed;upstream.websocket_compression=!!value.websocket;
      const summary=element.closest('details')?.querySelector('[data-compression-summary]');
      if(summary)summary.textContent=compressionSummary(upstream);
      updateSaveState();
    }));
  });
}
// compressionSummary 与服务端规则卡片一致：展示请求压缩方式与响应协商算法。
// upstreamUrl 返回规则所选上游的地址，让卡片直接显示请求最终会去哪里。
function upstreamUrl(id){
  const upstream=upstreams.find(item=>item.id===id);
  return upstream?(upstream.url||'未填写地址'):'未选择上游';
}
function compressionSummary(upstream){
  const request=upstream.request_compression&&upstream.request_compression!=='identity'?upstream.request_compression:'请求透传';
  const response=upstream.response_compression&&upstream.response_compression.length?upstream.response_compression.join(' / '):'不主动协商';
  return request+' · 响应 '+response;
}
// ruleSummary 生成规则卡片的标题摘要，让列表在不展开的情况下也能看出这条规则匹配什么。
function ruleSummary(rule){
  const conditions=[];
  if(rule.prefix)conditions.push(rule.prefix);
  if(rule.path_pattern)conditions.push('路径 '+rule.path_pattern);
  else if(rule.model_pattern)conditions.push(rule.model_pattern);
  const base=conditions.length?conditions.join(' · '):'未填写匹配条件';
  return rule.target_alias?rule.target_alias+' · '+base:base;
}
// 树按前缀分组展示；存储顺序保持不变，默认路由在解析时始终最后。
function renderRuleTree(){
  const prefixes=[...new Set(rules.map(rule=>rule.prefix))];
  $('rules-tree').innerHTML=prefixes.map(prefix=>{
    const items=rules.map((rule,index)=>({rule,index})).filter(item=>item.rule.prefix===prefix);
    const node=({rule,index})=>{
      const label=rule.target_alias||(rule.path_pattern?(rule.path_pattern==='/*'?'/* 默认路由':'路径 '+rule.path_pattern):rule.model_pattern||'未填写模型名称');
      return '<button type="button" class="tree-node '+(rule.id===selectedRuleId?'selected':'')+'" data-select-rule="'+index+'"><span class="tree-index">'+String(index+1).padStart(2,'0')+'</span><span class="tree-label">'+escapeHtml(label)+'</span>'+(rule.enabled?'':'<span class="tree-off">已停用</span>')+'</button>';
    };
    return '<div class="tree-group"><div class="tree-prefix"><button type="button" class="tiny" data-select-prefix="'+escapeHtml(prefix)+'">'+escapeHtml(prefix||'未填写前缀')+'</button></div><div class="tree-children"><div class="tree-section">模型</div>'+items.filter(item=>!item.rule.path_pattern).map(node).join('')+'<button type="button" class="tiny" data-add-model="'+escapeHtml(prefix)+'">＋ 模型</button><div class="tree-section">路径</div>'+items.filter(item=>item.rule.path_pattern).map(node).join('')+'<button type="button" class="tiny" data-add-path="'+escapeHtml(prefix)+'">＋ 路径</button></div></div>';
  }).join('')||'<p class="help tree-empty">暂无前缀</p>';
}
function renderRules(){
  if(!rules.some(rule=>rule.id===selectedRuleId))selectedRuleId=rules[0]?.id||'';
  renderRuleTree();
  if(selectedPrefix!==null){
    rulesList.innerHTML='<article class="rule-card"><header class="rule-head"><strong>前缀配置</strong></header><div class="rule-body"><label class="field"><span>路径前缀</span><input class="mono" data-prefix-value value="'+escapeHtml(selectedPrefix)+'"></label><button type="button" class="tiny" data-save-prefix>更新前缀</button></div></article>';
    $('rule-count').textContent=rules.length+' 条规则';updateSaveState();return;
  }
  rulesList.innerHTML=rules.map((rule,index)=>{
    const kind=rule.path_pattern?'path':'model';
    return '<article class="rule-card" data-rule-index="'+index+'" '+(rule.id===selectedRuleId?'':'hidden')+'><header class="rule-head"><div class="rule-title"><span class="rule-number">'+String(index+1).padStart(2,'0')+'</span><span class="rule-title-text">'+escapeHtml(ruleSummary(rule))+'</span><button type="button" class="icon-edit" data-action="rename-rule" title="重命名规则" aria-label="重命名规则">✎</button><span class="rule-badge '+(rule.enabled?'':'off')+'" data-enabled-label>'+(rule.enabled?'已启用':'已停用')+'</span></div><div class="rule-actions"><label class="alias-toggle"><input data-field="enabled" type="checkbox" '+(rule.enabled?'checked':'')+'>启用</label><button type="button" class="tiny" data-action="move-up" aria-label="上移规则" '+(index===0?'disabled':'')+'>↑</button><button type="button" class="tiny" data-action="move-down" aria-label="下移规则" '+(index===rules.length-1?'disabled':'')+'>↓</button><button type="button" class="tiny delete" data-action="remove-rule">删除</button></div></header>'+
      '<div class="rule-body"><div class="rule-fields">'+
      '<div class="field"><span>路径前缀</span><span class="mono">'+escapeHtml(rule.prefix||'')+'</span></div>'+
      '<label class="field"><span>上游服务</span><select data-field="upstream_id"><option value="">请选择上游</option>'+upstreams.map(upstream=>'<option value="'+escapeHtml(upstream.id)+'" '+(rule.upstream_id===upstream.id?'selected':'')+'>'+escapeHtml(upstream.name||'未命名上游')+'</option>').join('')+'</select><span class="help mono" data-target-hint>'+escapeHtml(upstreamUrl(rule.upstream_id))+'</span></label>'+
      '<label class="field"><span>匹配方式</span><select data-field="rule_kind"><option value="model"'+(kind==='model'?' selected':'')+'>按模型名称</option><option value="path"'+(kind==='path'?' selected':'')+'>按路径</option></select></label>'+
      (kind==='path'
        ?'<label class="field"><span>匹配路径 <span class="required-mark">必填</span></span><input data-field="path_pattern" required class="mono" value="'+escapeHtml(rule.path_pattern||'')+'" placeholder="/v1/models 或 /static/*"><span class="help">填写去除前缀后的路径。</span></label>'
        :'<div class="field"><label for="model-pattern-'+index+'">请求中的模型名称（正则表达式） <span class="required-mark">必填</span></label><input id="model-pattern-'+index+'" data-field="model_pattern" required class="mono" value="'+escapeHtml(rule.model_pattern||'')+'" placeholder="例如 gpt-.*"></div>')+
      (kind==='path'?'':'<div class="field field-wide"><label for="model-alias-'+index+'">实际请求的模型名称</label><input id="model-alias-'+index+'" data-field="model_rewrite" class="mono" value="'+escapeHtml(rule.model_rewrite||'')+'" placeholder="留空则不改写"><label class="alias-toggle"><input data-field="restore_response_model" type="checkbox" '+(rule.restore_response_model?'checked':'')+'>响应回填原模型名</label></div>')+
      '</div></div></article>';
  }).join('');
  $('rule-count').textContent=rules.length+' 条规则';
  updateSaveState();
}

function updateRuleField(event){
  const index=Number(event.target.closest('[data-rule-index]')?.dataset.ruleIndex);
  const field=event.target.dataset.field;
  if(!Number.isInteger(index)||!field||!rules[index])return;
  if(field==='rule_kind'){
    // 两类规则互斥：切换时清掉另一类条件，避免保存出无法解释的配置。
    if(event.target.value==='path'){
      rules[index].path_pattern=rules[index].path_pattern||'/*';
      rules[index].model_pattern='';
      rules[index].model_rewrite='';
      rules[index].rewrite_model=false;
      rules[index].restore_response_model=false;
    }else{
      rules[index].path_pattern='';
    }
    renderRules();updateSaveState();return;
  }
  if(field==='upstream_id'){
    rules[index].upstream_id=event.target.value;
    rules[index].target='';
    rules[index].force_compression=false;
    const hint=event.target.closest('[data-rule-index]').querySelector('[data-target-hint]');
    if(hint)hint.textContent=upstreamUrl(rules[index].upstream_id);
    updateSaveState();return;
  }
  else rules[index][field]=event.target.type==='checkbox'?event.target.checked:event.target.value;
  if(field==='model_rewrite')rules[index].rewrite_model=Boolean(event.target.value);
  if(field==='model_pattern'||field==='path_pattern'||field==='prefix'){
    const title=event.target.closest('[data-rule-index]').querySelector('.rule-title-text');
    title.textContent=ruleSummary(rules[index]);
  }
  if(field==='enabled'){
    const badge=event.target.closest('[data-rule-index]').querySelector('[data-enabled-label]');
    badge.textContent=rules[index].enabled?'已启用':'已停用';
    badge.classList.toggle('off',!rules[index].enabled);
  }
  renderRuleTree();
  updateSaveState();
}

function formatBytes(value){
  let amount=Math.max(0,Number(value)||0);
  const units=['字节','KiB','MiB','GiB','TiB'];
  let unit=0;
  while(amount>=1024&&unit<units.length-1){amount/=1024;unit++}
  return (unit===0?fmt(amount):new Intl.NumberFormat('zh-CN',{maximumFractionDigits:1}).format(amount))+' '+units[unit];
}

async function load(){
  try{
    const response=await fetch('./api/status',{cache:'no-store'});
    if(!response.ok)throw new Error('status');
    const value=await response.json();
    $('requests').textContent=fmt(value.queue.Requests);
    $('events').textContent=fmt(value.queue.Events);
    $('bytes').textContent=formatBytes(value.queue.PayloadBytes);
    const sync=value.sync||{};
    const stateNames={starting:'正在启动',syncing:'正在同步',checking:'正在检查连接',connected:'连接正常',failed:'同步失败',stopped:'同步已停止'};
    $('sync-state').textContent=stateNames[sync.state]||'未知';
    const since=sync.since?'（自 '+new Date(sync.since).toLocaleTimeString()+'）':'';
    $('sync-detail').textContent=sync.reason||(sync.state==='syncing'?'正在等待同步请求完成'+since:sync.state==='checking'?'正在等待心跳响应'+since:'请求转发不依赖同步队列是否为空。');
    $('retry').disabled=value.queue.Events===0&&sync.state!=='failed'&&sync.state!=='stopped';
    $('retry-help').hidden=!(value.queue.Requests>0&&value.queue.Events===0);
    $('connection-state').className='status-pill online';
    $('connection-label').textContent='客户端在线';
    $('message').textContent='状态更新于 '+new Date().toLocaleTimeString();
    $('message').className='message';
  }catch{
    $('connection-state').className='status-pill offline';
    $('connection-label').textContent='连接不可用';
    $('retry-help').hidden=true;
    $('message').textContent='无法读取代理状态，请检查客户端进程。';
    $('message').className='message error';
  }
}

$('retry').onclick=async event=>{
  const button=event.currentTarget;
  button.disabled=true;
  try{
    const response=await fetch('./api/retry',{method:'POST'});
    if(!response.ok)throw new Error('retry');
    $('message').textContent='已请求重新同步待发送记录。';
    await load();
  }catch{$('message').textContent='暂时无法启动同步，请稍后重试。';$('message').className='message error'}
  finally{button.disabled=false}
};

async function loadConfig(){
  try{
    const response=await fetch('./api/config',{cache:'no-store'});
    if(!response.ok)throw new Error('config');
    const value=await response.json();
    form.elements.listen.value=value.listen||'';
    rules=Array.isArray(value.rules)?value.rules:[];
    upstreams=Array.isArray(value.upstreams)?value.upstreams:[];
    accessKeys=Array.isArray(value.access_keys)?value.access_keys:[];
    rules.forEach(ensureStableIds);
    renderAccessKeys();
    renderUpstreams();
    renderRules();
    savedDraft=draftSnapshot();
    updateSaveState();
  }catch{err.textContent='无法读取配置，请检查客户端配置文件。'}
}

form.elements.listen.addEventListener('input',updateSaveState);
rulesList.addEventListener('input',event=>{if(event.target.dataset.field)updateRuleField(event)});
rulesList.addEventListener('change',event=>{if(event.target.dataset.field)updateRuleField(event)});
$('rules-tree').addEventListener('click',event=>{
  const group=event.target.closest('[data-select-prefix]');
  if(group){selectedPrefix=group.dataset.selectPrefix;selectedRuleId='';renderRules();return}
  const edit=event.target.closest('[data-edit-prefix]');
  if(edit){
    const old=edit.dataset.editPrefix;
    const next=window.prompt('修改路径前缀',old);
    if(next===null||next===old)return;
    if(rules.some(rule=>rule.prefix===next)){$('route-error').textContent='路径前缀已存在';return}
    rules.filter(rule=>rule.prefix===old).forEach(rule=>{rule.prefix=next});
    renderRules();return;
  }
  const add=event.target.closest('[data-add-model],[data-add-path]');
  if(add){
    const isPath=add.hasAttribute('data-add-path');
    const prefix=isPath?add.dataset.addPath:add.dataset.addModel;
    const rule={id:stableId(),enabled:true,prefix,model_pattern:'',path_pattern:isPath?'/':'',target:'',target_alias:'',model_rewrite:'',rewrite_model:false,force_compression:false};
    const index=rules.findIndex(item=>item.prefix===prefix&&item.path_pattern==='/*');
    rules.splice(index<0?rules.length:index,0,rule);selectedPrefix=null;selectedRuleId=rule.id;renderRules();return;
  }
  const button=event.target.closest('[data-select-rule]');
  if(!button)return;
  const rule=rules[Number(button.dataset.selectRule)];
  if(rule){selectedPrefix=null;selectedRuleId=rule.id;renderRules()}
});
rulesList.addEventListener('click',async event=>{
  if(event.target.closest('[data-save-prefix]')){
    const next=rulesList.querySelector('[data-prefix-value]').value.trim();
    if(!next||rules.some(rule=>rule.prefix===next&&rule.prefix!==selectedPrefix)){$('route-error').textContent='路径前缀为空或已存在';return}
    rules.filter(rule=>rule.prefix===selectedPrefix).forEach(rule=>{rule.prefix=next});
    selectedPrefix=next;$('route-error').textContent='';renderRules();return;
  }
  const button=event.target.closest('[data-action]');
  if(!button)return;
  const card=button.closest('[data-rule-index]');
  const ruleIndex=Number(card?.dataset.ruleIndex);
  const rule=rules[ruleIndex];
  if(!rule)return;
  switch(button.dataset.action){
    case 'rename-rule':{
      const title=card.querySelector('.rule-title-text');
      if(!title)break;
      const input=document.createElement('input');
      input.className='rule-title-input mono';
      input.value=rule.target_alias||'';
      input.placeholder='规则名称（可选）';
      input.setAttribute('aria-label','规则名称');
      title.replaceWith(input);
      input.focus();input.select();
      let done=false;
      const commit=()=>{
        if(done)return;done=true;
        rule.target_alias=input.value.trim();
        const span=document.createElement('span');
        span.className='rule-title-text';
        span.textContent=ruleSummary(rule);
        input.replaceWith(span);
        renderRuleTree();
        updateSaveState();
      };
      input.addEventListener('keydown',event=>{
        if(event.key==='Enter'){event.preventDefault();input.blur()}
        if(event.key==='Escape'){event.preventDefault();input.value=rule.target_alias||'';input.blur()}
      });
      input.addEventListener('blur',commit);
      break;
    }
    case 'remove-rule':
      rules.splice(ruleIndex,1);renderRules();updateSaveState();
      break;
    case 'move-up':
      if(ruleIndex>0){const [ruleToMove]=rules.splice(ruleIndex,1);rules.splice(ruleIndex-1,0,ruleToMove);renderRules();updateSaveState()}
      break;
    case 'move-down':
      if(ruleIndex<rules.length-1){const [ruleToMove]=rules.splice(ruleIndex,1);rules.splice(ruleIndex+1,0,ruleToMove);renderRules();updateSaveState()}
      break;
  }
});
$('add-rule').addEventListener('click',()=>{
  const prefix='';
  if(rules.some(rule=>rule.prefix===prefix)){$('route-error').textContent='请先填写新前缀';return}
  rules.push({id:stableId(),source_index:0,enabled:true,prefix,path_pattern:'/*',model_pattern:'',target:'',target_alias:'',model_rewrite:'',rewrite_model:false,force_compression:false});
  selectedPrefix=prefix;
  selectedRuleId=rules[rules.length-1].id;
  renderRules();updateSaveState();
});
$('add-access').addEventListener('click',()=>{accessKeys.push({id:stableId(),name:'',token:'',has_token:false});renderAccessKeys();updateSaveState()});
$('add-upstream').addEventListener('click',()=>{upstreams.push({id:stableId(),name:'',url:'',request_compression:'identity'});renderUpstreams();renderRules();updateSaveState()});
// 上游名称变化时同步更新卡片标题和规则中的上游选项。
$('access-list').addEventListener('input',event=>{
  const index=Number(event.target.closest('[data-access-index]')?.dataset.accessIndex);
  const field=event.target.dataset.accessField;
  if(!accessKeys[index]||!field)return;
  accessKeys[index][field]=event.target.value;
  if(field==='token'&&event.target.value)accessKeys[index].has_token=true;
  if(field==='name'){
    const title=event.target.closest('[data-access-index]').querySelector('.rule-title-text');
    title.textContent=event.target.value||'未命名密钥';
  }
  updateSaveState();
});
$('access-list').addEventListener('click',event=>{
  if(!event.target.closest('[data-remove-access]'))return;
  const index=Number(event.target.closest('[data-access-index]')?.dataset.accessIndex);
  if(!accessKeys[index])return;
  accessKeys.splice(index,1);renderAccessKeys();updateSaveState();
});
$('upstreams-list').addEventListener('input',event=>{
  const card=event.target.closest('[data-upstream-index]');
  const index=Number(card?.dataset.upstreamIndex);
  if(!Number.isInteger(index)||!upstreams[index])return;
  const headerField=event.target.dataset.headerField;
  if(headerField){
    const headerIndex=Number(event.target.closest('[data-header-index]')?.dataset.headerIndex);
    const header=upstreams[index].headers?.[headerIndex];
    if(!header)return;
    header[headerField]=event.target.value;
    if(headerField==='value'&&event.target.value)header.has_value=true;
    updateSaveState();return;
  }
  const field=event.target.dataset.upstreamField;
  if(!field)return;
  // 复选框由 change 事件处理，input 事件不能把 value 写进布尔字段。
  if(event.target.type==='checkbox')return;
  upstreams[index][field]=event.target.value;
  if(field==='name'){
    const title=card.querySelector('.rule-title-text');
    title.textContent=event.target.value||'未命名上游';
    renderRules();
  }
  if(field==='auth_token'){
    const summary=card.querySelector('[data-auth-summary]');
    if(summary)summary.textContent=event.target.value||upstreams[index].has_auth_token?'已设置':'未设置 · 必填';
  }
  updateSaveState();
});
$('upstreams-list').addEventListener('change',event=>{
  const index=Number(event.target.closest('[data-upstream-index]')?.dataset.upstreamIndex);
  const field=event.target.dataset.upstreamField;
  if(!field||!upstreams[index])return;
  upstreams[index][field]=event.target.type==='checkbox'?event.target.checked:event.target.value;
  if(field==='hide_chain_headers'){
    const hint=event.target.closest('.field')?.querySelector('[data-identity-hint]');
    if(hint)hint.hidden=!event.target.checked;
  }
  updateSaveState();
});
$('upstreams-list').addEventListener('click',event=>{
  const card=event.target.closest('[data-upstream-index]');
  const upstreamIndex=Number(card?.dataset.upstreamIndex);
  if(event.target.closest('[data-add-header]')){
    const upstream=upstreams[upstreamIndex];
    if(!upstream)return;
    upstream.headers=upstream.headers||[];
    upstream.headers.push({name:'',value:'',has_value:false});
    renderUpstreams();updateSaveState();return;
  }
  if(event.target.closest('[data-remove-header]')){
    const upstream=upstreams[upstreamIndex];
    const headerIndex=Number(event.target.closest('[data-header-index]')?.dataset.headerIndex);
    if(!upstream||!upstream.headers?.[headerIndex])return;
    upstream.headers.splice(headerIndex,1);
    renderUpstreams();updateSaveState();return;
  }
  const button=event.target.closest('[data-remove-upstream]');if(!button)return;
  const index=Number(button.closest('[data-upstream-index]').dataset.upstreamIndex);
  if(!upstreams[index])return;
  if(rules.some(rule=>rule.upstream_id===upstreams[index].id)){$('route-error').textContent='该上游仍被分流规则使用，请先修改规则。';return}
  upstreams.splice(index,1);renderUpstreams();renderRules();updateSaveState();
});

$('reset').addEventListener('click',async()=>{
  err.textContent='';
  $('route-error').textContent='';
  await loadConfig();
});

window.addEventListener('beforeunload',event=>{if(isDirty){event.preventDefault();event.returnValue=''}});
form.onsubmit=async event=>{
  event.preventDefault();
  err.textContent='';
  const button=$('save');
  button.disabled=true;
  // 访问密钥必填：没有密钥时代理会拒绝全部请求，保存前先拦下。
  if(accessKeys.length===0){
    err.textContent='至少需要配置一把访问密钥';
    updateSaveState();
    return;
  }
  const missingKey=accessKeys.findIndex(key=>!key.has_token&&!String(key.token||'').trim());
  if(missingKey>=0){
    err.textContent='第 '+(missingKey+1)+' 把访问密钥需要填写令牌';
    updateSaveState();return;
  }
  // 路径前缀是必填项，先在页面拦下空值，避免提交后才收到服务端校验错误。
  const missing=rules.findIndex(rule=>rule.enabled&&!String(rule.prefix||'').trim());
  if(missing>=0){
    err.textContent='第 '+(missing+1)+' 条规则的路径前缀必填：覆盖全部路径请填写 /';
    updateSaveState();
    return;
  }
  const missingModel=rules.findIndex(rule=>rule.enabled&&!rule.path_pattern&&!String(rule.model_pattern||'').trim());
  if(missingModel>=0){
    err.textContent='第 '+(missingModel+1)+' 条规则的请求模型名称必填';
    updateSaveState();return;
  }
  const missingAuth=upstreams.findIndex(upstream=>!upstream.has_auth_token&&!String(upstream.auth_token||'').trim());
  if(missingAuth>=0){
    err.textContent='第 '+(missingAuth+1)+' 个上游的认证令牌必填';
    updateSaveState();return;
  }
  // 路径规则必须有以 / 开头的匹配路径；服务端同样会校验，这里先给出定位到具体规则的提示。
  const badPath=rules.findIndex(rule=>rule.enabled&&rule.path_pattern&&!String(rule.path_pattern).startsWith('/'));
  if(badPath>=0){
    err.textContent='第 '+(badPath+1)+' 条路径规则的匹配路径须以 / 开头';
    updateSaveState();
    return;
  }
  try{
    const body=configPayload();
    const response=await fetch('./api/config',{method:'PUT',headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    if(!response.ok){const result=await response.json().catch(()=>({}));throw new Error(result.error||'保存失败')}
    rules.forEach((rule,index)=>{rule.source_index=index+1});
    savedDraft=draftSnapshot();
    updateSaveState();
    $('message').textContent='配置已保存。';
    $('message').className='message';
    // 保存成功后重新读取，清空页面上的令牌与请求头明文，只保留“已设置”标记。
    await loadConfig();
  }catch(error){err.textContent=error.message||'无法保存配置'}
  finally{updateSaveState()}
};

load();
loadConfig();
setInterval(load,5000);
</script></body></html>`))
