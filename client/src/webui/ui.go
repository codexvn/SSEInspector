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

	"sseinspector/client/src/config"
	"sseinspector/client/src/queue"
)

// 组件构建自 SSEInspector 前端，随客户端二进制分发。
//
//go:embed assets/compression.js
var compressionJS []byte

//go:embed assets/compression.css
var compressionCSS []byte

// Snapshot 是页面可展示的本地配置和队列概况，不包含凭据。
type Snapshot struct {
	Mode    string      `json:"mode"`
	Target  string      `json:"target"`
	SyncURL string      `json:"sync_url"`
	Queue   queue.Stats `json:"queue"`
}

// SealRequest 描述一次请求头值加密；新规则使用稳定标识，旧配置仍可使用位置绑定。
type SealRequest struct {
	RuleIndex   int    `json:"rule_index"`
	HeaderIndex int    `json:"header_index"`
	RuleID      string `json:"rule_id,omitempty"`
	HeaderID    string `json:"header_id,omitempty"`
	Name        string `json:"name"`
	Value       string `json:"value"`
}

// SealFunc 使用主密钥加密敏感请求头值，返回可写入配置文件 secret 字段的 JSON 文本。
type SealFunc func(ctx context.Context, index, position int, name string, plaintext []byte) (string, error)

// StableSealFunc 使用规则和请求头的稳定标识生成密文。
type StableSealFunc func(ctx context.Context, ruleID, headerID, name string, plaintext []byte) (string, error)

