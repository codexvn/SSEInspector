// Package service 管理本地代理、事件录制和后台同步的生命周期。
package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"sseinspector/client/src/capture"
	"sseinspector/client/src/config"
	"sseinspector/client/src/proxy"
	"sseinspector/client/src/queue"
	"sseinspector/client/src/routing"
	"sseinspector/client/src/syncclient"
	"sseinspector/client/src/webui"
)

// Service 使用调用方创建的加密队列和监听器；队列的关闭仍由调用方负责。
type Service struct {
	Listener net.Listener
	Queue    *queue.Queue
	Sender   syncclient.Sender
	Rules    []routing.Rule
	// DecryptHeaders 在转发前就地解密带标识的请求头；为空时不解密。
	DecryptHeaders func(header http.Header) error
	// ConfigPath 供管理页面读写可编辑配置；为空时配置接口返回不可用。
	ConfigPath string
	// Secrets 供管理页面读写上游认证令牌与请求头密文。
	Secrets config.SecretCodec
	// AuthKeys 是调用方访问密钥；至少一把，为空时拒绝全部代理请求。
	AuthKeys []string
	OnError  func(error)
}

// syncState 仅保存可公开给本机管理页面的同步状态，不保存网络错误原文。
type syncState struct {
	mu    sync.RWMutex
	value webui.SyncStatus
}

func (s *syncState) set(state string, err error) {
	reason := ""
	if err != nil {
		var status *syncclient.HTTPError
		switch {
		case errors.As(err, &status):
			reason = fmt.Sprintf("同步服务返回 HTTP %d", status.Status)
		case errors.Is(err, syncclient.ErrMissingSequence):
			reason = "服务端未连续确认事件"
		default:
			reason = "同步失败，请检查连接和服务端日志"
		}
	}
	s.mu.Lock()
	s.value = webui.SyncStatus{State: state, Since: time.Now().UTC().Format(time.RFC3339), Reason: reason}
	s.mu.Unlock()
}

func (s *syncState) get() webui.SyncStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.value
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
	syncStatus := &syncState{value: webui.SyncStatus{State: "starting", Since: time.Now().UTC().Format(time.RFC3339)}}
	recorder := capture.New(s.Queue)
	recorder.Notify = notify
	recorder.OnError = func(error) { s.OnError(errors.New("请求录制持久化失败，正在重试")) }
	rules := &ruleSet{}
	rules.Store(s.Rules)
	listeners := &listenerSet{current: s.Listener, generation: 1, results: make(chan serveResult, 8)}
	authKeys := &authKeySet{}
	authKeys.Store(s.AuthKeys)
	server, transport := s.buildServer(recorder, retrySync, rules, authKeys, syncStatus, func() error {
		return s.applyConfig(rules, listeners, authKeys)
	})
	if server == nil {
		return errors.New("客户端运行模式无效")
	}
	listeners.server = server
	defer transport.CloseIdleConnections()

	recorderDone := make(chan error, 1)
	go func() { recorderDone <- recorder.Run(context.Background()) }()
	syncCtx, stopSync := context.WithCancel(context.Background())
	defer stopSync()
	syncDone := make(chan error, 1)
	go func() {
		for {
			err := (syncclient.Runner{Queue: s.Queue, Sender: s.Sender, Notify: notify, RetryNow: retrySync,
				OnState: syncStatus.set, OnError: func(error) { s.OnError(errors.New("请求同步失败")) }}).Run(syncCtx)
			if err == nil || errors.Is(err, context.Canceled) {
				syncDone <- err
				return
			}
			syncStatus.set("stopped", err)
			s.OnError(errors.New("后台同步已停止，等待手动重试"))
			select {
			case <-syncCtx.Done():
				syncDone <- syncCtx.Err()
				return
			case <-retrySync:
			}
		}
	}()
	go func() { listeners.results <- serveResult{1, server.Serve(s.Listener)} }()
	var serveErr error
