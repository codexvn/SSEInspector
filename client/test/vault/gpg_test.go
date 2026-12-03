package vault_test

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"sseinspector/client/src/vault"
)

// 使用一次性的无口令测试密钥验证 GPG 封装；正式密钥必须设置口令。
func TestGPGWrapAndUnwrap(t *testing.T) {
	executable, err := exec.LookPath("gpg")
	if err != nil {
		t.Skip("未安装 GPG")
	}
	conf, err := exec.LookPath("gpgconf")
	if err != nil {
		t.Skip("未安装 GPG 配套的 gpgconf，无法清理测试代理")
	}
	home, err := filepath.Abs(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gpg := vault.GPG{Executable: executable, Home: home, Fingerprint: strings.Repeat("A", 40)}
	homeArg := home
	if runtime.GOOS == "windows" {
		version, err := exec.Command(executable, "--version").Output()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(version), "Home: /") {
			volume := filepath.VolumeName(home)
			homeArg = "/" + strings.ToLower(volume[:1]) + filepath.ToSlash(home[len(volume):])
		}
	}
	// 仅停止该临时密钥目录创建的代理，再由测试框架清理目录。
	t.Cleanup(func() {
		if err := exec.Command(conf, "--homedir", homeArg, "--kill", "gpg-agent").Run(); err != nil {
			t.Errorf("停止测试 GPG 代理失败: %v", err)
		}
	})
	base := []string{"--homedir", homeArg, "--batch", "--no-tty"}
	args := append(base, "--pinentry-mode", "loopback", "--passphrase-fd", "0",
		"--quick-generate-key", "SSEInspector Test <test@example.invalid>", "default", "default", "0")
	cmd := exec.Command(executable, args...)
	cmd.Stdin = strings.NewReader("\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成测试密钥失败: %v: %s", err, out)
	}
	list := exec.Command(executable, append(base, "--with-colons", "--list-keys")...)
	output, err := list.Output()
	if err != nil {
		t.Fatal(err)
	}
	var fingerprint string
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) > 9 && fields[0] == "fpr" {
			fingerprint = fields[9]
			break
		}
	}
	gpg.Fingerprint = fingerprint
	master, err := vault.GenerateMaster()
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := gpg.Wrap(context.Background(), master)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wrapped, master) {
		t.Fatal("封装结果不能包含明文密钥")
	}
	unwrapped, err := gpg.Unwrap(context.Background(), wrapped)
	if err != nil || !bytes.Equal(unwrapped, master) {
		t.Fatalf("主密钥解封失败: %v", err)
	}
	wrongIdentity := gpg
	wrongIdentity.Fingerprint = strings.Repeat("B", len(fingerprint))
	if _, err = wrongIdentity.Unwrap(context.Background(), wrapped); err == nil {
		t.Fatal("解密密钥的主指纹不匹配时应失败")
	}
	keyFile := filepath.Join(t.TempDir(), "master.gpg")
	fileMaster, err := vault.CreateMasterFile(context.Background(), gpg, keyFile)
	if err != nil {
		t.Fatal(err)
	}
	encrypted, err := os.ReadFile(keyFile)
	if err != nil || bytes.Contains(encrypted, fileMaster) {
		t.Fatal("密钥文件不能包含明文主密钥")
	}
	if _, err = vault.CreateMasterFile(context.Background(), gpg, keyFile); !errors.Is(err, fs.ErrExist) || strings.Contains(err.Error(), keyFile) {
		t.Fatalf("创建密钥不得覆盖已有文件，错误不应泄露路径: %v", err)
	}
	opened, err := vault.UnlockMasterFile(context.Background(), gpg, keyFile)
	if err != nil || !bytes.Equal(opened, fileMaster) {
		t.Fatalf("密钥文件解锁失败: %v", err)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	if _, err = vault.UnlockMasterFile(context.Background(), gpg, missing); !errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), missing) {
		t.Fatalf("缺失密钥不能自动重新生成，错误不应泄露路径: %v", err)
	}
	wrapped[len(wrapped)-1] ^= 1
	if _, err = gpg.Unwrap(context.Background(), wrapped); err == nil {
		t.Fatal("篡改后的密文不应解封成功")
	}
}
