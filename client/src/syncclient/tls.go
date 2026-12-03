package syncclient

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
)

// NewHTTPClient 构造同步用的客户端。连接与握手沿用 http.DefaultTransport 的默认值，
// Client.Timeout 保持为 0，因此不限制整体请求或流式响应时长。
// caFile 为空时使用系统根证书；否则把 PEM 中的证书追加到系统根，公网 CA 仍然可用。
func NewHTTPClient(caFile string) (*http.Client, error) {
	roots, err := loadRoots(caFile)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: transport}, nil
}

func loadRoots(caFile string) (*x509.CertPool, error) {
	system, err := x509.SystemCertPool()
	if err != nil {
		return nil, fmt.Errorf("读取系统根证书失败: %w", err)
	}
	if caFile == "" {
		return system, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, errors.New("无法读取自定义 CA 文件")
	}
	if !system.AppendCertsFromPEM(pem) {
		return nil, errors.New("自定义 CA 文件不包含可用的 PEM 证书")
	}
	return system, nil
}
