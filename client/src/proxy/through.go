// Package proxy 实现客户端显式配置目标的业务代理。
package proxy

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"

	"sseinspector/client/src/routing"
)

// Through 是客户端代理入口：按规则决定每个请求的目标，未命中时返回 404。
// 记录归属由相邻节点返回的链路版本标识决定，上游配置不再区分目标类型。
type Through struct {
	Transport *http.Transport
	Rules     []routing.Rule
	// Direct 承载全部转发和录制逻辑；本入口不再按上游类型分流。
	Direct *Direct
}

func (p Through) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if p.Direct == nil {
		http.Error(w, "代理配置无效", http.StatusServiceUnavailable)
		return
	}
	p.Direct.ServeHTTP(w, req)
}

// selectTarget 是所有代理入口共用的选路步骤：解析规则、未命中返回 404、剥离前缀、校验目标地址。
// 它就地修改请求路径，调用方在它之后不得再依赖原始路径。
func selectTarget(w http.ResponseWriter, req *http.Request, model string, rules []routing.Rule) (routing.Resolved, *url.URL, bool) {
	selection, target, ok := resolveTarget(w, req, model, rules)
	if !ok {
		// 转发去向完全由规则定义；未命中说明规则没有覆盖该路径，不发出任何上游请求。
		// 解析阶段的失败只有未命中和地址非法两种，这里统一返回 404，地址问题由配置校验在启动时拦截。
		http.Error(w, "没有匹配的转发规则", http.StatusNotFound)
		return selection, target, false
	}
	// 前缀由客户端消费：剥离后上游看到的是不含该前缀的路径，服务端规则可与之叠加而互不干扰。
	if selection.PrefixLength > 0 {
		req.URL.Path = req.URL.Path[selection.PrefixLength:]
		if !strings.HasPrefix(req.URL.Path, "/") {
			req.URL.Path = "/" + req.URL.Path
		}
		req.URL.RawPath = ""
	}
	return selection, target, true
}

// resolveTarget 只解析规则并校验地址，不修改请求路径也不写响应。同一条连接上后续按模型名再次选路时
// 必须用它，否则已经剥离过的路径会被再剥一次；连接升级后也无法再写 HTTP 响应。
func resolveTarget(_ http.ResponseWriter, req *http.Request, model string, rules []routing.Rule) (routing.Resolved, *url.URL, bool) {
	selection := routing.Resolve(model, req.URL.Path, rules)
	if selection.RuleIndex < 0 {
		return routing.Resolved{}, nil, false
	}
	target, err := url.Parse(selection.Target)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" ||
		target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		return routing.Resolved{}, nil, false
	}
	return selection, target, true
}

// randomID 为未注入标识生成器的调用方提供随机请求标识。
func randomID() (string, error) {
	var data [16]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(data[:]), nil
}

// readModel 读取 JSON 正文并返回顶层 model。没有规则按模型名匹配或改写正文时不读取，返回的 body 为 nil；
// 只按路径前缀匹配的规则若配置了模型别名，仍需要正文来写入别名，因此同样触发读取。
// 读取后无法识别模型时返回空模型和已读出的正文，由调用方决定是否改写，不因此拒绝转发。
// 带签名或校验头的正文不能改写，但模型名仍用于选路：此时读取后原样放回，body 返回 nil，
// 调用方据此跳过改写和压缩。已压缩的正文无法读取模型名，只能由路径前缀匹配规则。
func readModel(req *http.Request, rules []routing.Rule) (string, []byte, error) {
	needed := false
	for _, rule := range rules {
		// 按模型名匹配的规则需要模型名；带别名的规则需要正文。两者任一成立就读取。
		if rule.Enabled && (rule.ModelPattern != "" || rule.ModelRewrite != "") {
			needed = true
			break
		}
	}
	if !needed || req.Body == nil || req.Body == http.NoBody || req.ContentLength == 0 ||
		!strings.Contains(strings.ToLower(req.Header.Get("Content-Type")), "json") ||
		(req.Header.Get("Content-Encoding") != "" && !strings.EqualFold(req.Header.Get("Content-Encoding"), "identity")) {
		return "", nil, nil
	}
	body, err := io.ReadAll(req.Body)
	closeErr := req.Body.Close()
	if err = errors.Join(err, closeErr); err != nil {
		return "", nil, err
	}
	// 无论是否改写，正文都已经消费，必须放回请求供后续压缩和转发读取。
	req.Body = io.NopCloser(bytes.NewReader(body))
	req.ContentLength = int64(len(body))
	req.Header.Set("Content-Length", strconv.FormatInt(req.ContentLength, 10))
	model, _, err := routing.RewriteModel(body, "")
	// 无论解析是否成功，不允许转换的正文都不能交给改写步骤。
	if !routing.CanRewriteBody(req.Header) {
		return model, nil, nil
	}
	if err != nil {
		// 正文不是可识别的 JSON 时仍保留已读出的字节，调用方据此决定是否改写。
		return "", body, nil
	}
	return model, body, nil
}

