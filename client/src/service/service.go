// Package service 管理本地代理、事件录制和后台同步的生命周期。
package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/proxy"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
	"sseinspector/client/src/syncclient"
	"sseinspector/client/src/webui"
)

// Service 使用调用方创建的加密队列和监听器；队列的关闭仍由调用方负责。
type Service struct {
	Listener net.Listener
	Mode     string
	Target   *url.URL
	Queue    *queue.Queue
	Sender   syncclient.Sender
	// Rules 保留配置中的密文；命中规则后才由 ResolveHeaders 在转发请求时解密。
	Rules                []routing.Rule
	ResolveHeaders       func(selection routing.Resolved) ([]routing.HeaderRule, error)
	CompressRequests     bool
	RequestCompression   string
	ResponseCompression  []string
	ReturnCompressed     bool
	WebSocketCompression bool
	// ConfigPath 供管理页面读写可编辑配置；为空时配置接口返回不可用。
	ConfigPath string
	// SealHeader 供管理页面加密请求头规则值；为空时加密接口返回不可用。
	SealHeader func(ctx context.Context, index, position int, name string, plaintext []byte) (string, error)
	// SealHeaderStable 为新规则使用稳定标识加密，避免规则重排使密文失效。
	SealHeaderStable func(ctx context.Context, ruleID, headerID, name string, plaintext []byte) (string, error)
	OnError          func(error)
}

func requestID() (string, error) {
	var data [16]byte
	if _, err := rand.Read(data[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(data[:]), nil
}

// 限制浏览器跨站访问和 DNS 重绑定，避免本机代理成为网页的开放转发端。
func localRequest(r *http.Request, port int) bool {
	host, portText, err := net.SplitHostPort(r.Host)
	if err != nil {
		host, portText = strings.Trim(r.Host, "[]"), "80"
	}
	parsed := net.ParseIP(host)
	if !strings.EqualFold(host, "localhost") && (parsed == nil || !parsed.IsLoopback()) {
		return false
	}
	if portText != strconv.Itoa(port) {
		return false
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" && site != "none" {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) > 1 {
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Scheme != "http" || u.User != nil || !strings.EqualFold(u.Host, r.Host) ||
			u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return false
		}
	}
	return true
}

// Run 只监听回环地址；停止时先等待在途请求和录制排空，再停止同步。
func (s Service) Run(ctx context.Context) error {
	if err := s.validate(); err != nil {
		return err
	}
	if _, err := s.Queue.RecoverUnfinished(ctx); err != nil {
		return err
	}
	notify := make(chan struct{}, 1)
	retrySync := make(chan struct{}, 1)
	recorder := capture.New(s.Queue)
	recorder.Notify = notify
	recorder.OnError = func(error) { s.OnError(errors.New("请求录制持久化失败，正在重试")) }
	server, transport := s.buildServer(recorder, retrySync)
	if server == nil {
		return errors.New("客户端运行模式无效")
	}
	defer transport.CloseIdleConnections()

	recorderDone := make(chan error, 1)
	go func() { recorderDone <- recorder.Run(context.Background()) }()
	syncCtx, stopSync := context.WithCancel(context.Background())
	defer stopSync()
	syncDone := make(chan error, 1)
	go func() {
		err := (syncclient.Runner{Queue: s.Queue, Sender: s.Sender, Notify: notify, RetryNow: retrySync,
			OnError: func(error) { s.OnError(errors.New("请求同步失败")) }}).Run(syncCtx)
		if err != nil && !errors.Is(err, context.Canceled) {
			s.OnError(errors.New("后台同步已停止"))
		}
		syncDone <- err
	}()
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(s.Listener) }()
	var serveErr error
	served := false
	select {
	case <-ctx.Done():
	case serveErr = <-serveDone:
		served = true
	}
	// 不设强制关闭时间，避免用户未授权时中断正在传输的请求。
	shutdownErr := server.Shutdown(context.Background())
	if !served {
		serveErr = <-serveDone
	}
	recorder.CloseInput()
	recordErr := <-recorderDone
	stopSync()
	syncErr := <-syncDone
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	if errors.Is(syncErr, context.Canceled) {
		syncErr = nil
	}
	return errors.Join(serveErr, shutdownErr, recordErr, syncErr)
}

