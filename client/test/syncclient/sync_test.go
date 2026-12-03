//go:build libsqlite3

package syncclient_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"

	"sseinspector/client/src/queue"
	"sseinspector/client/src/syncclient"
	"sseinspector/client/src/transport"
	"sseinspector/client/src/vault"
)

func TestSyncRetainsFailedEventAndDeletesAfterReceipt(t *testing.T) {
	ctx := context.Background()
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	key, err := vault.QueueKey(master)
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(ctx, filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if _, err = q.Append(ctx, "request", "request.started", "{}", nil); err != nil {
		t.Fatal(err)
	}
	if err = q.Finish(ctx, "request"); err != nil {
		t.Fatal(err)
	}
	var fail atomic.Bool
	fail.Store(true)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			Epoch     string `json:"epoch"`
			RequestID string `json:"request_id"`
			Sequence  int64  `json:"sequence"`
		}
		if err = json.NewDecoder(part).Decode(&manifest); err != nil {
			t.Error(err)
			return
		}
		if _, err = io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		if fail.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintf(w, `{"receipts":[{"epoch":%q,"request_id":%q,"committed_through":%d}]}`,
			manifest.Epoch, manifest.RequestID, manifest.Sequence)
	}))
	defer server.Close()
	sender := syncclient.Sender{Client: server.Client(), BaseURL: server.URL, Token: "test-token"}
	if err = syncclient.SyncOnce(ctx, q, sender); err == nil {
		t.Fatal("服务端失败时不能确认事件")
	}
	if _, err = q.Next(ctx); err != nil {
		t.Fatalf("失败后事件必须保留: %v", err)
	}
	fail.Store(false)
	if err = syncclient.SyncOnce(ctx, q, sender); err != nil {
		t.Fatalf("服务端确认后同步失败: %v", err)
	}
	if _, err = q.Next(ctx); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("确认后队列应为空: %v", err)
	}
}

// 服务端确认位置领先时，后续本地事件仍须逐一发送并校验摘要。
func TestSyncDoesNotSkipEventsWhenServerIsAhead(t *testing.T) {
	ctx := context.Background()
	key, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(ctx, filepath.Join(t.TempDir(), "queue.db"), key, true)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	for _, value := range []string{"first", "second"} {
		if _, err = q.Append(ctx, "request", "request.body_chunk", "{}", []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Error(err)
			return
		}
		_, _ = fmt.Fprintf(w, `{"receipts":[{"epoch":%q,"request_id":"request","committed_through":1}]}`, q.Epoch())
	}))
	defer server.Close()
	sender := syncclient.Sender{Client: server.Client(), BaseURL: server.URL, Token: "test-token"}
	if err = syncclient.SyncOnce(ctx, q, sender); err != nil {
		t.Fatal(err)
	}
	next, err := q.Next(ctx)
	if err != nil || next.Sequence != 1 || string(next.Payload) != "second" {
		t.Fatalf("未核验的后续事件被删除: %+v, %v", next, err)
	}
}