// applyModelAlias 在 replacement 非空且与原模型不同时改写正文中的 model 字段，返回是否真的改写；
// body 为 nil 表示请求没有可改写的正文，此时跳过改写，上游和请求头规则仍然生效。
func applyModelAlias(req *http.Request, body []byte, model, replacement string) (bool, error) {
	if body == nil || replacement == "" || replacement == model {
		return false, nil
	}
	_, rewritten, err := routing.RewriteModel(body, replacement)
	if err != nil {
		return false, err
	}
	req.Body = io.NopCloser(bytes.NewReader(rewritten))
	req.ContentLength = int64(len(rewritten))
	req.Header.Set("Content-Length", strconv.FormatInt(req.ContentLength, 10))
	return true, nil
}

func prepareClientRequest(req *http.Request, algorithm string) error {
	req.Header.Del("X-SSEI-Client-Token")
	req.Header.Del("X-Ssei-Client-Token")
	req.Header.Del("X-Ssei-Client-Request-Id")
	req.Header.Del("X-Ssei-Client-Connection-Id")
	req.Header.Del("X-Ssei-Transport-Encoding")
	req.Header.Del("X-SSEI-Transport-Encoding")
	encoding := strings.TrimSpace(req.Header.Get("Content-Encoding"))
	if algorithm == "" || algorithm == "identity" || req.Body == nil || req.Body == http.NoBody || req.ContentLength == 0 || (encoding != "" && !strings.EqualFold(encoding, "identity")) {
		return nil
	}
	// 外层压缩只改变传输形态，但签名和校验头仍按原始字节计算，这类请求不能压缩。
	if !routing.CanRewriteBody(req.Header) {
		return nil
	}
	reader, writer := io.Pipe()
	source := req.Body
	var encoder io.WriteCloser
	switch algorithm {
	case "gzip":
		encoder = gzip.NewWriter(writer)
	case "deflate":
		encoder = zlib.NewWriter(writer)
	case "br":
		encoder = brotli.NewWriter(writer)
	case "zstd":
		var err error
		encoder, err = zstd.NewWriter(writer)
		if err != nil {
			_ = reader.Close()
			_ = writer.CloseWithError(err)
			return err
		}
	default:
		_ = reader.Close()
		_ = writer.Close()
		return errors.New("请求压缩算法不受支持")
	}
	req.Body = reader
	req.ContentLength = -1
	req.Header.Del("Content-Length")
	req.Header.Set("Content-Encoding", algorithm)
	go func() {
		_, copyErr := io.Copy(encoder, source)
		if closeErr := encoder.Close(); copyErr == nil {
			copyErr = closeErr
		}
		if closeErr := source.Close(); copyErr == nil {
			copyErr = closeErr
		}
		_ = writer.CloseWithError(copyErr)
	}()
	return nil
}
