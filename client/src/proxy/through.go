// Package proxy 实现客户端显式配置目标的业务代理。
package proxy

import (
	"bytes"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"

	"github.com/klauspost/compress/zstd"

	"sseinspector/client/src/routing"
)

// Through 将请求压缩后送往 SSEInspector，由其恢复正文并访问模型上游。
type Through struct {
	Target           *url.URL
	Transport        *http.Transport
	Rules            []routing.Rule
	ClientToken      string
	CompressRequests bool
	OnError          func(error)
}

func (p Through) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if p.Target == nil || (p.Target.Scheme != "http" && p.Target.Scheme != "https") ||
		p.Target.Host == "" || p.Target.User != nil || p.Target.RawQuery != "" || p.Target.Fragment != "" ||
		p.Transport == nil || !p.Transport.DisableCompression || p.ClientToken == "" ||
		strings.ContainsAny(p.ClientToken, " \t\r\n") || p.OnError == nil {
		http.Error(w, "代理配置无效", http.StatusServiceUnavailable)
		return
	}
	if strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "此代理暂不支持 WebSocket", http.StatusNotImplemented)
		return
	}
	model, body, err := readModel(req, p.Rules)
	if err != nil {
		p.OnError(errors.New("读取请求正文失败"))
		http.Error(w, "请求正文读取失败", http.StatusBadRequest)
		return
	}
	selection := routing.Resolve(model, p.Rules)
	target := p.Target
	if selection.Target != "" {
		if target, err = url.Parse(selection.Target); err != nil {
			http.Error(w, "规则目标地址无效", http.StatusBadRequest)
			return
		}
	}
	if _, err := applyModelAlias(req, body, model, selection.UpstreamModel); err != nil {
		p.OnError(errors.New("请求模型改写失败"))
		http.Error(w, "请求模型或正文无效", http.StatusBadRequest)
		return
	}
	if err := prepareClientRequest(req, p.ClientToken, p.CompressRequests); err != nil {
		p.OnError(errors.New("请求压缩初始化失败"))
		http.Error(w, "代理无法创建请求", http.StatusServiceUnavailable)
		return
	}
	var rewriteErr error
	proxy := httputil.ReverseProxy{
		ErrorLog:      log.New(proxyErrorLog{report: p.OnError}, "", 0),
		Transport:     p.Transport,
		FlushInterval: -1,
		Rewrite: func(out *httputil.ProxyRequest) {
			out.SetURL(target)
			// 逐跳头已由 ReverseProxy 删除，配置规则不能把它们重新加入。
			out.Out.Header, rewriteErr = routing.ApplyHeaders(out.Out.Header, selection.Headers)
			for _, value := range out.In.Header.Values("Connection") {
				for _, name := range strings.Split(value, ",") {
					out.Out.Header.Del(strings.TrimSpace(name))
				}
			}
			out.Out.Header.Set("X-SSEI-Client-Token", p.ClientToken)
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			p.OnError(errors.New("代理流传输失败"))
			http.Error(w, "上游请求失败", http.StatusBadGateway)
		},
	}
	proxy.Transport = roundTripFunc(func(request *http.Request) (*http.Response, error) {
		if rewriteErr != nil {
			return nil, rewriteErr
		}
		return p.Transport.RoundTrip(request)
	})
	proxy.ServeHTTP(w, req)
}

// readModel 读取 JSON 正文并返回顶层 model。没有规则、或正文不允许改写时不读取，返回的 body 为 nil；
// 读取后无法识别模型时返回空模型和已读出的正文，由调用方决定是否改写，不因此拒绝转发。
func readModel(req *http.Request, rules []routing.Rule) (string, []byte, error) {
	if len(rules) == 0 || req.Body == nil || req.Body == http.NoBody || req.ContentLength == 0 ||
		!routing.CanRewriteBody(req.Header) ||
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
	if err != nil {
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

func prepareClientRequest(req *http.Request, token string, compress bool) error {
	req.Header.Del("X-SSEI-Client-Token")
	req.Header.Del("X-SSEI-Transport-Encoding")
	req.Header.Set("X-SSEI-Client-Token", token)
	encoding := strings.TrimSpace(req.Header.Get("Content-Encoding"))
	if !compress || req.Body == nil || req.Body == http.NoBody || req.ContentLength == 0 || (encoding != "" && !strings.EqualFold(encoding, "identity")) {
		return nil
	}
	// 外层压缩只改变传输形态，但签名和校验头仍按原始字节计算，这类请求不能压缩。
	if !routing.CanRewriteBody(req.Header) {
		return nil
	}
	reader, writer := io.Pipe()
	source := req.Body
	encoder, err := zstd.NewWriter(writer)
	if err != nil {
		_ = reader.Close()
		_ = writer.CloseWithError(err)
		return err
	}
	req.Body = reader
	req.ContentLength = -1
	req.Header.Del("Content-Length")
	req.Header.Set("Content-Encoding", "zstd")
	req.Header.Set("X-SSEI-Transport-Encoding", "zstd")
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