wait:
	for {
		select {
		case <-ctx.Done():
			break wait
		case result := <-listeners.results:
			// 保存配置换过监听后，旧端口的 Serve 会随监听关闭返回；这类结果属于已被替换的一代。
			if result.generation != listeners.currentGeneration() {
				continue
			}
			serveErr = result.err
			break wait
		}
	}
	// 不设强制关闭时间，避免用户未授权时中断正在传输的请求。
	shutdownErr := server.Shutdown(context.Background())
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
	if s.Listener == nil || s.Queue == nil || s.OnError == nil ||
		s.Sender.Client == nil || s.Sender.Token == "" || s.Sender.BaseURL == "" {
		return errors.New("客户端服务配置不完整")
	}
	addr, ok := s.Listener.Addr().(*net.TCPAddr)
	if !ok || !addr.IP.IsLoopback() {
		return errors.New("客户端代理只能监听回环地址")
	}
	return nil
}

// authKeySet 保存当前生效的访问密钥；保存配置后无需重启即可生效。
type authKeySet struct {
	value atomic.Pointer[[]string]
}

func (a *authKeySet) Store(keys []string) { a.value.Store(&keys) }

func (a *authKeySet) Load() []string {
	if pointer := a.value.Load(); pointer != nil {
		return *pointer
	}
	return nil
}

// ruleSet 保存当前规则快照；保存配置时整体替换，进行中的请求继续使用取到的旧快照。
type ruleSet struct {
	value atomic.Pointer[[]routing.Rule]
}

// Store 发布一份新的规则快照。
func (r *ruleSet) Store(rules []routing.Rule) { r.value.Store(&rules) }

// Load 返回当前规则快照，供每个请求选路。
func (r *ruleSet) Load() []routing.Rule {
	if pointer := r.value.Load(); pointer != nil {
		return *pointer
	}
	return nil
}

// serveResult 是某一代监听上 Serve 的返回；换代后旧一代的返回会被忽略。
type serveResult struct {
	generation int
	err        error
}

// listenerSet 管理当前监听。保存新的监听地址时先绑定新端口，成功后再关闭旧端口，
// 避免配置生效过程中出现端口空档。
type listenerSet struct {
	mu         sync.Mutex
	current    net.Listener
	generation int
	server     *http.Server
	results    chan serveResult
}

// currentGeneration 返回当前生效的监听代数。
func (l *listenerSet) currentGeneration() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.generation
}

// swap 在地址变化时切换到新的监听；地址未变则直接返回。
func (l *listenerSet) swap(addr string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.current != nil && l.current.Addr().String() == addr {
		return nil
	}
	next, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("监听 %s 失败: %w", addr, err)
	}
	previous := l.current
	l.current = next
	l.generation++
	generation := l.generation
	server := l.server
	go func() { l.results <- serveResult{generation, server.Serve(next)} }()
	if previous != nil {
		_ = previous.Close()
	}
	return nil
}

// applyConfig 重新读取配置文件并就地生效；监听地址变化时重新绑定。
func (s Service) applyConfig(rules *ruleSet, listeners *listenerSet, authKeys *authKeySet) error {
	if s.ConfigPath == "" {
		return errors.New("配置文件路径未设置")
	}
	cfg, err := config.Load(s.ConfigPath)
	if err != nil {
		return err
	}
	if err := listeners.swap(cfg.Listen); err != nil {
		return err
	}
	keys, err := config.RuntimeAccessKeys(cfg, s.Secrets)
	if err != nil {
		return err
	}
	authKeys.Store(keys)
	headers, err := config.RuntimeHeaders(cfg, s.Secrets)
	if err != nil {
		return err
	}
	rules.Store(config.RuntimeRules(cfg, headers))
	return nil
}

// buildServer 装配业务代理与本机管理页面；每个请求按命中的规则决定目标，未命中返回 404。
// 返回的 Transport 由调用方负责关闭空闲连接。
func (s Service) buildServer(recorder *capture.Recorder, retrySync chan struct{}, rules *ruleSet, authKeys *authKeySet, status *syncState, apply func() error) (*http.Server, *http.Transport) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = true
	direct := &proxy.Direct{Transport: transport, Recorder: recorder, Rules: s.Rules, RulesFunc: rules.Load,
		DecryptHeaders: s.DecryptHeaders, NewID: requestID, OnError: s.OnError, AuthKeysFunc: authKeys.Load}
	proxyHandler := proxy.Through{Transport: transport, Rules: s.Rules, Direct: direct}
	management := webui.Handler{
		Config: s.ConfigPath, OnError: s.OnError, Apply: apply, Secrets: s.Secrets,
		Load: func(ctx context.Context) (webui.Snapshot, error) {
			stats, err := s.Queue.Stats(ctx)
			return webui.Snapshot{Queue: stats, Sync: status.get()}, err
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
