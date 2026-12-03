package vault_test

import (
	"bytes"
	"testing"

	"sseinspector/client/src/vault"
)

func TestQueueKeyDerivation(t *testing.T) {
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	queue, err := vault.QueueKey(master)
	if err != nil {
		t.Fatal(err)
	}
	again, err := vault.QueueKey(master)
	if err != nil || !bytes.Equal(queue, again) {
		t.Fatal("同一主密钥派生的队列密钥应一致")
	}
	if _, err = vault.QueueKey([]byte("short")); err == nil {
		t.Fatal("无效主密钥应被拒绝")
	}
}
