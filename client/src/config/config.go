// Package config 读取客户端启动配置；凭据只能以加密形式保存。
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
)

var fingerprint = regexp.MustCompile(`^(?:[A-Fa-f0-9]{40}|[A-Fa-f0-9]{64})$`)

// DefaultDirectory 是客户端配置、密钥和队列的默认位置。
func DefaultDirectory() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New("无法确定用户目录")
	}
	return filepath.Join(home, ".sseinspector-client"), nil
}

// currentVersion 是当前配置版本。版本 1 的运行模式与顶层目标地址已并入上游列表，不做迁移：
// 版本 1 的配置文件会被拒绝，需要按当前版本重新初始化。
const currentVersion = 2

// SSEInspectorKind 标记把请求送往 SSEInspector 的上游；其余上游由客户端直连并上报记录。
const SSEInspectorKind = "sseinspector"

// Config 描述本机代理的启动参数，不包含明文凭据。转发目标只来自 Upstreams：
// 命中规则时使用规则引用的上游，未命中时使用 SSEInspector 上游。
type Config struct {
	Version     int            `json:"version"`
	Listen      string         `json:"listen"`
	SyncURL     string         `json:"sync_url"`
	GPGPath     string         `json:"gpg_path"`
	GPGHome     string         `json:"gpg_home"`
	Fingerprint string         `json:"fingerprint"`
	MasterFile  string         `json:"master_file"`
	QueueFile   string         `json:"queue_file"`
	Generation  string         `json:"generation"`
	SyncToken   vault.Secret   `json:"sync_token"`
	Upstreams   []Upstream     `json:"upstreams"`
	Rules       []routing.Rule `json:"rules"`
}

// Upstream 是可由多条模型规则共同引用的目标服务。
type Upstream struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	URL  string `json:"url"`
	// Kind 为 SSEInspectorKind 时请求经 SSEInspector 转发并由它录制，为空时客户端直连并上报。
	Kind                 string   `json:"kind,omitempty"`
	RequestCompression   string   `json:"request_compression,omitempty"`
	ResponseCompression  []string `json:"response_compression,omitempty"`
	ReturnCompressed     bool     `json:"return_compressed,omitempty"`
	WebSocketCompression bool     `json:"websocket_compression,omitempty"`
}

// SSEInspector 返回承接未命中规则请求的上游。
func (c Config) SSEInspector() Upstream {
	for _, upstream := range c.Upstreams {
		if upstream.Kind == SSEInspectorKind {
			return upstream
		}
	}
	return Upstream{}
}

// Validate 在启动网络服务前拒绝开放监听、无效目标和未绑定的凭据。
func (c Config) Validate() error {
	host, port, err := net.SplitHostPort(c.Listen)
	if err != nil || net.ParseIP(host) == nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("监听地址必须是回环 IP 和端口")
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return errors.New("监听端口无效")
	}
	if u, err := url.Parse(c.SyncURL); err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Scheme != "http" && u.Scheme != "https") {
		return errors.New("同步服务地址无效")
	}
	upstreams := make(map[string]Upstream, len(c.Upstreams))
	servers := 0
	for _, upstream := range c.Upstreams {
		if upstream.ID == "" || upstream.Name == "" || upstreams[upstream.ID].ID != "" {
			return errors.New("上游标识或名称无效")
		}
		if upstream.Kind != "" && upstream.Kind != SSEInspectorKind {
			return errors.New("上游类型无效")
		}
		if upstream.Kind == SSEInspectorKind {
			servers++
		}
		u, err := url.Parse(upstream.URL)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
			return errors.New("上游地址无效")
		}
		if upstream.RequestCompression != "" && upstream.RequestCompression != "identity" && upstream.RequestCompression != "gzip" && upstream.RequestCompression != "deflate" && upstream.RequestCompression != "br" && upstream.RequestCompression != "zstd" {
			return errors.New("上游请求压缩方式无效")
		}
		for _, algorithm := range upstream.ResponseCompression {
			if algorithm != "gzip" && algorithm != "deflate" && algorithm != "br" && algorithm != "zstd" {
				return errors.New("上游响应编码无效")
			}
		}
		upstreams[upstream.ID] = upstream
	}
	if servers != 1 {
		return errors.New("配置必须且只能包含一个 SSEInspector 上游")
	}
	for ruleIndex, rule := range c.Rules {
		if err := rule.Validate(); err != nil {
			return err
		}
		// 引用与地址在页面上可直接修改，停用的规则重新启用前没有再次校验的机会，因此不区分启用状态。
		if rule.UpstreamID != "" && upstreams[rule.UpstreamID].ID == "" {
			return errors.New("模型规则引用的上游不存在")
		}
		if rule.Target != "" {
			u, err := url.Parse(rule.Target)
			if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
				u.Scheme != "http" && u.Scheme != "https" {
				return errors.New("规则目标地址无效")
			}
		}
		if !rule.Enabled {
			// 停用规则允许保留未完成的密文草稿，重新启用时再按当前密钥代校验。
			continue
		}
		for headerIndex, header := range rule.Headers {
			if header.Secret != "" {
				var secret vault.Secret
				if json.Unmarshal([]byte(header.Secret), &secret) != nil || secret.Version != 1 ||
					secret.Generation != c.Generation || secret.ID == "" || len(secret.Nonce) != 12 || len(secret.Ciphertext) < 16 {
					return errors.New("请求头密文与当前密钥代不匹配")
				}
				secretID := SecretID(ruleIndex, headerIndex, header.Name)
				if rule.ID != "" && header.ID != "" {
					secretID = routing.SecretIDFor(rule.ID, header.ID, header.Name)
				}
				if secret.ID != secretID {
					return errors.New("请求头密文绑定的位置或名称已变化，请重新加密")
				}
			}
		}
	}
	if c.Version != currentVersion || c.GPGPath == "" || !filepath.IsAbs(c.GPGHome) || !filepath.IsAbs(c.MasterFile) ||
		!filepath.IsAbs(c.QueueFile) || !fingerprint.MatchString(c.Fingerprint) || c.Generation == "" ||
		c.SyncToken.Version != 1 || c.SyncToken.ID != "sync-token" || c.SyncToken.Generation != c.Generation ||
		len(c.SyncToken.Nonce) != 12 || len(c.SyncToken.Ciphertext) < 16 {
		return errors.New("密钥、队列或加密凭据配置无效")
	}
	return nil
}

