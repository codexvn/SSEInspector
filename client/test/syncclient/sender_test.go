package syncclient_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"sseinspector/client/src/queue"
	"sseinspector/client/src/syncclient"
	"sseinspector/client/src/transport"
)

func testEvent() queue.Event {
	payload := []byte("payload")
	digest := sha256.Sum256(payload)
	return queue.Event{
		RequestID: "request", EventID: "event", Kind: "request.body_chunk",
		Metadata: "{}", Payload: payload, SHA256: hex.EncodeToString(digest[:]),
	}
}

func TestSendAndVerifyReceipt(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/client-sync/v1/events:batch" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("同步请求路径或认证不正确")
		}
		decoded, err := transport.NewDecoder(r.Body, transport.Encoding(r.Header.Get("Content-Encoding")))
		if err != nil {
			t.Error(err)
			return
		}
		defer decoded.Close()
		r.Body = decoded
		reader, err := r.MultipartReader()
		if err != nil {
			t.Error(err)
			return
		}
		part, err := reader.NextPart()
		if err != nil {
			t.Error(err)
			return
		}
		var manifest struct {
			Epoch         string `json:"epoch"`
			RequestID     string `json:"request_id"`
			PayloadSHA256 string `json:"payload_sha256"`
		}
		if err = json.NewDecoder(part).Decode(&manifest); err != nil {
			t.Error(err)
			return
		}
		part, err = reader.NextPart()
		if err != nil {
			t.Error(err)
			return
		}
		payload, err := io.ReadAll(part)
		if err != nil || string(payload) != "payload" || manifest.PayloadSHA256 != testEvent().SHA256 {
			t.Error("同步载荷不正确")
		}
		_, _ = io.WriteString(w, `{"receipts":[{"epoch":"epoch","request_id":"request","committed_through":0}]}`)
	}))
	defer server.Close()
	sender := syncclient.Sender{Client: server.Client(), BaseURL: server.URL, Token: "test-token"}
	receipt, err := sender.Send(context.Background(), "epoch", testEvent())
	if err != nil || receipt.CommittedThrough != 0 {
		t.Fatalf("同步失败: %v", err)
	}
}

func TestRejectInvalidReceiptAndInsecureURL(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"receipts":[{"epoch":"other","request_id":"request","committed_through":0}]}`)
	}))
	defer server.Close()
	sender := syncclient.Sender{Client: server.Client(), BaseURL: server.URL, Token: "test-token"}
	if _, err := sender.Send(context.Background(), "epoch", testEvent()); err == nil {
		t.Fatal("错误的队列世代不能被确认")
	}
	sender.BaseURL = strings.Replace(server.URL, "https:", "http:", 1)
	if _, err := sender.Send(context.Background(), "epoch", testEvent()); err == nil {
		t.Fatal("同步服务不能使用明文 HTTP")
	}
}

func TestSendPreservesServerPathPrefix(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/inspector/client-sync/v1/events:batch" {
			t.Errorf("同步请求没有保留接入路径: %s", r.URL.Path)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, `{"receipts":[{"epoch":"epoch","request_id":"request","committed_through":0}]}`)
	}))
	defer server.Close()
	for _, suffix := range []string{"/inspector", "/inspector/"} {
		sender := syncclient.Sender{Client: server.Client(), BaseURL: server.URL + suffix, Token: "test-token"}
		if _, err := sender.Send(context.Background(), "epoch", testEvent()); err != nil {
			t.Fatalf("通过路径前缀发送同步请求失败: %v", err)
		}
	}
}

func TestDoNotFollowRedirect(t *testing.T) {
	var reached bool
	target := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer target.Close()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	sender := syncclient.Sender{Client: server.Client(), BaseURL: server.URL, Token: "test-token"}
	if _, err := sender.Send(context.Background(), "epoch", testEvent()); err == nil || reached {
		t.Fatal("同步凭据不能跟随重定向")
	}
}
