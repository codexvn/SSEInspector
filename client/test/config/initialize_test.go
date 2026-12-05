//go:build libsqlite3

package config_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"sseinspector/client/src/config"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
)

// 初始化使用临时 GPG 密钥，验证令牌和队列始终以密文保存。
func TestInitializeEncryptedConfig(t *testing.T) {
	executable, err := exec.LookPath("gpg")
	if err != nil {
		t.Skip("未安装 GPG")
	}
	conf, err := exec.LookPath("gpgconf")
	if err != nil {
		t.Skip("未安装 gpgconf")
	}
	home := t.TempDir()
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
	t.Cleanup(func() {
		if err := exec.Command(conf, "--homedir", homeArg, "--kill", "gpg-agent").Run(); err != nil {
			t.Errorf("停止临时 GPG 代理失败: %v", err)
		}
	})
	base := []string{"--homedir", homeArg, "--batch", "--no-tty"}
	cmd := exec.Command(executable, append(base, "--pinentry-mode", "loopback", "--passphrase-fd", "0", "--quick-generate-key", "SSEInspector Test <test@example.invalid>", "default", "default", "0")...)
	cmd.Stdin = strings.NewReader("\n")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("生成临时测试密钥失败: %v: %s", err, output)
	}
	output, err := exec.Command(executable, append(base, "--with-colons", "--list-keys")...).Output()
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := ""
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Split(line, ":")
		if len(fields) > 9 && fields[0] == "fpr" {
			fingerprint = fields[9]
			break
		}
	}
	c := valid(t)
	c.GPGPath, c.GPGHome, c.Fingerprint = executable, home, fingerprint
	dir := t.TempDir()
	c.MasterFile, c.QueueFile = filepath.Join(dir, "master.gpg"), filepath.Join(dir, "queue.db")
	path := filepath.Join(dir, "config.json")
	token := []byte("test-secret-value")
	initialized, err := config.Initialize(context.Background(), path, c, token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = config.Initialize(context.Background(), path, c, token); err == nil {
		t.Fatal("初始化不能覆盖现有数据")
	}
	for _, filename := range []string{path, c.MasterFile, c.QueueFile} {
		data, err := os.ReadFile(filename)
		if err != nil || bytes.Contains(data, token) {
			t.Fatalf("数据文件不能包含明文令牌: %v", err)
		}
	}
	loaded, err := config.Load(path)
	if err != nil || loaded.Generation != initialized.Generation {
		t.Fatalf("配置无法重新加载: %v", err)
	}
	master, err := vault.UnlockMasterFile(context.Background(), vault.GPG{Executable: executable, Home: home, Fingerprint: fingerprint}, c.MasterFile)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := vault.Open(master, loaded.Generation, "sync-token", loaded.SyncToken)
	if err != nil || !bytes.Equal(opened, token) {
		t.Fatal("无法解密同步令牌")
	}
	key, err := vault.QueueKey(master)
	if err != nil {
		t.Fatal(err)
	}
	q, err := queue.Open(context.Background(), c.QueueFile, key, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = q.Close(); err != nil {
		t.Fatal(err)
	}

	// 验证命令行初始化和启动实际使用相同的加密配置。
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer upstream.Close()
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listen := probe.Addr().String()
	if err = probe.Close(); err != nil {
		t.Fatal(err)
	}
	cliDir := t.TempDir()
	cli := c
	cli.Listen, cli.SyncURL = listen, "https://127.0.0.1:1"
	cli.Upstreams = []config.Upstream{{ID: "sseinspector", Name: "SSEInspector", URL: upstream.URL, RequestCompression: "zstd"}}
	cli.Rules = []routing.Rule{{Enabled: true, Prefix: "/", UpstreamID: "sseinspector"}}
	cli.MasterFile, cli.QueueFile = filepath.Join(cliDir, "master.gpg"), filepath.Join(cliDir, "queue.db")
	cli.Generation, cli.SyncToken = "", vault.Secret{}
	template, err := json.Marshal(cli)
	if err != nil {
		t.Fatal(err)
	}
	templatePath, configPath := filepath.Join(cliDir, "template.json"), filepath.Join(cliDir, "config.json")
	if err = os.WriteFile(templatePath, template, 0600); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(cliDir, "client.exe")
	build := exec.Command("go", "build", "-tags", "libsqlite3", "-o", exe, "./src")
	build.Dir = filepath.Join("..", "..")
	if output, err = build.CombinedOutput(); err != nil {
		t.Fatalf("构建客户端失败: %v: %s", err, output)
	}
	init := exec.Command(exe, "init", templatePath, configPath)
	init.Stdin = bytes.NewReader(token)
	if output, err = init.CombinedOutput(); err != nil || bytes.Contains(output, token) {
		t.Fatalf("命令行初始化失败或输出了令牌: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	running := exec.CommandContext(ctx, exe, configPath)
	var logs bytes.Buffer
	running.Stdout, running.Stderr = &logs, &logs
	if err = running.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	var success bool
	client := &http.Client{Timeout: time.Second}
	for attempt := 0; attempt < 100; attempt++ {
		response, requestErr := client.Get("http://" + listen + "/v1/models")
		if requestErr == nil {
			body, readErr := io.ReadAll(response.Body)
			response.Body.Close()
			success = readErr == nil && string(body) == "ok"
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	cancel()
	_ = running.Wait() // 取消测试进程会产生预期的退出错误。
	if !success || bytes.Contains(logs.Bytes(), token) {
		t.Fatal("客户端启动、转发失败或输出了令牌")
	}
}