// read 读取配置文件并严格校验版本；只有 LoadTemplate 需要接受省略版本号的模板，
// 因此它通过 readTemplate 调用，其余调用方一律要求版本与当前一致。
func read(path string) (Config, error) {
	return readWithVersion(path, false)
}

func readTemplate(path string) (Config, error) {
	return readWithVersion(path, true)
}

// readWithVersion 读取并解析配置文件。allowMissingVersion 仅供初始化模板使用，
// 省略的版本号由 LoadTemplate 补为当前版本；显式写出的其他版本一律拒绝。
func readWithVersion(path string, allowMissingVersion bool) (Config, error) {
	file, err := os.Open(path)
	if err != nil {
		return Config{}, errors.New("无法读取客户端配置")
	}
	defer file.Close()
	data, err := io.ReadAll(file)
	if err != nil {
		return Config{}, errors.New("无法读取客户端配置")
	}
	// 先只读版本号，决定按哪个版本的形状解析，再拒绝该版本之外的未知字段。
	var header struct {
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &header); err != nil {
		return Config{}, errors.New("客户端配置格式无效")
	}
	if header.Version != currentVersion && !(allowMissingVersion && header.Version == 0) {
		return Config{}, errors.New("客户端配置版本不受支持，请按当前版本重新初始化")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var c Config
	if err := decoder.Decode(&c); err != nil {
		return Config{}, errors.New("客户端配置格式无效")
	}
	return c, nil
}

// Load 严格读取版本化配置，拒绝未知字段和尾随内容。
func Load(path string) (Config, error) {
	c, err := read(path)
	if err != nil {
		return Config{}, err
	}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	return c, nil
}

// LoadTemplate 只读取初始化参数，拒绝在模板中放入现有密文或密钥代。
func LoadTemplate(path string) (Config, error) {
	c, err := readTemplate(path)
	if err != nil {
		return Config{}, err
	}
	// 模板描述的是即将创建的配置，版本由初始化决定；省略时按当前版本处理。
	if c.Version == 0 {
		c.Version = currentVersion
	}
	if c.Generation != "" || c.SyncToken.Version != 0 || c.SyncToken.Generation != "" || c.SyncToken.ID != "" ||
		len(c.SyncToken.Nonce) != 0 || len(c.SyncToken.Ciphertext) != 0 {
		return Config{}, errors.New("初始化模板不能包含密钥代或凭据")
	}
	if c.GPGHome == "" || c.MasterFile == "" || c.QueueFile == "" {
		dir, err := DefaultDirectory()
		if err != nil {
			return Config{}, err
		}
		if c.GPGHome == "" {
			c.GPGHome = filepath.Join(dir, "gnupg")
		}
		if c.MasterFile == "" {
			c.MasterFile = filepath.Join(dir, "master.gpg")
		}
		if c.QueueFile == "" {
			c.QueueFile = filepath.Join(dir, "queue.db")
		}
	}
	if c.GPGPath == "" {
		c.GPGPath = "gpg"
	}
	if c.Listen == "" {
		c.Listen = "127.0.0.1:28474"
	}
	// 模板中未标类型的第一项视为 SSEInspector 上游，补齐标识、名称与请求压缩的默认值。
	for index := range c.Upstreams {
		upstream := &c.Upstreams[index]
		if upstream.Kind == "" && index > 0 {
			continue
		}
		if upstream.Kind == "" || upstream.Kind == SSEInspectorKind {
			upstream.Kind = SSEInspectorKind
		}
		if upstream.ID == "" {
			upstream.ID = "sseinspector"
		}
		if upstream.Name == "" {
			upstream.Name = "SSEInspector"
		}
		if upstream.RequestCompression == "" {
			upstream.RequestCompression = "zstd"
		}
	}
	return c, nil
}
