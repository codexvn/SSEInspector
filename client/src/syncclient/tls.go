package syncclient

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"
)

// 建连与等待响应头的上限；只约束握手和首字节前的等待，不限制流式响应总时长。
const (
	dialTimeout         = 10 * time.Second
	tlsHandshakeTimeout = 10 * time.Second
	responseHeaderWait  = 30 * time.Second
)

// NewHTTPClient 构造同步用的客户端。caFile 为空时沿用系统根证书；否则把 PEM 中的
// 证书追加到系统根，既保留公网 CA 又能识别私有 CA 或自签证书。
func NewHTTPClient(caFile string) (*http.Client, error) {
	roots, err := loadRoots(caFile)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	transport.ResponseHeaderTimeout = responseHeaderWait
	transport.TLSHandshakeTimeout = tlsHandshakeTimeout
	return &http.Client{Transport: transport, Timeout: 0}, nil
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
