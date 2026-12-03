package vault

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

var fingerprintPattern = regexp.MustCompile(`^(?:[A-Fa-f0-9]{40}|[A-Fa-f0-9]{64})$`)

// GPG 使用独立的 GnuPG 目录封装主密钥，不在命令参数中传递密钥。
type GPG struct {
	Executable  string
	Home        string
	Fingerprint string
}

func (g GPG) arguments(ctx context.Context) ([]string, error) {
	if g.Executable == "" || !filepath.IsAbs(g.Home) || !fingerprintPattern.MatchString(g.Fingerprint) {
		return nil, errors.New("GPG 程序、密钥目录或完整指纹无效")
	}
	home := g.Home
	if runtime.GOOS == "windows" {
		// Git for Windows 附带的 GPG 使用 MSYS 路径，原生 Windows GPG 保留原路径。
		cmd := exec.CommandContext(ctx, g.Executable, "--version")
		cmd.Stderr = io.Discard
		version, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("检查 GPG 运行环境失败: %w", err)
		}
		for _, line := range strings.Split(string(version), "\n") {
			if strings.HasPrefix(line, "Home: /") {
				volume := filepath.VolumeName(home)
				if len(volume) != 2 || volume[1] != ':' {
					return nil, errors.New("当前 GPG 不支持该密钥目录路径")
				}
				home = "/" + strings.ToLower(volume[:1]) + filepath.ToSlash(home[len(volume):])
				break
			}
		}
	}
	return []string{"--homedir", home, "--batch", "--no-tty"}, nil
}

// Wrap 使用指定的完整公钥指纹加密主密钥。
func (g GPG) Wrap(ctx context.Context, master []byte) ([]byte, error) {
	if len(master) != masterSize {
		return nil, errors.New("主密钥长度无效")
	}
	args, err := g.arguments(ctx)
	if err != nil {
		return nil, err
	}
	args = append(args, "--trust-model", "always", "--encrypt", "--recipient", strings.ToUpper(g.Fingerprint))
	cmd := exec.CommandContext(ctx, g.Executable, args...)
	cmd.Stdin = bytes.NewReader(master)
	// GPG 的诊断信息可能包含本地身份信息，不传入应用日志。
	cmd.Stderr = io.Discard
	output, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("GPG 封装主密钥失败: %w", err)
	}
	return output, nil
}

type keyOutput struct {
	buf bytes.Buffer
}

func (out *keyOutput) Write(p []byte) (int, error) {
	if len(p) > masterSize-out.buf.Len() {
		return 0, errors.New("解密后的主密钥长度无效")
	}
	return out.buf.Write(p)
}

// Unwrap 通过 GPG Agent 解开主密钥，失败时不创建新密钥。
func (g GPG) Unwrap(ctx context.Context, wrapped []byte) ([]byte, error) {
	args, err := g.arguments(ctx)
	if err != nil {
		return nil, err
	}
	args = append(args, "--status-fd", "2", "--decrypt")
	cmd := exec.CommandContext(ctx, g.Executable, args...)
	cmd.Stdin = bytes.NewReader(wrapped)
	var status bytes.Buffer
	cmd.Stderr = &status
	var output keyOutput
	cmd.Stdout = &output
	if err = cmd.Run(); err != nil {
		clear(output.buf.Bytes())
		return nil, fmt.Errorf("GPG 解封主密钥失败: %w", err)
	}
	if output.buf.Len() != masterSize {
		clear(output.buf.Bytes())
		return nil, errors.New("解密后的主密钥长度无效")
	}
	// 子密钥可能执行解密，因此检查状态中的主密钥指纹。
	matched := false
	for _, line := range strings.Split(status.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 4 && fields[0] == "[GNUPG:]" && fields[1] == "DECRYPTION_KEY" &&
			strings.EqualFold(fields[3], g.Fingerprint) {
			matched = true
		}
	}
	if !matched {
		clear(output.buf.Bytes())
		return nil, errors.New("GPG 解密密钥与配置指纹不匹配")
	}
	return output.buf.Bytes(), nil
}
