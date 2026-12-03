//go:build !libsqlite3

package queue_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"sseinspector/client/src/queue"
)

func TestRejectPlainSQLiteBeforeCreatingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "queue.db")
	if q, err := queue.Open(context.Background(), path, make([]byte, 32), true); err == nil {
		q.Close()
		t.Fatal("普通 SQLite 不能打开加密队列")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("检查驱动时不能创建明文数据库: %v", err)
	}
}
