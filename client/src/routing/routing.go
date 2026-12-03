// Package routing 根据模型选择客户端目标，并构造显式配置的请求头。
package routing

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
)

// Rule 按配置顺序匹配模型；星号可以匹配包括斜线在内的任意字符。
type Rule struct {
	Enabled      bool
	ModelPattern string
	TargetID     string
	ModelRewrite string
}

// Selection 同时保留客户端模型和上游模型，以便区分两个观察视图。
type Selection struct {
	TargetID      string
	OriginalModel string
	UpstreamModel string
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

// Select 返回第一个启用且匹配的规则；未命中时使用明确配置的默认目标。
func Select(model, defaultTarget string, rules []Rule) (Selection, error) {
	for _, rule := range rules {
		if !rule.Enabled || !match(rule.ModelPattern, model) {
			continue
		}
		if rule.TargetID == "" {
			return Selection{}, errors.New("模型路由缺少目标")
		}
		result := Selection{TargetID: rule.TargetID, OriginalModel: model, UpstreamModel: model}
		if rule.ModelRewrite != "" {
			result.UpstreamModel = rule.ModelRewrite
		}
		return result, nil
	}
	if defaultTarget == "" {
		return Selection{}, errors.New("模型没有匹配的目标")
	}
	return Selection{TargetID: defaultTarget, OriginalModel: model, UpstreamModel: model}, nil
}

// ModelAliasRule 按客户端模型名选择发给上游的模型名；首条启用规则生效。
type ModelAliasRule struct {
	Enabled      bool   `json:"enabled"`
	ModelPattern string `json:"model_pattern"`
	ModelRewrite string `json:"model_rewrite"`
}

// ApplyModelAlias 返回首个匹配规则的目标模型；未命中时保留原模型。
func ApplyModelAlias(model string, rules []ModelAliasRule) (string, error) {
	for _, rule := range rules {
		if !rule.Enabled || !match(rule.ModelPattern, model) {
			continue
		}
		if rule.ModelRewrite == "" {
			return "", errors.New("模型别名不能为空")
		}
		return rule.ModelRewrite, nil
	}
	return model, nil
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

// HeaderRule 是运行时请求头变换；敏感值必须先从加密配置解密至内存。
type HeaderRule struct {
	Name  string
	Mode  string
	Value string
}

var managedHeaders = map[string]bool{
	"Connection": true, "Content-Encoding": true, "Content-Length": true,
	"Host": true, "Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
	"Proxy-Connection": true, "Proxy-Authenticate": true, "Proxy-Authorization": true,
	"Keep-Alive": true, "Te": true, "Sec-Websocket-Key": true, "Sec-Websocket-Version": true,
	"Sec-Websocket-Extensions": true, "Sec-Websocket-Protocol": true,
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

// ApplyHeaders 按目标规则、模型规则的顺序处理副本，不修改原始请求头。
func ApplyHeaders(original http.Header, target, model []HeaderRule) (http.Header, error) {
	out := make(http.Header, len(original))
	for name, values := range original {
		if !validHeaderName(name) {
			return nil, errors.New("原始请求头名称无效")
		}
		key := http.CanonicalHeaderKey(name)
		out[key] = append(out[key], values...)
	}
	for _, group := range [][]HeaderRule{target, model} {
		for _, rule := range group {
			if !validHeaderName(rule.Name) {
				return nil, errors.New("请求头规则名称无效")
			}
			name := http.CanonicalHeaderKey(rule.Name)
			if managedHeaders[name] {
				return nil, fmt.Errorf("请求头 %s 由协议层管理", name)
			}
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
	}
	// 常见模型接口采用不同的认证头，重复值会导致上游选择凭据的行为不确定。
	for _, name := range []string{"Authorization", "X-Api-Key", "Api-Key", "X-Goog-Api-Key"} {
		if len(out.Values(name)) > 1 {
			return nil, errors.New("请求包含多个同名认证头")
		}
	}
	return out, nil
}
