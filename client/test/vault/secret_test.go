//go:build libsqlite3

package vault_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"net/url"
	"path/filepath"
	"testing"

	"sseinspector/client/src/queue"
	"sseinspector/client/src/vault"
)

// 不同凭据和重启后的加密共用同一个持久化 nonce 集合。
func TestSecretNonceSurvivesQueueRestart(t *testing.T) {
	ctx := context.Background()
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	key, err := vault.QueueKey(master)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "queue.db")
	q, err := queue.Open(ctx, path, key, true)
	if err != nil {
		t.Fatal(err)
	}
	first, err := vault.Seal(ctx, master, "generation", "credential", []byte("test-secret"), q)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}
	filePath := filepath.ToSlash(path)
	if filepath.VolumeName(path) != "" {
		filePath = "/" + filePath
	}
	uri := url.URL{Scheme: "file", Path: filePath}
	values := url.Values{}
	values.Set("hexkey", hex.EncodeToString(key))
	uri.RawQuery = values.Encode()
	db, err := sql.Open("sqlite3", uri.String())
	if err != nil {
		t.Fatal(err)
	}
	var count int
	err = db.QueryRowContext(ctx, "SELECT COUNT(*) FROM credential_nonces WHERE nonce = ?", first.Nonce).Scan(&count)
	if closeErr := db.Close(); err == nil {
		err = closeErr
	}
	if err != nil || count != 1 {
		t.Fatalf("nonce 没有持久化到队列: count=%d, err=%v", count, err)
	}
	q, err = queue.Open(ctx, path, key, false)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	second, err := vault.Seal(ctx, master, "generation", "credential", []byte("second"), q)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first.Nonce, second.Nonce) {
		t.Fatal("重启后不应重复使用 nonce")
	}
	plaintext, err := vault.Open(master, "generation", "credential", first)
	if err != nil || string(plaintext) != "test-secret" {
		t.Fatalf("凭据解密失败: %v", err)
	}
	if _, err = vault.Open(master, "generation", "other", first); err == nil {
		t.Fatal("不同凭据标识不应解密成功")
	}
	other, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	if _, err = vault.Open(other, "generation", "credential", first); err == nil {
		t.Fatal("错误主密钥不应解密成功")
	}
	if _, err = vault.Seal(ctx, other, "generation", "credential", []byte("secret"), q); err == nil {
		t.Fatal("不匹配的主密钥不能使用此队列分配 nonce")
	}
	first.Ciphertext[0] ^= 1
	if _, err = vault.Open(master, "generation", "credential", first); err == nil {
		t.Fatal("篡改后的密文不应解密成功")
	}
	if _, err = vault.Seal(ctx, master, "generation", "credential", nil, nil); err == nil {
		t.Fatal("没有持久化队列时不能加密")
	}
}
