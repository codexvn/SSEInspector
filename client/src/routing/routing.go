// Package routing 根据请求中的模型选择上游、改写模型名，并处理请求头密文。
package routing

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// Rule 是分流中的一条：Prefix 是一级（路径前缀），二级条件是模型名或路径模式。
// 前缀必填且在命中后从转发路径中剥离。二级条件分两类：
// 模型规则按请求正文的模型名精确或正则匹配，可改写模型名并回填响应。
// 路径规则按请求路径匹配（类似 nginx location），
// 用于把非模型接口转发到其他上游，不读取也不改写正文。
type Rule struct {
	ID string `json:"id,omitempty"`
	// SourceIndex 仅供管理页面保存时关联原规则，不写入配置文件。
	SourceIndex int  `json:"source_index,omitempty"`
	Enabled     bool `json:"enabled"`
	// Prefix 是一级匹配的路径前缀，必填；命中后从转发路径中剥离。
	Prefix        string         `json:"prefix"`
	ModelPattern  string         `json:"model_pattern"`
	CompiledModel *regexp.Regexp `json:"-"`
	// PathPattern 非空时表示路径规则：按请求路径匹配，可写 /v1/models 这类精确路径或 /static/* 这类前缀。
	// 路径规则与模型规则互斥，同一路径下按规则顺序取第一条命中项。
	PathPattern          string `json:"path_pattern,omitempty"`
	Target               string `json:"target"`
	UpstreamID           string `json:"upstream_id,omitempty"`
	TargetAlias          string `json:"target_alias,omitempty"`
	ModelRewrite         string `json:"model_rewrite"`
	RewriteModel         *bool  `json:"rewrite_model,omitempty"`
	RestoreResponseModel bool   `json:"restore_response_model,omitempty"`
	ForceCompression     bool   `json:"force_compression,omitempty"`
	// 以下字段由所引用的上游解析，仅在运行时使用。
	Headers              []Header `json:"-"`
	RequestCompression   string   `json:"-"`
	ResponseCompression  []string `json:"-"`
	ReturnCompressed     bool     `json:"-"`
	WebSocketCompression bool     `json:"-"`
	// HideChainHeaders 为真时，转发给该上游的请求不带 X-Ssei-* 客户端标识头。
	HideChainHeaders bool `json:"-"`
}

// Header 是转发到某个上游时写入的请求头明文，只在运行时存在。
type Header struct {
	Name  string
	Value string
}

// ErrLegacyHeaderOverrides 提示旧版规则内的请求头覆盖需要由调用方配置替代。
var ErrLegacyHeaderOverrides = errors.New("模型规则中的请求头覆盖已停用，请移除 headers，并在调用工具中配置凭据")

// UnmarshalJSON 接受旧版自动生成的空 headers，避免未使用旧功能的配置无法启动。
// 非空覆盖不能静默忽略，否则会改变请求目标收到的凭据。
func (r *Rule) UnmarshalJSON(data []byte) error {
	type ruleValue Rule
	var value struct {
		*ruleValue
		Headers json.RawMessage `json:"headers"`
	}
	value.ruleValue = (*ruleValue)(r)
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	if len(value.Headers) != 0 {
		var oldHeaders []json.RawMessage
		if err := json.Unmarshal(value.Headers, &oldHeaders); err != nil || len(oldHeaders) != 0 {
			return ErrLegacyHeaderOverrides
		}
	}
	return nil
}

// Resolved 是单个请求命中的规则结果，包含上游地址和上游模型名。
type Resolved struct {
	Target string
	// PrefixLength 是命中的前缀长度，供代理从转发路径中剥离。
	PrefixLength         int
	UpstreamModel        string
	RestoreResponseModel bool
	// PathRule 表示命中项是路径规则：转发时不读写正文，也不涉及模型名。
	PathRule             bool
	ForceCompression     bool
	RequestCompression   string
	ResponseCompression  []string
	ReturnCompressed     bool
	WebSocketCompression bool
	// HideChainHeaders 表示本次转发隐藏客户端标识头。
	HideChainHeaders bool
	Headers          []Header
	RuleIndex        int
	RuleID           string
}

