// 客户端入口加载已经初始化的加密配置，并运行内网直连上报服务。
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"

	"sseinspector/client/src/config"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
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
	target, err := url.Parse(cfg.Target)
	if err != nil {
		return errors.New("目标地址无效")
	}
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("本地代理监听失败: %w", err)
	}
	defer listener.Close()
	rules, err := config.RuntimeRules(cfg, nil)
	if err != nil {
		return err
	}
	client := syncclient.NewHTTPClient()
	headerSealer := config.NewHeaderSealer(cfg.Generation, master, q)
	return (service.Service{Listener: listener, Mode: cfg.Mode, Target: target, Queue: q,
		Sender: syncclient.Sender{Client: client, BaseURL: cfg.SyncURL, Token: string(token)},
		Rules:  rules, ResolveHeaders: func(selection routing.Resolved) ([]routing.HeaderRule, error) {
			return config.ResolveHeaders(cfg.Generation, master, selection.RuleIndex, selection.RuleID, selection.Headers)
		},
		CompressRequests: cfg.RequestCompression != "identity", RequestCompression: cfg.RequestCompression,
		ResponseCompression: cfg.ResponseCompression, ReturnCompressed: cfg.ReturnCompressed, WebSocketCompression: cfg.WebSocketCompression, ConfigPath: path,
		SealHeader: headerSealer.SealHeader, SealHeaderStable: headerSealer.SealHeaderFor,
		OnError: func(err error) { fmt.Fprintln(os.Stderr, err) }}).Run(ctx)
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
