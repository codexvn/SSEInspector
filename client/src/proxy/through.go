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
	Headers          []routing.HeaderRule
	ModelAliases     []routing.ModelAliasRule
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
	if err := applyModelAlias(req, p.ModelAliases); err != nil {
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
			out.SetURL(p.Target)
			// 逐跳头已由 ReverseProxy 删除，配置规则不能把它们重新加入。
			out.Out.Header, rewriteErr = routing.ApplyHeaders(out.Out.Header, p.Headers, nil)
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

func applyModelAlias(req *http.Request, rules []routing.ModelAliasRule) error {
	if len(rules) == 0 || req.Body == nil || req.Body == http.NoBody || req.ContentLength == 0 ||
		!routing.CanRewriteBody(req.Header) ||
		!strings.Contains(strings.ToLower(req.Header.Get("Content-Type")), "json") ||
		(req.Header.Get("Content-Encoding") != "" && !strings.EqualFold(req.Header.Get("Content-Encoding"), "identity")) {
		return nil
	}
	body, err := io.ReadAll(req.Body)
	closeErr := req.Body.Close()
	if err = errors.Join(err, closeErr); err != nil {
		return err
	}
	model, rewritten, err := routing.RewriteModel(body, "")
	if err != nil {
		return err
	}
	replacement, err := routing.ApplyModelAlias(model, rules)
	if err != nil {
		return err
	}
	if replacement != model {
		_, rewritten, err = routing.RewriteModel(body, replacement)
		if err != nil {
			return err
		}
	}
	req.Body = io.NopCloser(bytes.NewReader(rewritten))
	req.ContentLength = int64(len(rewritten))
	req.Header.Set("Content-Length", strconv.FormatInt(req.ContentLength, 10))
	return nil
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