// Validate 拒绝启用了但没有实际作用的规则和不合法的标识；
// 停用的规则在重新启用前不能再修正，因此标识校验不区分启用状态。
func (r Rule) Validate() error {
	if !r.Enabled {
		return r.validateIdentity()
	}
	// 前缀是一级匹配条件，必填：它决定这条规则覆盖哪些路径，也决定转发时剥离哪一段。
	if r.Prefix == "" {
		return errors.New("路径前缀必填：覆盖全部路径请填写 /")
	}
	if !strings.HasPrefix(r.Prefix, "/") || strings.HasSuffix(r.Prefix, "/") && r.Prefix != "/" ||
		strings.ContainsAny(r.Prefix, "?#") || strings.Contains(r.Prefix, "//") {
		return errors.New("路径前缀无效：须以 / 开头、不以 / 结尾且不含查询串")
	}
	if r.PathPattern != "" {
		// 路径规则只按路径转发，读写模型名会让同一前缀下的两类规则互相干扰。
		if r.ModelPattern != "" || r.ModelRewrite != "" || (r.RewriteModel != nil && *r.RewriteModel) || r.RestoreResponseModel {
			return errors.New("路径规则不能同时配置模型名称或模型改写")
		}
		if err := validatePathPattern(r.PathPattern); err != nil {
			return err
		}
		if r.Target == "" && r.UpstreamID == "" {
			return errors.New("路径规则需要选择上游")
		}
		return r.validateIdentity()
	}
	if strings.TrimSpace(r.ModelPattern) == "" {
		return errors.New("请求中的模型名称必填")
	}
	if _, err := regexp.Compile("\\A(?:" + r.ModelPattern + ")\\z"); err != nil {
		return fmt.Errorf("模型名称正则无效: %w", err)
	}
	if r.Target == "" && r.UpstreamID == "" && r.ModelRewrite == "" && !r.ForceCompression {
		return errors.New("请选择上游服务，或填写实际请求的模型名称")
	}
	return r.validateIdentity()
}

// validatePathPattern 接受两种写法：以 / 开头的完整路径（精确匹配），末尾带 * 表示前缀匹配。
func validatePathPattern(pattern string) error {
	if !strings.HasPrefix(pattern, "/") {
		return errors.New("路径规则须以 / 开头，例如 /v1/models 或 /static/*")
	}
	if strings.ContainsAny(pattern, " \t\r\n?#") || strings.Contains(pattern, "**") || strings.Contains(pattern, "*") && !strings.HasSuffix(pattern, "*") {
		return errors.New("路径规则无效：只支持末尾一个 * 表示前缀匹配")
	}
	return nil
}

