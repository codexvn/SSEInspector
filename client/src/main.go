// 客户端入口加载已经初始化的加密配置，并运行本机代理、记录同步与管理页面。
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"

	"sseinspector/client/src/config"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/service"
	"sseinspector/client/src/syncclient"
	"sseinspector/client/src/vault"
)

func run(ctx context.Context, path string) (result error) {
	cfg, err := config.Load(path)
	if err != nil {
		return err
	}
	gpg := vault.GPG{Executable: cfg.GPGPath, Home: cfg.GPGHome, Fingerprint: cfg.Fingerprint}
	master, err := vault.UnlockMasterFile(ctx, gpg, cfg.MasterFile)
	if err != nil {
		return err
	}
	defer clear(master)
	key, err := vault.QueueKey(master)
	if err != nil {
		return err
	}
	defer clear(key)
	q, err := queue.Open(ctx, cfg.QueueFile, key, false)
	if err != nil {
		return err
	}
	defer func() { result = errors.Join(result, q.Close()) }()
	token, err := vault.Open(master, cfg.Generation, "sync-token", cfg.SyncToken)
	if err != nil {
		return err
	}
	defer clear(token)
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("本地代理监听失败: %w", err)
	}
	defer listener.Close()
	client := syncclient.NewHTTPClient()
	// 配置页保存时用同一份主密钥加密令牌与请求头；运行时解密后写入发往上游的请求。
	secrets := config.SecretCodec{
		Seal: func(ctx context.Context, id string, plaintext []byte) (vault.Secret, error) {
			return vault.Seal(ctx, master, cfg.Generation, id, plaintext, q)
		},
		Reveal: func(secret vault.Secret) ([]byte, error) {
			return vault.Open(master, cfg.Generation, secret.ID, secret)
		},
	}
	headers, err := config.RuntimeHeaders(cfg, secrets)
	if err != nil {
		return err
	}
	accessKeys, err := config.RuntimeAccessKeys(cfg, secrets)
	if err != nil {
		return err
	}
	if len(accessKeys) == 0 {
		fmt.Fprintln(os.Stderr, "警告：未配置访问密钥，代理将拒绝全部请求；请在管理页面添加")
	}
	return (service.Service{Listener: listener, Queue: q,
		Sender: syncclient.Sender{Client: client, BaseURL: cfg.SyncURL, Token: string(token)},
		Rules:  config.RuntimeRules(cfg, headers),
		DecryptHeaders: func(header http.Header) error {
			return config.DecryptRequestHeaders(cfg, master, header)
		},
		Secrets:    secrets,
		AuthKeys:   accessKeys,
		ConfigPath: path,
		OnError:    func(err error) { fmt.Fprintln(os.Stderr, err) }}).Run(ctx)
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "init" {
		if len(os.Args) < 3 || len(os.Args) > 4 {
			fmt.Fprintln(os.Stderr, "用法：ssei-client init <初始化模板路径> [配置文件路径]；令牌从标准输入读取")
			os.Exit(2)
		}
		output := ""
		if len(os.Args) == 4 {
			output = os.Args[3]
		} else {
			dir, err := config.DefaultDirectory()
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			output = filepath.Join(dir, "config.json")
		}
		info, err := os.Stdin.Stat()
		if err != nil || info.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprintln(os.Stderr, "请通过管道提供同步令牌，避免终端回显")
			os.Exit(1)
		}
		token, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintln(os.Stderr, "读取同步令牌失败")
			os.Exit(1)
		}
		token = bytes.TrimSuffix(bytes.TrimSuffix(token, []byte("\n")), []byte("\r"))
		cfg, err := config.LoadTemplate(os.Args[2])
		if err == nil {
			_, err = config.Initialize(context.Background(), output, cfg, token)
		}
		clear(token)
		if err != nil {
			fmt.Fprintln(os.Stderr, "初始化失败：", err)
			os.Exit(1)
		}
		fmt.Fprintln(os.Stdout, "客户端配置已创建")
		return
	}
	if len(os.Args) > 2 {
		fmt.Fprintln(os.Stderr, "用法：ssei-client [配置文件路径]，或使用 init 初始化")
		os.Exit(2)
	}
	path := ""
	if len(os.Args) == 2 {
		path = os.Args[1]
	} else {
		dir, err := config.DefaultDirectory()
		if err != nil {
			fmt.Fprintln(os.Stderr, "无法确定用户目录")
			os.Exit(1)
		}
		path = filepath.Join(dir, "config.json")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, path); err != nil {
		fmt.Fprintln(os.Stderr, "客户端退出：", err)
		os.Exit(1)
	}
}
