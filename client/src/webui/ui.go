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

// SealFunc 使用主密钥加密敏感请求头值，返回可写入配置文件 secret 字段的 JSON 文本。
type SealFunc func(ctx context.Context, index, position int, name string, plaintext []byte) (string, error)

// Handler 将管理页面和状态接口挂在独立路径下；业务代理请求不会进入这里。
type Handler struct {
	Config     string
	SealHeader SealFunc
	Load       func(context.Context) (Snapshot, error)
	Retry      func() error
	OnError    func(error)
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
			// 只有用户提交的内容不合法才返回 400；文件读写失败属于服务端问题。
			if errors.As(err, &validation) {
				writeError(w, http.StatusBadRequest, validation.Message)
				return
			}
			writeError(w, http.StatusInternalServerError, "无法保存配置")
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
		if err := decoder.Decode(&request); err != nil || decoder.Decode(new(any)) != io.EOF ||
			request.RuleIndex < 0 || request.HeaderIndex < 0 || request.Name == "" || request.Value == "" {
			writeError(w, http.StatusBadRequest, "加密请求不完整")
			return
		}
		sealed, err := h.SealHeader(r.Context(), request.RuleIndex, request.HeaderIndex, request.Name, []byte(request.Value))
		if err != nil {
			if h.OnError != nil {
				h.OnError(errors.New("请求头密文生成失败"))
			}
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
<title>SSEInspector 客户端</title>
<style>
:root{font-family:Inter,"Noto Sans SC",system-ui,sans-serif;color:#172033;background:#f3f5f9;--muted:#66738a;--line:#e1e6ef;--primary:#4f5bd5;--primary-soft:#eef0ff;--surface:#fff}*{box-sizing:border-box}
body{margin:0;padding:32px 20px 56px}.shell{max-width:1040px;margin:auto}.brandbar{display:flex;align-items:center;gap:12px;margin-bottom:36px}.brand-icon{display:grid;place-items:center;width:38px;height:38px;border-radius:12px;background:var(--primary);color:#fff;font-weight:750;letter-spacing:-.05em}.brand-name{font-size:15px;font-weight:700}.brand-label{font-size:12px;color:var(--muted);margin-top:2px}.page-head{display:flex;justify-content:space-between;align-items:flex-start;gap:20px;margin-bottom:22px}.eyebrow{margin:0 0 7px;color:var(--muted);font-size:12px;letter-spacing:.08em;text-transform:uppercase}h1{font-size:29px;line-height:1.25;margin:0 0 8px}.sub{color:var(--muted);margin:0}.status-pill{display:inline-flex;align-items:center;gap:8px;padding:7px 11px;border:1px solid var(--line);border-radius:999px;background:#fff;color:var(--muted);font-size:12px;white-space:nowrap}.status-dot{width:8px;height:8px;border-radius:50%;background:#98a2b3}.status-pill.online .status-dot{background:#18a873}.status-pill.offline .status-dot{background:#d14343}
.panel{padding:22px;border:1px solid var(--line);border-radius:16px;background:var(--surface);box-shadow:0 8px 28px #17203308;margin-top:18px}.section-head{display:flex;justify-content:space-between;align-items:flex-start;gap:20px;margin-bottom:18px}.section-head h2{font-size:17px;margin:0 0 5px}.section-head p{color:var(--muted);font-size:13px;margin:0}.metrics{display:grid;grid-template-columns:repeat(4,minmax(0,1fr));gap:12px}.metric{padding:15px 16px;border:1px solid var(--line);border-radius:12px;background:#fcfcfe;min-width:0}.metric-label{font-size:12px;color:var(--muted)}.metric-value{font-size:21px;font-weight:700;line-height:1.3;margin-top:6px;overflow-wrap:anywhere}.connections{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:12px;margin-top:12px}.connection{padding:14px 16px;border-radius:12px;background:#f7f8fc;min-width:0}.connection-label{font-size:12px;color:var(--muted);margin-bottom:5px}.connection-value{font-size:13px;overflow-wrap:anywhere}.mono{font-family:ui-monospace,SFMono-Regular,Consolas,monospace}.status-row{display:flex;align-items:center;justify-content:space-between;gap:16px;margin-top:16px}.hint{color:var(--muted);font-size:13px;line-height:1.55}.error{color:#b42318}.restart-note{padding:6px 10px;border-radius:8px;background:#f7f8fc;color:var(--muted);font-size:12px;white-space:nowrap}
button{border:0;border-radius:9px;padding:10px 15px;background:var(--primary);color:white;cursor:pointer;font:inherit;font-size:13px;font-weight:650}button.secondary{background:#fff;border:1px solid var(--line);color:#344054}button:disabled{opacity:.48;cursor:default}button:focus-visible,input:focus-visible,select:focus-visible,textarea:focus-visible,summary:focus-visible{outline:3px solid #bac2ff;outline-offset:2px}
.form{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:16px}.form label{display:flex;flex-direction:column;gap:7px;font-size:13px;color:#344054}.form input,.form select,.form textarea{width:100%;padding:10px 12px;border:1px solid #d5dce8;border-radius:9px;font:inherit;background:#fff;color:#172033}.form input::placeholder,.form textarea::placeholder{color:#98a2b3}.form textarea{font-family:ui-monospace,SFMono-Regular,Consolas,monospace;font-size:13px;line-height:1.55;resize:vertical}.wide{grid-column:1/-1}.group-title{font-size:13px;font-weight:700;margin:3px 0 0}.group-copy{font-size:12px;color:var(--muted);margin:6px 0 12px}.mode-grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:12px}.mode-card{display:flex;align-items:flex-start;gap:11px;padding:15px;border:1px solid var(--line);border-radius:12px;cursor:pointer}.mode-card.selected{border-color:#9fa9ff;background:var(--primary-soft)}.mode-card input{width:16px;height:16px;margin:2px 0 0;accent-color:var(--primary)}.mode-card strong{display:block;font-size:13px;color:#172033}.mode-card small{display:block;margin-top:5px;color:var(--muted);font-size:12px;line-height:1.45}.help{font-size:12px;color:var(--muted);line-height:1.5}.form-actions{display:flex;align-items:center;justify-content:space-between;gap:16px;border-top:1px solid var(--line);padding-top:16px}.form-actions .error{min-height:1em}.advanced{border:1px solid var(--line);border-radius:12px;overflow:hidden}.advanced summary{display:flex;align-items:center;justify-content:space-between;gap:16px;padding:14px 15px;cursor:pointer;list-style:none;font-size:13px;font-weight:700}.advanced summary::-webkit-details-marker{display:none}.summary-title{display:flex;align-items:center;gap:10px}.chevron{display:inline-block;color:var(--primary);font-size:18px;line-height:1;transition:transform .15s}.advanced[open] .chevron{transform:rotate(90deg)}.summary-copy{font-weight:400;color:var(--muted);font-size:12px}.advanced-body{border-top:1px solid var(--line);padding:16px}.editor-note{margin:8px 0 0}.seal-intro{margin:0 0 14px}.seal-empty{padding:12px 14px;border-radius:9px;background:#f7f8fc;color:var(--muted);font-size:12px;line-height:1.5}.seal-output{margin-top:14px}.seal-output pre{margin:7px 0 0;padding:12px;border:1px dashed #b8c1d9;border-radius:9px;background:#f8f9fd;white-space:pre-wrap;overflow-wrap:anywhere;font-size:12px}.seal-output button{margin-top:9px}.message{font-size:12px;color:var(--muted)}[hidden]{display:none!important}
@media(max-width:720px){body{padding:24px 14px 40px}.metrics{grid-template-columns:repeat(2,minmax(0,1fr))}.connections,.mode-grid{grid-template-columns:1fr}.panel{padding:17px}.page-head{align-items:center}.restart-note{white-space:normal;text-align:right}}@media(max-width:520px){.form{grid-template-columns:1fr}.wide{grid-column:auto}.page-head{align-items:flex-start}.status-pill{font-size:0;padding:9px}.status-dot{width:9px;height:9px}.section-head{flex-direction:column}.form-actions,.status-row{align-items:flex-start;flex-direction:column}.form-actions button,.status-row button{width:100%}}
</style></head><body><main class="shell">
<div class="brandbar"><div class="brand-icon" aria-hidden="true">SI</div><div><div class="brand-name">SSEInspector</div><div class="brand-label">客户端</div></div></div>
<header class="page-head"><div><h1>代理控制台</h1><p class="sub">管理请求转发、模型路由与记录同步。</p></div><span class="status-pill" id="connection-state"><span class="status-dot"></span><span id="connection-label">正在连接</span></span></header>
<section class="panel" aria-labelledby="runtime-heading"><div class="section-head"><div><h2 id="runtime-heading">运行状态</h2><p>查看待同步数据和当前转发目标。</p></div></div>
<div class="metrics"><div class="metric"><div class="metric-label">待同步请求</div><div class="metric-value" id="requests">—</div></div><div class="metric"><div class="metric-label">待同步事件</div><div class="metric-value" id="events">—</div></div><div class="metric"><div class="metric-label">待同步数据</div><div class="metric-value" id="bytes">—</div></div><div class="metric"><div class="metric-label">转发方式</div><div class="metric-value" id="mode">—</div></div></div>
<div class="connections"><div class="connection"><div class="connection-label">当前转发目标</div><div class="connection-value mono" id="target">—</div></div><div class="connection"><div class="connection-label">记录同步服务</div><div class="connection-value mono" id="sync">—</div></div></div>
<div class="status-row"><div><span class="message" id="message" role="status" aria-live="polite">状态每 5 秒自动刷新</span><small class="help" id="retry-help" hidden>当前没有可重试的同步事件；待同步事件生成后即可重试。</small></div><button class="secondary" id="retry" disabled>立即重试同步</button></div></section>
<section class="panel" aria-labelledby="config-heading"><div class="section-head"><div><h2 id="config-heading">代理设置</h2><p>配置请求的转发方式、连接地址和可选规则。</p></div><span class="restart-note">保存后重启客户端生效</span></div>
<form id="config" class="form" novalidate>
<div class="wide"><div class="group-title">请求转发方式</div><p class="group-copy">选择请求从本机代理到目标服务的路径。</p><div class="mode-grid">
<label class="mode-card" data-mode-card><input type="radio" name="mode" value="direct_report"><span><strong>直连目标服务</strong><small>本机代理连接目标服务，并将请求记录发送到记录同步服务。</small></span></label>
<label class="mode-card" data-mode-card><input type="radio" name="mode" value="through_sseinspector"><span><strong>经 SSEInspector 转发</strong><small>请求先发送到 SSEInspector 服务，再由该服务转发到目标服务。</small></span></label>
</div></div>
<label><span>本地监听地址</span><input name="listen" required placeholder="127.0.0.1:28474"><small class="help">供本机应用连接的地址。</small></label>
<label><span id="target-label">目标服务地址</span><input name="target" required placeholder="http://127.0.0.1:8000"><small class="help" id="target-help">请求将从本机代理转发到此地址。</small></label>
<label class="wide"><span>记录同步服务地址</span><input name="sync_url" required placeholder="http://127.0.0.1:3000"><small class="help">用于接收请求记录和运行指标。</small></label>
<label data-compression-field hidden><span>请求体压缩</span><select name="request_compression"><option value="zstd">Zstandard（zstd）</option><option value="identity">不压缩</option></select><small class="help">只压缩未压缩的请求正文；已压缩的请求保持原样。</small></label>
<details class="advanced wide" id="routes-panel"><summary><span class="summary-title"><span class="chevron" aria-hidden="true">›</span><span>模型路由规则</span><span class="summary-copy">可选 · 高级设置</span></span><span class="summary-copy">按模型名称选择目标和请求头</span></summary><div class="advanced-body"><label><span>规则 JSON</span><textarea name="rules" rows="10" class="mono" spellcheck="false" placeholder="[]" aria-describedby="route-help route-error"></textarea></label><p class="help editor-note" id="route-help">规则按顺序匹配请求中的 model，支持 * 通配符。没有匹配规则时，使用默认目标服务。请求头值可在“请求头凭据”中加密。</p><p class="error help" id="route-error" role="alert"></p></div></details>
</form>
<details class="advanced wide" id="credentials-panel"><summary><span class="summary-title"><span class="chevron" aria-hidden="true">›</span><span>请求头凭据</span><span class="summary-copy">加密后保存</span></span><span class="summary-copy">明文只用于生成密文</span></summary><div class="advanced-body"><p class="hint seal-intro">选择路由规则和请求头，再输入要设置的值。密文会自动写入规则并复制到剪贴板。</p>
<form id="seal" class="form">
<label><span>模型路由规则</span><select name="rule_index" required></select></label>
<label><span>请求头名称</span><select name="header_index" required></select></label>
<div class="wide seal-empty" id="seal-empty">请先添加包含可设置请求头的模型路由规则。</div>
<label class="wide"><span>请求头值</span><input name="value" type="password" required autocomplete="new-password" placeholder="输入要加密的值"></label>
<div class="wide form-actions"><span class="error help" id="seal-error" role="alert"></span><button type="submit" id="seal-button" disabled>加密并写入规则</button></div>
<div class="wide seal-output" id="seal-output" hidden><label for="sealed"><span>生成的密文</span></label><pre class="mono" id="sealed"></pre><button type="button" class="secondary" id="copy-sealed">复制密文</button></div>
</form></div></details>
<div class="wide form-actions"><span class="error help" id="config-error" role="alert"></span><span class="message" id="unsaved" hidden>有未保存的更改</span><button type="submit" id="save" form="config" disabled>保存更改</button></div>
</section></main>
<script>
const $=id=>document.getElementById(id);
const fmt=n=>new Intl.NumberFormat('zh-CN').format(n);
const modeLabel=mode=>mode==='through_sseinspector'?'经 SSEInspector 转发':'直连目标服务';
const form=document.getElementById('config');
const err=$('config-error');
const seal=document.getElementById('seal');
const sealErr=$('seal-error');
const sealed=$('sealed');
const ruleSelect=seal.rule_index;
const headerSelect=seal.header_index;
const compressionField=form.querySelector('[data-compression-field]');
let savedDraft='';
let isDirty=false;

function selectedMode(){return form.elements.mode.value}
function updateMode(){
  const relay=selectedMode()==='through_sseinspector';
  compressionField.hidden=!relay;
  $('target-label').textContent=relay?'SSEInspector 服务地址':'目标服务地址';
  $('target-help').textContent=relay?'请求将发送到此服务，再由其转发到目标服务。':'请求将从本机代理直接转发到此地址。';
  document.querySelectorAll('[data-mode-card]').forEach(card=>card.classList.toggle('selected',card.querySelector('input').checked));
}

function escapeHtml(value){
  return String(value??'').replace(/[&<>"']/g,character=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[character]));
}

function parseRules(){
  let rules;
  try{rules=JSON.parse(form.elements.rules.value||'[]')}
  catch(error){throw new Error('规则 JSON 无法解析：'+error.message)}
  if(!Array.isArray(rules))throw new Error('规则 JSON 的顶层内容必须是数组。');
  return rules;
}

function draftSnapshot(){
  return JSON.stringify({mode:selectedMode(),listen:form.elements.listen.value,target:form.elements.target.value,
    sync_url:form.elements.sync_url.value,request_compression:form.elements.request_compression.value,rules:form.elements.rules.value});
}

function configPayload(){
  return {version:1,mode:selectedMode(),listen:form.elements.listen.value,target:form.elements.target.value,
    sync_url:form.elements.sync_url.value,request_compression:form.elements.request_compression.value,rules:parseRules()};
}

function updateSaveState(){
  let valid=true;
  try{parseRules();$('route-error').textContent=''}
  catch(error){valid=false;$('route-error').textContent=error.message||'请检查模型路由规则';}
  const draft=draftSnapshot();
  isDirty=Boolean(savedDraft)&&draft!==savedDraft;
  $('save').disabled=!isDirty||!valid;
  $('unsaved').hidden=!isDirty;
}

function updateSealAvailability(){
  let rules=[];
  try{rules=parseRules()}catch{}
  const rule=rules[Number(ruleSelect.value)];
  const headers=rule&&Array.isArray(rule.headers)?rule.headers:[];
  const header=headers[Number(headerSelect.value)];
  const eligible=Boolean(header&&header.name&&header.mode!=='remove');
  ruleSelect.disabled=rules.length===0;
  headerSelect.disabled=headers.length===0;
  seal.elements.value.disabled=!eligible;
  $('seal-button').disabled=!eligible||seal.elements.value.value.length===0;
  $('seal-empty').hidden=eligible;
}

function updateHeaderOptions(){
  let rules;
  try{rules=parseRules()}catch{headerSelect.innerHTML='<option value="">先修正规则 JSON</option>';updateSealAvailability();return}
  const rule=rules[Number(ruleSelect.value)];
  const headers=rule&&Array.isArray(rule.headers)?rule.headers:[];
  if(!headers.length){headerSelect.innerHTML='<option value="">所选规则没有请求头</option>';updateSealAvailability();return}
  const previous=Number(headerSelect.value)||0;
  headerSelect.innerHTML=headers.map((header,index)=>'<option value="'+index+'" '+(header.mode==='remove'?'disabled':'')+'>'+escapeHtml(header.name||'未命名请求头')+' · '+escapeHtml(header.mode||'未设置操作')+'</option>').join('');
  headerSelect.value=String(Math.min(previous,headers.length-1));
  updateSealAvailability();
}

function updateRuleOptions(){
  let rules;
  try{rules=parseRules()}catch{ruleSelect.innerHTML='<option value="">先修正规则 JSON</option>';updateHeaderOptions();updateSaveState();return}
  const previous=Number(ruleSelect.value)||0;
  if(!rules.length){ruleSelect.innerHTML='<option value="">请先添加路由规则</option>';updateHeaderOptions();updateSaveState();return}
  ruleSelect.innerHTML=rules.map((rule,index)=>'<option value="'+index+'">'+(rule.enabled?'已启用':'已停用')+' · '+escapeHtml(rule.model_pattern||'未设置模型模式')+'</option>').join('');
  ruleSelect.value=String(Math.min(previous,rules.length-1));
  updateHeaderOptions();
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
    $('mode').textContent=modeLabel(value.mode);
    $('requests').textContent=fmt(value.queue.Requests);
    $('events').textContent=fmt(value.queue.Events);
    $('bytes').textContent=formatBytes(value.queue.PayloadBytes);
    $('target').textContent=value.target;
    $('sync').textContent=value.sync_url;
    $('retry').disabled=value.queue.Events===0;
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
    form.elements.mode.value=value.mode||'direct_report';
    form.elements.listen.value=value.listen||'';
    form.elements.target.value=value.target||'';
    form.elements.sync_url.value=value.sync_url||'';
    form.elements.request_compression.value=value.request_compression||'zstd';
    form.elements.rules.value=JSON.stringify(value.rules||[],null,2);
    updateMode();
    updateRuleOptions();
    savedDraft=draftSnapshot();
    updateSaveState();
  }catch{err.textContent='无法读取配置，请检查客户端配置文件。'}
}

form.querySelectorAll('[name="mode"]').forEach(input=>input.addEventListener('change',()=>{updateMode();updateSaveState()}));
form.addEventListener('input',event=>{
  if(event.target===form.elements.rules){seal.elements.value.value='';updateRuleOptions()}
  else updateSaveState();
});
form.addEventListener('change',updateSaveState);
ruleSelect.addEventListener('change',()=>{seal.elements.value.value='';updateHeaderOptions()});
headerSelect.addEventListener('change',()=>{seal.elements.value.value='';updateSealAvailability()});
seal.elements.value.addEventListener('input',updateSealAvailability);
window.addEventListener('beforeunload',event=>{if(isDirty){event.preventDefault();event.returnValue=''}});
form.onsubmit=async event=>{
  event.preventDefault();
  err.textContent='';
  const button=$('save');
  button.disabled=true;
  try{
    const body=configPayload();
    const submittedDraft=draftSnapshot();
    const response=await fetch('./api/config',{method:'PUT',headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    if(!response.ok){const result=await response.json().catch(()=>({}));throw new Error(result.error||'保存失败')}
    savedDraft=submittedDraft;
    updateSaveState();
    $('message').textContent='配置已保存。';
    $('message').className='message';
  }catch(error){err.textContent=error.message||'无法保存配置'}
  finally{updateSaveState()}
};

seal.onsubmit=async event=>{
  event.preventDefault();
  sealErr.textContent='';
  $('seal-output').hidden=true;
  sealed.textContent='';
  const button=$('seal-button');
  button.disabled=true;
  try{
    const rules=parseRules();
    const ruleIndex=Number(ruleSelect.value);
    const headerIndex=Number(headerSelect.value);
    const header=rules[ruleIndex]?.headers?.[headerIndex];
    if(!header||!header.name||header.mode==='remove')throw new Error('请选择包含可设置请求头的模型路由规则。');
    const ruleDraft=form.elements.rules.value;
    const body={rule_index:ruleIndex,header_index:headerIndex,name:header.name,value:seal.elements.value.value};
    const response=await fetch('./api/seal',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    const result=await response.json().catch(()=>({}));
    if(!response.ok)throw new Error(result.error||'密文生成失败');
    if(form.elements.rules.value!==ruleDraft)throw new Error('路由规则已更改，请重新选择并加密。');
    header.secret=result.secret;
    header.value='';
    form.elements.rules.value=JSON.stringify(rules,null,2);
    updateRuleOptions();
    sealed.textContent=result.secret;
    $('seal-output').hidden=false;
    seal.elements.value.value='';
    try{
      await navigator.clipboard.writeText(result.secret);
      $('message').textContent='密文已写入规则并复制到剪贴板。';
    }catch{$('message').textContent='密文已写入规则；剪贴板不可用，可点击“复制密文”。'}
    $('message').className='message';
  }catch(error){
    seal.elements.value.value='';
    sealErr.textContent=error.message||'密文生成失败';
  }finally{updateSealAvailability()}
};

$('copy-sealed').onclick=async()=>{
  try{await navigator.clipboard.writeText(sealed.textContent);$('message').textContent='密文已复制到剪贴板。';$('message').className='message'}
  catch{$('message').textContent='复制失败，请手动选择密文。';$('message').className='message error'}
};
load();
loadConfig();
setInterval(load,5000);
</script></body></html>`))