func (r Rule) validateIdentity() error {
	if r.ID != "" && !validID(r.ID) {
		return errors.New("规则标识无效")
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

// Resolve 按配置顺序返回首个启用、前缀与二级条件都匹配的规则；未命中时 RuleIndex 为 -1。
// 前缀是一级条件；二级条件为模型名或路径模式。
func Resolve(model, path string, rules []Rule) Resolved {
	// 前缀按配置顺序选择，默认路径仅在该前缀下其他规则未命中时使用。
	prefix := ""
	for _, rule := range rules {
		if rule.Enabled && pathHasPrefix(path, rule.Prefix) {
			prefix = rule.Prefix
			break
		}
	}
	if prefix == "" {
		return Resolved{RuleIndex: -1}
	}
	defaultIndex := -1
	for index, rule := range rules {
		if !rule.Enabled || rule.Prefix != prefix {
			continue
		}
		if rule.PathPattern == "/*" {
			if defaultIndex < 0 {
				defaultIndex = index
			}
			continue
		}
		if rule.PathPattern != "" {
			relativePath := strings.TrimPrefix(path, rule.Prefix)
			if !strings.HasPrefix(relativePath, "/") {
				relativePath = "/" + relativePath
			}
			if !matchPath(rule.PathPattern, relativePath) {
				continue
			}
			return Resolved{Target: rule.Target, ForceCompression: rule.ForceCompression, RequestCompression: rule.RequestCompression, ResponseCompression: rule.ResponseCompression, ReturnCompressed: rule.ReturnCompressed, WebSocketCompression: rule.WebSocketCompression, HideChainHeaders: rule.HideChainHeaders, Headers: rule.Headers, PrefixLength: len(rule.Prefix), PathRule: true,
				RuleIndex: index, RuleID: rule.ID}
		}
		if !matchModel(rule, model) {
			continue
		}
		modelRewrite := rule.ModelRewrite
		if rule.RewriteModel != nil && !*rule.RewriteModel {
			modelRewrite = ""
		}
		return Resolved{Target: rule.Target, UpstreamModel: modelRewrite, RestoreResponseModel: rule.RestoreResponseModel, ForceCompression: rule.ForceCompression, RequestCompression: rule.RequestCompression, ResponseCompression: rule.ResponseCompression, ReturnCompressed: rule.ReturnCompressed, WebSocketCompression: rule.WebSocketCompression, HideChainHeaders: rule.HideChainHeaders, Headers: rule.Headers, PrefixLength: len(rule.Prefix),
			RuleIndex: index, RuleID: rule.ID}
	}
	if defaultIndex >= 0 {
		rule := rules[defaultIndex]
		return Resolved{Target: rule.Target, ForceCompression: rule.ForceCompression, RequestCompression: rule.RequestCompression, ResponseCompression: rule.ResponseCompression, ReturnCompressed: rule.ReturnCompressed, WebSocketCompression: rule.WebSocketCompression, HideChainHeaders: rule.HideChainHeaders, Headers: rule.Headers, PrefixLength: len(rule.Prefix), PathRule: true, RuleIndex: defaultIndex, RuleID: rule.ID}
	}
	return Resolved{RuleIndex: -1}
}

// pathHasPrefix 要求前缀结束在路径分段边界上，避免 /v1 误匹配 /v10。
// 空前缀不参与匹配：规则校验要求启用规则必须填写前缀。
func pathHasPrefix(path, prefix string) bool {
	if prefix == "" {
		return false
	}
	if prefix == "/" {
		return strings.HasPrefix(path, "/")
	}
	return path == prefix || (strings.HasPrefix(path, prefix) && len(path) > len(prefix) && path[len(prefix)] == '/')
}

// matchPath 匹配路径规则：/static/* 这类末尾星号按分段前缀匹配，其余为精确匹配。
func matchPath(pattern, path string) bool {
	if pattern == "*" {
		return true
	}
	if !strings.HasSuffix(pattern, "*") {
		return path == pattern
	}
	literal := strings.TrimSuffix(pattern, "*")
	if !strings.HasSuffix(literal, "/") {
		return pathHasPrefix(path, literal)
	}
	return strings.HasPrefix(path, literal) || path == strings.TrimSuffix(literal, "/")
}

// matchModel 对模型名做正则完整匹配；空模式供 WebSocket 握手探测使用。
func matchModel(rule Rule, model string) bool {
	pattern := rule.ModelPattern
	if model == "" && pattern != "" {
		return false
	}
	if pattern == "" {
		return true
	}
	compiled := rule.CompiledModel
	if compiled == nil {
		var err error
		compiled, err = regexp.Compile("\\A(?:" + pattern + ")\\z")
		if err != nil {
			return false
		}
	}
	return compiled.MatchString(model)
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

// DecryptHeaders 就地检查请求头。值带 ssei_enc_v1. 标识时用主密钥解密并替换；
// 不带标识的值原样保留。带标识但无法解密的值返回错误，调用方应拒绝请求，
// 避免把密文当凭据发给上游。明文字节用完即清理。
func DecryptHeaders(header http.Header, open func(value string) ([]byte, bool, error)) error {
	for key, values := range header {
		for index, value := range values {
			plaintext, wrapped, err := open(value)
			if err != nil {
				return fmt.Errorf("请求头 %s 解密失败: %w", key, err)
			}
			prefix := ""
			if !wrapped {
				// 客户端常把配置中的令牌拼接到认证方案后，例如 Bearer <密文>。
				// 保留原有方案与空白，仅解密令牌部分。
				if separator := strings.IndexAny(value, " \t"); separator > 0 {
					rest := strings.TrimLeft(value[separator:], " \t")
					prefix = value[:len(value)-len(rest)]
					plaintext, wrapped, err = open(rest)
					if err != nil {
						return fmt.Errorf("请求头 %s 解密失败: %w", key, err)
					}
				}
			}
			if !wrapped {
				continue
			}
			// 解密后的值会原样发给上游，控制字符会让 net/http 拒绝整个请求，提前报告更明确。
			for _, c := range plaintext {
				if (c < 32 && c != '\t') || c == 127 {
					clear(plaintext)
					return fmt.Errorf("请求头 %s 解密后的值包含非法控制字符", key)
				}
			}
			header[key][index] = prefix + string(plaintext)
			clear(plaintext)
		}
	}
	return nil
}
