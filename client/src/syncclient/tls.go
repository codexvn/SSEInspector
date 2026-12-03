package syncclient

import (
	"crypto/tls"
	"net/http"
)

// NewHTTPClient 构造同步用的客户端，使用系统根证书校验 TLS。
// 连接与握手沿用 http.DefaultTransport 的默认值，Client.Timeout 保持为 0，
// 因此不限制整体请求或流式响应时长。
func NewHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: transport}
}
