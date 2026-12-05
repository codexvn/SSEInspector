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

// Rule 按配置顺序匹配：ModelPattern 精确匹配模型名，Prefix 匹配路径前缀，两者都填时须同时满足。
// Prefix 命中后从转发路径中剥离，因此同一个前缀只会被消费一次，不会与服务端的前缀规则叠加。
// ModelRewrite 为空表示保留客户端模型名。
type Rule struct {
	ID string `json:"id,omitempty"`
	// SourceIndex 仅供管理页面保存时关联原规则，不写入配置文件。
	SourceIndex  int    `json:"source_index,omitempty"`
	Enabled      bool   `json:"enabled"`
	ModelPattern string `json:"model_pattern"`
	// Prefix 是以单个 / 开头的路径前缀；为空表示不按路径匹配。
	Prefix               string `json:"prefix,omitempty"`
	Target               string `json:"target"`
	UpstreamID           string `json:"upstream_id,omitempty"`
	TargetAlias          string `json:"target_alias,omitempty"`
	ModelRewrite         string `json:"model_rewrite"`
	RewriteModel         *bool  `json:"rewrite_model,omitempty"`
	RestoreResponseModel bool   `json:"restore_response_model,omitempty"`
	ForceCompression     bool   `json:"force_compression,omitempty"`
	// 以下字段由所引用的上游解析，仅在运行时使用。
	RequestCompression   string   `json:"-"`
	ResponseCompression  []string `json:"-"`
	ReturnCompressed     bool     `json:"-"`
	WebSocketCompression bool     `json:"-"`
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
	// PrefixLength 是命中的前缀长度，供代理从转发路径中剥离；未命中前缀时为 0。
	PrefixLength         int
	UpstreamModel        string
	RestoreResponseModel bool
	ForceCompression     bool
	RequestCompression   string
	ResponseCompression  []string
	ReturnCompressed     bool
	WebSocketCompression bool
	RuleIndex            int
	RuleID               string
}

// Validate 拒绝启用了但没有实际作用的规则和不合法的标识；
// 停用的规则在重新启用前不能再修正，因此标识校验不区分启用状态。
func (r Rule) Validate() error {
	if !r.Enabled {
		return r.validateIdentity()
	}
	if (r.ModelPattern == "" && r.Prefix == "") ||
		(r.Target == "" && r.UpstreamID == "" && r.ModelRewrite == "" && !r.ForceCompression) {
		return errors.New("模型规则无效：需要模型名称或路径前缀，以及目标或模型别名之一")
	}
	if r.Prefix != "" && (!strings.HasPrefix(r.Prefix, "/") || strings.HasSuffix(r.Prefix, "/") && r.Prefix != "/" ||
		strings.ContainsAny(r.Prefix, "?#") || strings.Contains(r.Prefix, "//")) {
		return errors.New("路径前缀无效：须以 / 开头、不以 / 结尾且不含查询串")
	}
	return r.validateIdentity()
}

func (r Rule) validateIdentity() error {
	if r.ID != "" && !validID(r.ID) {
		return errors.New("模型规则标识无效")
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

// Resolve 返回首个启用且匹配的规则；未命中时返回 RuleIndex 为 -1 的空结果，由调用方转发到兜底地址。
func Resolve(model, path string, rules []Rule) Resolved {
	for index, rule := range rules {
		if !rule.Enabled {
			continue
		}
		if rule.ModelPattern != "" && rule.ModelPattern != model {
			continue
		}
		if rule.Prefix != "" && !pathHasPrefix(path, rule.Prefix) {
			continue
		}
		modelRewrite := rule.ModelRewrite
		if rule.RewriteModel != nil && !*rule.RewriteModel {
			modelRewrite = ""
		}
		return Resolved{Target: rule.Target, UpstreamModel: modelRewrite, RestoreResponseModel: rule.RestoreResponseModel, ForceCompression: rule.ForceCompression, RequestCompression: rule.RequestCompression, ResponseCompression: rule.ResponseCompression, ReturnCompressed: rule.ReturnCompressed, WebSocketCompression: rule.WebSocketCompression, PrefixLength: len(rule.Prefix),
			RuleIndex: index, RuleID: rule.ID}
	}
	return Resolved{RuleIndex: -1}
}

// pathHasPrefix 要求前缀结束在路径分段边界上，避免 /v1 误匹配 /v10。
func pathHasPrefix(path, prefix string) bool {
	if prefix == "/" {
		return strings.HasPrefix(path, "/")
	}
	return path == prefix || (strings.HasPrefix(path, prefix) && path[len(prefix)] == '/')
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
