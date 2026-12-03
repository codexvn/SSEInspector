package syncclient_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sseinspector/client/src/syncclient"
)

// writeSelfSigned 生成一天的临时自签证书，返回可直接用于 TLS 服务的证书对。
func writeSelfSigned(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := tls.X509KeyPair(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))
	if err != nil {
		t.Fatal(err)
	}
	return pair
}

// 同步客户端只信任系统根证书：自签 TLS 服务被拒绝，明文 HTTP 服务可用。
func TestNewHTTPClientUsesSystemRootsOnly(t *testing.T) {
	selfSigned := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	selfSigned.TLS = &tls.Config{Certificates: []tls.Certificate{writeSelfSigned(t)}}
	selfSigned.StartTLS()
	defer selfSigned.Close()

	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer plain.Close()

	client := syncclient.NewHTTPClient()
	if _, err := client.Get(selfSigned.URL); err == nil {
		t.Fatal("不应信任系统根之外的自签证书")
	}
	response, err := client.Get(plain.URL)
	if err != nil {
		t.Fatalf("明文 HTTP 服务应可访问: %v", err)
	}
	response.Body.Close()
}