// validate 拒绝不完整的配置和非回环监听，避免代理成为对外开放的转发端。
func (s Service) validate() error {
	if s.Listener == nil || s.Queue == nil || s.OnError == nil || s.Target == nil ||
		s.Sender.Client == nil || s.Sender.Token == "" || s.Sender.BaseURL == "" {
		return errors.New("客户端服务配置不完整")
	}
	addr, ok := s.Listener.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.IsLoopback() {
		return errors.New("客户端代理只能监听回环地址")
	}
	return nil
}

// buildServer 按运行模式装配业务代理与本机管理页面；返回的 Transport 由调用方负责关闭空闲连接。
func (s Service) buildServer(recorder *capture.Recorder, retrySync chan struct{}) (*http.Server, *http.Transport) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	mode := s.Mode
	if mode == "" {
		mode = "direct_report"
	}
	var proxyHandler http.Handler
	switch mode {
	default:
		return nil, nil
	case "direct_report":
		proxyHandler = proxy.Direct{Target: s.Target, Transport: transport, Recorder: recorder, Rules: s.Rules, ResolveHeaders: s.ResolveHeaders,
			RequestCompression: s.RequestCompression, ResponseCompression: s.ResponseCompression, ReturnCompressed: s.ReturnCompressed, WebSocketCompression: s.WebSocketCompression,
			NewID: requestID, OnError: s.OnError}
	case "through_sseinspector":
		direct := proxy.Direct{Target: s.Target, Transport: transport, Recorder: recorder, Rules: s.Rules,
			ResolveHeaders: s.ResolveHeaders, WebSocketCompression: s.WebSocketCompression, SSEInspectorToken: s.Sender.Token, NewID: requestID, OnError: s.OnError}
		proxyHandler = proxy.Through{Target: s.Target, Transport: transport, Rules: s.Rules, ResolveHeaders: s.ResolveHeaders, ClientToken: s.Sender.Token,
			Direct: direct, CompressRequests: s.CompressRequests, RequestCompression: s.RequestCompression,
			ResponseCompression: s.ResponseCompression, ReturnCompressed: s.ReturnCompressed, Recorder: recorder, NewID: requestID, OnError: s.OnError}
	}
	management := webui.Handler{
		Config: s.ConfigPath, OnError: s.OnError,
		SealHeader: func(ctx context.Context, index, position int, name string, plaintext []byte) (string, error) {
			if s.SealHeader == nil {
				return "", errors.New("加密接口未配置")
			}
			return s.SealHeader(ctx, index, position, name, plaintext)
		},
		SealHeaderStable: func(ctx context.Context, ruleID, headerID, name string, plaintext []byte) (string, error) {
			if s.SealHeaderStable == nil {
				return "", errors.New("加密接口未配置")
			}
			return s.SealHeaderStable(ctx, ruleID, headerID, name, plaintext)
		},
		Load: func(ctx context.Context) (webui.Snapshot, error) {
			stats, err := s.Queue.Stats(ctx)
			return webui.Snapshot{Mode: mode, Target: s.Target.String(), SyncURL: s.Sender.BaseURL, Queue: stats}, err
		},
		Retry: func() error {
			select {
			case retrySync <- struct{}{}:
			default:
			}
			return nil
		},
	}
	mux := http.NewServeMux()
	mux.Handle("/__ssei/", http.StripPrefix("/__ssei", management))
	mux.HandleFunc("/__ssei", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/__ssei/", http.StatusTemporaryRedirect)
	})
	mux.Handle("/", proxyHandler)
	addr := s.Listener.Addr().(*net.TCPAddr)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !localRequest(r, addr.Port) {
			http.Error(w, "请求来源无效", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})}
	return server, transport
}