// Handler 将管理页面和状态接口挂在独立路径下；业务代理请求不会进入这里。
type Handler struct {
	Config           string
	SealHeader       SealFunc
	SealHeaderStable StableSealFunc
	Load             func(context.Context) (Snapshot, error)
	Retry            func() error
	OnError          func(error)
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
		if h.SealHeader == nil && h.SealHeaderStable == nil {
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
		var sealed string
		var err error
		if request.RuleID != "" || request.HeaderID != "" {
			if request.RuleID == "" || request.HeaderID == "" || h.SealHeaderStable == nil {
				writeError(w, http.StatusBadRequest, "稳定加密标识不完整")
				return
			}
			sealed, err = h.SealHeaderStable(r.Context(), request.RuleID, request.HeaderID, request.Name, []byte(request.Value))
		} else {
			name, ruleID, headerID, readErr := config.HeaderBinding(h.Config, request.RuleIndex, request.HeaderIndex)
			if readErr != nil {
				var validation *config.ValidationError
				if errors.As(readErr, &validation) {
					writeError(w, http.StatusBadRequest, validation.Message)
				} else {
					writeError(w, http.StatusInternalServerError, "读取请求头配置失败")
				}
				return
			}
			if request.Name != name {
				writeError(w, http.StatusBadRequest, "请求头规则已变化，请刷新后重试")
				return
			}
			if ruleID != "" && headerID != "" && h.SealHeaderStable != nil {
				sealed, err = h.SealHeaderStable(r.Context(), ruleID, headerID, name, []byte(request.Value))
			} else if h.SealHeader != nil {
				sealed, err = h.SealHeader(r.Context(), request.RuleIndex, request.HeaderIndex, name, []byte(request.Value))
			} else {
				writeError(w, http.StatusServiceUnavailable, "加密接口未配置")
				return
			}
		}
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
<title>SSEInspector 客户端</title><link rel="stylesheet" href="./assets/compression.css"><script src="./assets/compression.js"></script>
<style>
<style>
:root{font-family:Inter,"Noto Sans SC",system-ui,sans-serif;color:#172033;background:#f4f6fa;--muted:#66738a;--soft:#8a96aa;--line:#e3e8f0;--primary:#515bd4;--primary-soft:#eef0ff;--surface:#fff;--green:#12805c;--green-soft:#e9f7f1;--amber:#85500e;--amber-soft:#fff5e7;--border:#e3e8f0;--text-primary:#172033;--text-secondary:#48546a;--text-muted:#66738a;--bg-inset:#f4f6fa;--accent:#515bd4;--font-mono:ui-monospace,Consolas,monospace}*{box-sizing:border-box}
body{margin:0;padding:26px 24px 96px}.shell{max-width:1160px;margin:auto}.brandbar{display:flex;align-items:center;justify-content:space-between;margin-bottom:30px}.brand{display:flex;align-items:center;gap:11px}.brand-icon{display:grid;place-items:center;width:38px;height:38px;border-radius:12px;background:#5146ce;color:#fff;font-weight:750}.brand-name{font-size:15px;font-weight:730}.brand-label{font-size:12px;color:var(--muted);margin-top:2px}.page-head{display:flex;justify-content:space-between;align-items:flex-end;gap:20px;margin-bottom:20px}.eyebrow{margin:0 0 7px;color:var(--primary);font-size:12px;font-weight:650;letter-spacing:.06em}h1{font-size:27px;line-height:1.25;letter-spacing:-.03em;margin:0 0 7px}.sub{color:var(--muted);margin:0;font-size:14px}.status-pill{display:inline-flex;align-items:center;gap:8px;padding:7px 11px;border:1px solid #d9ebe2;border-radius:999px;background:#f5fbf8;color:var(--green);font-size:12px;white-space:nowrap}.status-dot{width:8px;height:8px;border-radius:50%;background:#98a2b3}.status-pill.online .status-dot{background:#18a873}.status-pill.offline{border-color:#f0d3d3;background:#fff8f8;color:#b42318}.status-pill.offline .status-dot{background:#d14343}
.workspace{display:grid;grid-template-columns:minmax(0,1fr) 280px;gap:18px;align-items:start}.main-column{min-width:0}.panel{padding:20px;border:1px solid var(--line);border-radius:15px;background:var(--surface);box-shadow:0 8px 28px #17203308;margin-bottom:15px}.section-head{display:flex;justify-content:space-between;align-items:flex-start;gap:16px;margin-bottom:16px}.section-head h2,.routes-head h2,.summary h2{font-size:16px;margin:0 0 5px;letter-spacing:-.02em}.section-head p{color:var(--muted);font-size:12px;line-height:1.5;margin:0}.restart-note{padding:6px 10px;border-radius:8px;background:#f7f8fc;color:var(--muted);font-size:11px;white-space:nowrap}.mode-grid{display:grid;grid-template-columns:repeat(2,minmax(0,1fr));gap:10px}.mode-card{display:flex;align-items:flex-start;gap:10px;padding:13px;border:1px solid var(--line);border-radius:11px;cursor:pointer}.mode-card.selected{border-color:#a7afff;background:var(--primary-soft)}.mode-card input{width:16px;height:16px;flex:none;margin:2px 0 0;accent-color:var(--primary)}.mode-card strong{display:block;font-size:13px}.mode-card small{display:block;margin-top:4px;color:var(--muted);font-size:11px;line-height:1.45}.setting-grid{display:grid;grid-template-columns:1fr 1fr;gap:12px;margin-top:14px}.field{display:flex;flex-direction:column;gap:6px;min-width:0}.field>span,.field>label{font-size:12px;font-weight:620;color:#48546a}.field input,.field select{height:39px;width:100%;padding:0 10px;border:1px solid #d8deea;border-radius:8px;font:inherit;font-size:12px;background:#fff;color:#172033}.field input:focus,.field select:focus{outline:3px solid #dfe2ff;border-color:#929cf2}.field input::placeholder{color:#98a2b3}.field input[type=checkbox]{height:16px;width:16px;padding:0;accent-color:var(--primary)}.alias-toggle{display:flex!important;flex-direction:row!important;align-items:center;gap:7px!important;font-size:11px!important;color:#48546a}.mono{font-family:ui-monospace,SFMono-Regular,Consolas,monospace}.help{font-size:11px;color:var(--soft);line-height:1.45}.notice{display:flex;gap:10px;padding:11px 12px;border:1px solid #f2dfbd;background:var(--amber-soft);border-radius:10px;color:var(--amber);font-size:11px;line-height:1.5;margin-bottom:15px}.notice-icon{display:grid;place-items:center;width:18px;height:18px;border-radius:50%;flex:none;background:#f0d8ae;color:#895613;font-weight:750}.notice strong{font-size:11px}
button{border:0;border-radius:8px;padding:9px 12px;background:var(--primary);color:white;cursor:pointer;font:inherit;font-size:12px;font-weight:650}button.secondary,.tiny{background:#fff;border:1px solid var(--line);color:#465268}button:disabled{opacity:.46;cursor:default}button:focus-visible,input:focus-visible,select:focus-visible{outline:3px solid #c7ccff;outline-offset:2px}.routes-head{display:flex;justify-content:space-between;align-items:center;gap:12px;margin-bottom:12px}.routes-head h2{margin:0}.route-count{color:var(--muted);font-size:11px;font-weight:400;margin-left:7px}.add-rule{background:#fff;border:1px solid #cbd1f9;color:#414bbb}.rule-card{border:1px solid var(--line);border-radius:11px;margin:10px 0;overflow:hidden}.rule-head{display:flex;align-items:center;justify-content:space-between;gap:10px;padding:10px 12px;background:#fafbfe;border-bottom:1px solid var(--line)}.rule-title{display:flex;align-items:center;gap:8px;min-width:0;font-size:12px;font-weight:680}.rule-title-text{overflow:hidden;text-overflow:ellipsis;white-space:nowrap}.rule-number{font-size:10px;color:var(--muted);font-variant-numeric:tabular-nums}.rule-badge{border-radius:999px;padding:4px 7px;font-size:10px;font-weight:650;color:var(--green);background:var(--green-soft)}.rule-badge.off{background:#f1f3f6;color:#687386}.rule-actions{display:flex;align-items:center;gap:5px;flex:none}.tiny{padding:4px 7px;font-size:11px}.tiny.delete{color:#9f3541}.rule-body{padding:13px}.rule-fields{display:grid;grid-template-columns:1fr 1fr;gap:11px 12px}.alias-toggle{display:flex;align-items:center;gap:7px;font-size:11px;color:#48546a}.alias-toggle input{width:16px;height:16px;flex:none;margin:0;accent-color:var(--primary)}.destination{border-top:1px solid #edf0f5;margin-top:12px;padding-top:11px}.destination-title{font-size:12px;font-weight:650;margin-bottom:9px}.destination-grid{display:grid;grid-template-columns:1fr 1fr;gap:10px}.direct-target{grid-column:1/-1}.compression-row{display:grid;grid-template-columns:minmax(210px,1fr) 1fr;align-items:end;gap:12px;margin-top:11px;padding:10px;background:#f8f9fc;border:1px solid #edf0f5;border-radius:9px}.compression-note{font-size:10px;line-height:1.45;color:var(--muted);padding-bottom:2px}.editor-note{margin:11px 0 0;font-size:11px;color:var(--muted);line-height:1.5}.error{color:#b42318}.summary{position:sticky;top:16px;padding:17px}.summary h2{font-size:14px;margin-bottom:10px}.summary-row{display:flex;justify-content:space-between;align-items:center;gap:8px;padding:9px 0;border-top:1px solid #edf0f5;font-size:11px}.summary-row span{color:var(--muted)}.summary-row strong{font-size:12px;text-align:right}.summary-note{margin-top:10px;padding:10px;border-radius:8px;background:#f6f7fb;color:var(--muted);font-size:10px;line-height:1.5}.summary-actions{display:flex;flex-direction:column;gap:5px;margin-top:12px}.message{font-size:10px;color:var(--muted);line-height:1.4}#retry-help{display:block;color:var(--soft)}.savebar{position:fixed;z-index:5;left:0;right:0;bottom:0;display:flex;align-items:center;justify-content:space-between;gap:14px;padding:10px max(20px,calc((100vw - 1160px)/2 + 20px));border-top:1px solid var(--line);background:#ffffffed;backdrop-filter:blur(10px)}.save-status{font-size:11px;color:var(--muted)}.save-status strong{color:#a45b0a;font-weight:650}.save-actions{display:flex;gap:7px}.save-error{font-size:11px;color:#b42318;margin-right:auto}[hidden]{display:none!important}
@media(max-width:900px){.workspace{grid-template-columns:1fr}.summary{position:static;order:2}.summary-grid{display:grid;grid-template-columns:1fr 1fr;gap:0 14px}.summary h2,.summary-note,.summary-actions{grid-column:1/-1}}
@media(max-width:620px){body{padding:18px 13px 84px}.brandbar{margin-bottom:22px}.page-head{align-items:flex-start}.workspace{gap:10px}.panel{padding:15px;margin-bottom:11px}.section-head{flex-direction:column}.restart-note{white-space:normal}.mode-grid,.setting-grid,.rule-fields,.destination-grid{grid-template-columns:1fr}.direct-target{grid-column:auto}.compression-row{grid-template-columns:1fr}.rule-actions{gap:3px}.tiny{padding:4px 6px}.savebar{padding:9px 12px}.save-status{max-width:43%}.save-actions{gap:5px}.save-actions button{padding:8px 9px}}
</style></head><body><div class="shell">
<div class="brandbar"><div class="brand"><div class="brand-icon" aria-hidden="true">SI</div><div><div class="brand-name">SSEInspector</div><div class="brand-label">客户端代理</div></div></div><span class="status-pill" id="connection-state"><span class="status-dot"></span><span id="connection-label">正在连接</span></span></div>
<header class="page-head"><div><div class="eyebrow">代理配置</div><h1>请求转发</h1><p class="sub">选择请求的转发路径，并按模型配置目标服务。</p></div></header>
<div class="workspace"><form id="config" class="main-column" novalidate>
<section class="panel" aria-labelledby="mode-heading"><div class="section-head"><div><h2 id="mode-heading">代理地址</h2></div><span class="restart-note">保存后重启客户端生效</span></div>
<input type="hidden" name="mode" value="through_sseinspector"><div class="setting-grid"><label class="field"><span>本机代理地址</span><input name="listen" required class="mono" placeholder="127.0.0.1:28474"></label><label class="field" data-compression-field hidden><select name="request_compression" aria-label="默认请求压缩"><option value="zstd">zstd</option><option value="gzip">gzip</option><option value="deflate">deflate</option><option value="br">br</option><option value="identity">不压缩</option></select></label></div></section>
<section class="panel" aria-labelledby="upstreams-heading"><div class="routes-head"><h2 id="upstreams-heading">上游服务</h2><button class="add-rule" type="button" id="add-upstream">＋ 添加上游</button></div><p class="editor-note">默认上游使用配置文件中的 SSEInspector 地址。</p><div id="upstreams-list"></div></section>
<section class="panel" aria-labelledby="routes-heading"><div class="routes-head"><div><h2 id="routes-heading">模型路由 <span class="route-count" id="rule-count">0 条规则</span></h2></div><button class="add-rule" type="button" id="add-rule">＋ 添加规则</button></div><div id="rules-list"></div><p class="editor-note">规则按顺序匹配，优先使用第一条匹配项。SSEInspector 与模型服务的凭证保存在配置文件中。</p><p class="error help" id="route-error" role="alert"></p></section>
<section class="panel" aria-labelledby="seal-heading"><div class="section-head"><div><h2 id="seal-heading">加密请求头值</h2><p>生成密文后，将其填入配置文件中的请求头规则。</p></div></div><div class="setting-grid"><label class="field"><span>规则位置（从 1 开始）</span><input id="seal-rule" type="number" min="1" value="1"></label><label class="field"><span>请求头位置（从 1 开始）</span><input id="seal-header" type="number" min="1" value="1"></label><label class="field"><span>请求头名称</span><input id="seal-name" placeholder="Authorization" autocomplete="off"></label><label class="field"><span>明文值</span><input id="seal-value" type="password" autocomplete="new-password"></label></div><div class="summary-actions"><button type="button" class="secondary" id="seal-button">生成密文</button><label class="field"><span>密文</span><textarea id="seal-output" rows="3" readonly></textarea></label><button type="button" class="secondary" id="seal-copy" disabled>复制密文</button><span class="error help" id="seal-error" role="alert"></span></div></section>
</form>
<aside class="panel summary" aria-labelledby="summary-heading"><h2 id="summary-heading">运行概况</h2><div class="summary-grid"><div class="summary-row"><span>转发方式</span><strong id="mode">—</strong></div><div class="summary-row"><span>待同步请求</span><strong id="requests">—</strong></div><div class="summary-row"><span>待同步事件</span><strong id="events">—</strong></div><div class="summary-row"><span>待同步数据</span><strong id="bytes">—</strong></div></div><div class="summary-note">记录同步在后台进行。请求转发不依赖同步队列是否为空。</div><div class="summary-actions"><span class="message" id="message" role="status" aria-live="polite">状态每 5 秒自动刷新</span><small class="help" id="retry-help" hidden>当前没有可重试的同步事件；待同步事件生成后即可重试。</small><button class="secondary" id="retry" type="button" disabled>立即重试同步</button></div></aside></div></div>
<footer class="savebar"><div class="save-status"><strong id="unsaved" hidden>有未保存的更改</strong><span id="save-hint">保存后重启客户端生效</span></div><span class="save-error help" id="config-error" role="alert"></span><div class="save-actions"><button class="secondary" id="reset" type="button" disabled>还原</button><button type="submit" id="save" form="config" disabled>保存配置</button></div></footer>
<script>
const $=id=>document.getElementById(id);
const fmt=n=>new Intl.NumberFormat('zh-CN').format(n);
const modeLabel=mode=>mode==='through_sseinspector'?'经 SSEInspector 转发':'直连目标服务';
const form=document.getElementById('config');
const err=$('config-error');
const compressionField=form.querySelector('[data-compression-field]');
const rulesList=$('rules-list');
let rules=[];
let upstreams=[];
let savedDraft='';
let isDirty=false;

function selectedMode(){return form.elements.mode.value}
function updateMode(){
  const relay=selectedMode()==='through_sseinspector';
  compressionField.hidden=true;
  document.querySelectorAll('[data-mode-card]').forEach(card=>card.classList.toggle('selected',card.querySelector('input').checked));
  updateCompressionControls();
}

function escapeHtml(value){
  return String(value??'').replace(/[&<>"']/g,character=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[character]));
}

function draftSnapshot(){
  return JSON.stringify({mode:selectedMode(),listen:form.elements.listen.value,
    request_compression:form.elements.request_compression.value,response_compression:defaultResponseCompression,return_compressed:defaultReturnCompressed,websocket_compression:defaultWebSocketCompression,upstreams,rules});
}

function configPayload(){
  const savedRules=rules.map(rule=>{
    const {target_mode: _targetMode,target_draft: _targetDraft,...savedRule}=rule;
    return savedRule;
  });
  return {version:1,mode:selectedMode(),listen:form.elements.listen.value,
    request_compression:form.elements.request_compression.value,response_compression:defaultResponseCompression,return_compressed:defaultReturnCompressed,websocket_compression:defaultWebSocketCompression,upstreams,rules:savedRules};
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
  rule.target_mode=rule.target?'direct':'default';
  rule.target_draft=rule.target||'';
}
let compressionUnmount=[];
let defaultResponseCompression=[];
let defaultReturnCompressed=false;
let defaultWebSocketCompression=false;
function renderUpstreams(){
  compressionUnmount.forEach(unmount=>unmount());
  compressionUnmount=[];
  const defaultCard='<article class="rule-card"><div class="rule-body"><strong>SSEInspector（默认）</strong><details><summary>压缩设置</summary><div id="default-compression"></div></details></div></article>';
  const cards=upstreams.map((upstream,index)=>'<article class="rule-card" data-upstream-index="'+index+'"><div class="rule-body"><div class="rule-fields"><label class="field"><span>上游别名</span><input data-upstream-field="name" value="'+escapeHtml(upstream.name||'')+'"></label><label class="field"><span>上游地址</span><input data-upstream-field="url" value="'+escapeHtml(upstream.url||'')+'" placeholder="https://example.com"></label></div><button type="button" class="tiny delete" data-remove-upstream>删除</button><details><summary>压缩设置</summary><div data-compression-index="'+index+'"></div></details></div></article>').join('');
  $('upstreams-list').innerHTML=defaultCard+cards;
  compressionUnmount.push(window.mountSSEICompression($('default-compression'),{request:form.elements.request_compression.value==='identity'?null:form.elements.request_compression.value,response:defaultResponseCompression,returnCompressed:defaultReturnCompressed,websocket:defaultWebSocketCompression},value=>{
    form.elements.request_compression.value=value.request||'identity';defaultResponseCompression=value.response;defaultReturnCompressed=value.returnCompressed;defaultWebSocketCompression=!!value.websocket;updateSaveState();
  }));
  upstreams.forEach((upstream,index)=>{
    const element=$('upstreams-list').querySelector('[data-compression-index="'+index+'"]');
    compressionUnmount.push(window.mountSSEICompression(element,{request:!upstream.request_compression||upstream.request_compression==='identity'?null:upstream.request_compression,response:upstream.response_compression||[],returnCompressed:!!upstream.return_compressed,websocket:!!upstream.websocket_compression},value=>{
      upstream.request_compression=value.request||'identity';upstream.response_compression=value.response;upstream.return_compressed=value.returnCompressed;upstream.websocket_compression=!!value.websocket;updateSaveState();
    }));
  });
}
function updateCompressionControls(){
  rulesList.querySelectorAll('[data-field="compression_policy"]').forEach(input=>{
    const rule=rules[Number(input.dataset.ruleIndex)];
    const allowed=Boolean(rule)&&!rule.upstream_id;
    input.disabled=!allowed;
    if(!allowed&&rule?.force_compression)rule.force_compression=false;
    input.value=rule?.force_compression?'zstd':'inherit';
    const hint=input.parentElement.nextElementSibling;
    if(hint)hint.textContent=allowed?'只压缩未压缩的 HTTP 请求正文。':'压缩方式由所选上游设置。';
  });
}
function renderRules(){
  rulesList.innerHTML=rules.map((rule,index)=>{
    const enabled=rule.enabled?'已启用':'已停用';
    const targetMode=rule.target_mode||'default';
    return '<article class="rule-card" data-rule-index="'+index+'"><header class="rule-head"><div class="rule-title"><span class="rule-number">'+String(index+1).padStart(2,'0')+'</span><span class="rule-title-text">模型路由规则</span><span class="rule-badge '+(rule.enabled?'':'off')+'" data-enabled-label>'+(rule.enabled?'已启用':'已停用')+'</span></div><div class="rule-actions"><label class="alias-toggle"><input data-field="enabled" type="checkbox" '+(rule.enabled?'checked':'')+'>启用</label><button type="button" class="tiny" data-action="move-up" aria-label="上移规则" '+(index===0?'disabled':'')+'>↑</button><button type="button" class="tiny" data-action="move-down" aria-label="下移规则" '+(index===rules.length-1?'disabled':'')+'>↓</button><button type="button" class="tiny delete" data-action="remove-rule">删除</button></div></header>'+
      '<div class="rule-body"><div class="rule-fields">'+
      '<label class="field"><span>匹配的模型名称</span><input data-field="model_pattern" class="mono" value="'+escapeHtml(rule.model_pattern||'')+'" placeholder="例如 glm-5.4 或 deepseek/*"><small class="help">支持精确名称或 * 通配符。</small></label>'+
      '<div class="field"><label for="model-alias-'+index+'">实际请求的模型名称</label><input id="model-alias-'+index+'" data-field="model_rewrite" class="mono" value="'+escapeHtml(rule.model_rewrite||'')+'" placeholder="留空则不改写"><label class="alias-toggle"><input data-field="restore_response_model" type="checkbox" '+(rule.restore_response_model?'checked':'')+'>响应回填原模型名</label></div></div>'+
      '<div class="destination"><div class="destination-title">目标服务</div><div class="destination-grid"><label class="field"><span>连接到</span><select data-field="upstream_id"><option value="">默认服务（配置文件）</option>'+upstreams.map(upstream=>'<option value="'+escapeHtml(upstream.id)+'" '+(rule.upstream_id===upstream.id?'selected':'')+'>'+escapeHtml(upstream.name||'未命名上游')+'</option>').join('')+'</select></label>'+
      '<label class="field direct-target" '+(targetMode==='direct'?'':'hidden')+'><span>直连服务地址</span><input data-field="target" class="mono" value="'+escapeHtml(rule.target_draft||rule.target||'')+'" placeholder="https://model.example.com"></label></div></div>'+
      '</div></article>';
  }).join('');
  $('rule-count').textContent=rules.length+' 条规则';
  updateCompressionControls();
  updateSaveState();
}

function updateRuleField(event){
  const index=Number(event.target.closest('[data-rule-index]')?.dataset.ruleIndex);
  const field=event.target.dataset.field;
  if(!Number.isInteger(index)||!field||!rules[index])return;
  if(field==='compression_policy')rules[index].force_compression=event.target.value==='zstd';
  else if(field==='upstream_id'){
    rules[index].upstream_id=event.target.value;
    rules[index].target='';
    rules[index].target_mode='default';
    rules[index].force_compression=false;
    updateCompressionControls();updateSaveState();return;
  }
  else if(field==='target_mode'){
    const rule=rules[index];
    rule.target_mode=event.target.value;
    if(rule.target_mode==='default'){
      if(rule.target)rule.target_draft=rule.target;
      rule.target='';
      rule.force_compression=false;
    }else{
      rule.target=rule.target_draft||rule.target||'';
      rule.force_compression=false;
    }
    renderRules();
    updateSaveState();
    return;
  }
  else rules[index][field]=event.target.type==='checkbox'?event.target.checked:event.target.value;
  if(field==='target')rules[index].target_draft=event.target.value;
  if(field==='model_rewrite')rules[index].rewrite_model=Boolean(event.target.value);
  if(field==='enabled'){
    const badge=event.target.closest('[data-rule-index]').querySelector('[data-enabled-label]');
    badge.textContent=rules[index].enabled?'已启用':'已停用';
    badge.classList.toggle('off',!rules[index].enabled);
  }
  updateCompressionControls();updateSaveState();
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
    form.elements.request_compression.value=value.request_compression||'zstd';
    rules=Array.isArray(value.rules)?value.rules:[];
    upstreams=Array.isArray(value.upstreams)?value.upstreams:[];
    defaultResponseCompression=Array.isArray(value.response_compression)?value.response_compression:[];
    defaultReturnCompressed=!!value.return_compressed;
    defaultWebSocketCompression=!!value.websocket_compression;
    rules.forEach(ensureStableIds);
    updateMode();
    renderUpstreams();
    renderRules();
    savedDraft=draftSnapshot();
    updateSaveState();
  }catch{err.textContent='无法读取配置，请检查客户端配置文件。'}
}

form.querySelectorAll('[name="mode"]').forEach(input=>input.addEventListener('change',()=>{
  updateMode();renderRules();updateSaveState();
}));
form.elements.listen.addEventListener('input',updateSaveState);
form.elements.request_compression.addEventListener('change',updateSaveState);
rulesList.addEventListener('input',event=>{if(event.target.dataset.field)updateRuleField(event)});
rulesList.addEventListener('change',event=>{if(event.target.dataset.field)updateRuleField(event)});
rulesList.addEventListener('click',async event=>{
  const button=event.target.closest('[data-action]');
  if(!button)return;
  const card=button.closest('[data-rule-index]');
  const ruleIndex=Number(card?.dataset.ruleIndex);
  const rule=rules[ruleIndex];
  if(!rule)return;
  switch(button.dataset.action){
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
  rules.push({id:stableId(),source_index:0,enabled:true,model_pattern:'',target:'',target_alias:'',model_rewrite:'',rewrite_model:false,force_compression:false,target_mode:'default',target_draft:''});
  renderRules();updateSaveState();
});
$('add-upstream').addEventListener('click',()=>{upstreams.push({id:stableId(),name:'',url:'',request_compression:'identity'});renderUpstreams();renderRules();updateSaveState()});
$('upstreams-list').addEventListener('input',event=>{
  const index=Number(event.target.closest('[data-upstream-index]')?.dataset.upstreamIndex);
  const field=event.target.dataset.upstreamField;
  if(!field||!upstreams[index])return;
  upstreams[index][field]=event.target.value;
  if(field==='name')renderRules();
  updateSaveState();
});
$('upstreams-list').addEventListener('change',event=>{
  const index=Number(event.target.closest('[data-upstream-index]')?.dataset.upstreamIndex);
  const field=event.target.dataset.upstreamField;
  if(field&&upstreams[index]){upstreams[index][field]=event.target.value;updateSaveState()}
});
$('upstreams-list').addEventListener('click',event=>{
  const button=event.target.closest('[data-remove-upstream]');if(!button)return;
  const index=Number(button.closest('[data-upstream-index]').dataset.upstreamIndex);
  if(rules.some(rule=>rule.upstream_id===upstreams[index].id)){$('route-error').textContent='该上游仍被模型规则使用，请先修改规则。';return}
  upstreams.splice(index,1);renderUpstreams();renderRules();updateSaveState();
});

$('reset').addEventListener('click',async()=>{
  err.textContent='';
  $('route-error').textContent='';
  await loadConfig();
});

$('seal-button').addEventListener('click',async()=>{
  const value=$('seal-value').value;
  const name=$('seal-name').value.trim();
  const ruleIndex=Number($('seal-rule').value)-1;
  const headerIndex=Number($('seal-header').value)-1;
  $('seal-error').textContent='';
  $('seal-output').value='';
  $('seal-copy').disabled=true;
  if(!name||!value||!Number.isInteger(ruleIndex)||!Number.isInteger(headerIndex)||ruleIndex<0||headerIndex<0){
    $('seal-error').textContent='请填写规则位置、请求头位置、名称和明文值。';return;
  }
  $('seal-button').disabled=true;
  try{
    const response=await fetch('./api/seal',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({rule_index:ruleIndex,header_index:headerIndex,name,value})});
    const result=await response.json();
    if(!response.ok)throw new Error(result.error||'加密失败');
    $('seal-output').value=result.secret;
    $('seal-copy').disabled=false;
  }catch(error){$('seal-error').textContent=error.message||'加密失败'}
  finally{$('seal-value').value='';$('seal-button').disabled=false}
});
$('seal-copy').addEventListener('click',async()=>{
  try{await navigator.clipboard.writeText($('seal-output').value);$('seal-error').textContent='已复制密文。'}
  catch{$('seal-error').textContent='复制失败，请手动选择密文。'}
});

window.addEventListener('beforeunload',event=>{if(isDirty){event.preventDefault();event.returnValue=''}});
form.onsubmit=async event=>{
  event.preventDefault();
  err.textContent='';
  const incompleteTarget=rules.find(rule=>rule.target_mode==='direct'&&!rule.target.trim());
  if(incompleteTarget){$('route-error').textContent='请填写直连服务地址，或将目标改为默认服务。';return}
  const button=$('save');
  button.disabled=true;
  try{
    const body=configPayload();
    const response=await fetch('./api/config',{method:'PUT',headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    if(!response.ok){const result=await response.json().catch(()=>({}));throw new Error(result.error||'保存失败')}
    rules.forEach((rule,index)=>{rule.source_index=index+1});
    savedDraft=draftSnapshot();
    updateSaveState();
    $('message').textContent='配置已保存。';
    $('message').className='message';
  }catch(error){err.textContent=error.message||'无法保存配置'}
  finally{updateSaveState()}
};

load();
loadConfig();
setInterval(load,5000);
</script></body></html>`))
