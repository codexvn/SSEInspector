// Package routing 根据请求中的模型选择上游、改写模型名，并构造显式配置的请求头。
package routing

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// Rule 按配置顺序匹配模型；星号可以匹配包括斜线在内的任意字符。
// Target 为空表示沿用默认上游；ModelRewrite 为空表示保留客户端模型名。
type Rule struct {
	ID string `json:"id,omitempty"`
	// SourceIndex 仅供管理页面保存时关联原规则，不写入配置文件。
	SourceIndex          int    `json:"source_index,omitempty"`
	Enabled              bool   `json:"enabled"`
	ModelPattern         string `json:"model_pattern"`
	Target               string `json:"target"`
	UpstreamID           string `json:"upstream_id,omitempty"`
	TargetAlias          string `json:"target_alias,omitempty"`
	ModelRewrite         string `json:"model_rewrite"`
	RewriteModel         *bool  `json:"rewrite_model,omitempty"`
	RestoreResponseModel bool   `json:"restore_response_model,omitempty"`
	ForceCompression     bool   `json:"force_compression,omitempty"`
	// 以下字段由所引用的上游解析，仅在运行时使用。
	UpstreamKind         string       `json:"-"`
	RequestCompression   string       `json:"-"`
	ResponseCompression  []string     `json:"-"`
	ReturnCompressed     bool         `json:"-"`
	WebSocketCompression bool         `json:"-"`
	Headers              []HeaderRule `json:"headers"`
}

// HeaderRule 是配置文件中的请求头变换。Secret 非空时仅在该规则命中并转发请求时解密。
type HeaderRule struct {
	ID     string `json:"id,omitempty"`
	Name   string `json:"name"`
	Mode   string `json:"mode"`
	Value  string `json:"value,omitempty"`
	Secret string `json:"secret,omitempty"`
	// ValueConfigured 仅在管理页面读取时提示配置中存在明文值，不写回配置文件。
	ValueConfigured bool `json:"value_configured,omitempty"`
}

// Resolved 是单个请求命中的规则结果：上游地址（空表示默认上游）、上游模型名和请求头规则。
type Resolved struct {
	Target string
	// UpstreamKind 标记目标是否为 SSEInspector；Target 为空时由调用方用默认上游补齐。
	UpstreamKind         string
	UpstreamModel        string
	RestoreResponseModel bool
	ForceCompression     bool
	RequestCompression   string
	ResponseCompression  []string
	ReturnCompressed     bool
	WebSocketCompression bool
	RuleIndex            int
	RuleID               string
	Headers              []HeaderRule
}

func match(pattern, value string) bool {
	p, v := []rune(pattern), []rune(value)
	i, j, star, retry := 0, 0, -1, 0
	for j < len(v) {
		if i < len(p) && p[i] == v[j] && p[i] != '*' {
			i++
			j++
		} else if i < len(p) && p[i] == '*' {
			star, retry = i, j
			i++
		} else if star >= 0 {
			retry++
			j, i = retry, star+1
		} else {
			return false
		}
	}
	for i < len(p) && p[i] == '*' {
		i++
	}
	return i == len(p)
}

// Validate 拒绝启用了但没有实际作用的规则，以及任何状态下都不合法的标识与请求头；
// 停用的规则在重新启用前不能再修正，因此标识与请求头校验不区分启用状态。
func (r Rule) Validate() error {
	if !r.Enabled {
		return r.validateIdentity()
	}
	if r.ModelPattern == "" || (r.Target == "" && r.UpstreamID == "" && r.ModelRewrite == "" && len(r.Headers) == 0 && !r.ForceCompression) {
		return errors.New("模型规则无效：需要模式，以及目标、模型别名或请求头之一")
	}
	return r.validateIdentity()
}

func (r Rule) validateIdentity() error {
	if r.ID != "" && !validID(r.ID) {
		return errors.New("模型规则标识无效")
	}
	for _, header := range r.Headers {
		if err := header.Validate(); err != nil {
			return err
		}
		if header.ID != "" && !validID(header.ID) {
			return errors.New("请求头规则标识无效")
		}
	}
	return nil
}

func validID(value string) bool {
	if len(value) != 36 {
		return false
	}
	for i, r := range value {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if r != '-' {
				return false
			}
			continue
		}
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
			return false
		}
	}
	return true
}

// Validate 拒绝协议层管理的请求头、未知操作和不合法的头名称。
// 头值内容的合法性在解密后由 ApplyHeaders 校验，这里不接触明文。
func (h HeaderRule) Validate() error {
	if !validHeaderName(h.Name) {
		return errors.New("请求头规则名称无效")
	}
	if managedHeaders[http.CanonicalHeaderKey(h.Name)] {
		return fmt.Errorf("请求头 %s 由协议层管理", http.CanonicalHeaderKey(h.Name))
	}
	switch h.Mode {
	case "set", "set_if_missing", "remove":
		return nil
	}
	return errors.New("请求头规则操作无效")
}

// Resolve 返回首个启用且匹配的规则；未命中时返回空结果，由调用方沿用默认上游和原始模型。
func Resolve(model string, rules []Rule) Resolved {
	for index, rule := range rules {
		if !rule.Enabled || !match(rule.ModelPattern, model) {
			continue
		}
		modelRewrite := rule.ModelRewrite
		if rule.RewriteModel != nil && !*rule.RewriteModel {
			modelRewrite = ""
		}
		return Resolved{Target: rule.Target, UpstreamKind: rule.UpstreamKind, UpstreamModel: modelRewrite, RestoreResponseModel: rule.RestoreResponseModel, ForceCompression: rule.ForceCompression, RequestCompression: rule.RequestCompression, ResponseCompression: rule.ResponseCompression, ReturnCompressed: rule.ReturnCompressed, WebSocketCompression: rule.WebSocketCompression,
			RuleIndex: index, RuleID: rule.ID, Headers: rule.Headers}
	}
	return Resolved{RuleIndex: -1}
}

// SecretIDFor 使用规则和请求头的稳定标识绑定密文，使 UI 调整规则顺序时密文仍对应原字段。
func SecretIDFor(ruleID, headerID, name string) string {
	return "rule-header:" + strings.ToLower(ruleID) + ":" + strings.ToLower(headerID) + ":" + http.CanonicalHeaderKey(name)
}

var (
	noTransformPattern = regexp.MustCompile(`(?i)\bno-transform\b`)
	sigV4Pattern       = regexp.MustCompile(`(?i)^AWS4-HMAC-SHA256\b`)
	// signedHeaders 的值依赖正文原始字节；改写正文会使校验或签名失效。
	signedHeaders = []string{"Content-MD5", "Digest", "Content-Digest", "Repr-Digest", "Signature", "Signature-Input"}
)

// CanRewriteBody 报告请求是否允许改写正文：带禁止转换声明、SigV4 签名或正文校验头的请求必须保持原样。
func CanRewriteBody(header http.Header) bool {
	if noTransformPattern.MatchString(header.Get("Cache-Control")) || sigV4Pattern.MatchString(header.Get("Authorization")) {
		return false
	}
	for _, name := range signedHeaders {
		if len(header.Values(name)) > 0 {
			return false
		}
	}
	return true
}

var managedHeaders = map[string]bool{
	"Connection": true, "Content-Encoding": true, "Content-Length": true,
	"Host": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
	"Proxy-Connection": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Keep-Alive": true, "Te": true, "Sec-Websocket-Key": true, "Sec-Websocket-Version": true,
	"Sec-Websocket-Extensions": true, "Sec-Websocket-Protocol": true,
	"X-Ssei-Client-Token": true, "X-Ssei-Transport-Encoding": true, "X-Ssei-Client-Request-Id": true, "X-Ssei-Client-Connection-Id": true,
}

func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	for _, c := range []byte(name) {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') || strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c))) {
			return false
		}
	}
	return true
}

// ApplyHeaders 按规则顺序处理副本，不修改原始请求头。
func ApplyHeaders(original http.Header, rules []HeaderRule) (http.Header, error) {
	out := make(http.Header, len(original))
	for name, values := range original {
		if !validHeaderName(name) {
			return nil, errors.New("原始请求头名称无效")
		}
		key := http.CanonicalHeaderKey(name)
		out[key] = append(out[key], values...)
	}
	for _, rule := range rules {
		if !validHeaderName(rule.Name) {
			return nil, errors.New("请求头规则名称无效")
		}
		name := http.CanonicalHeaderKey(rule.Name)
		if managedHeaders[name] {
			return nil, fmt.Errorf("请求头 %s 由协议层管理", name)
		}
		// net/http 在发送时会拒绝含控制字符的头值；提前校验让错误落在配置阶段而不是请求阶段。
		for _, c := range []byte(rule.Value) {
			if (c < 32 && c != '\t') || c == 127 {
				return nil, errors.New("请求头值包含非法控制字符")
			}
		}
		switch rule.Mode {
		case "set":
			out.Set(name, rule.Value)
		case "set_if_missing":
			if _, exists := out[name]; !exists {
				out.Set(name, rule.Value)
			}
		case "remove":
			out.Del(name)
		default:
			return nil, errors.New("请求头规则操作无效")
		}
	}
	return out, nil
}
