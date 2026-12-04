// Package config 读取客户端启动配置；凭据只能以加密形式保存。
package config

import (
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

// Config 描述本机代理的启动参数，不包含明文凭据。
type Config struct {
	Version              int            `json:"version"`
	Mode                 string         `json:"mode"`
	Listen               string         `json:"listen"`
	Target               string         `json:"target"`
	RequestCompression   string         `json:"request_compression"`
	ResponseCompression  []string       `json:"response_compression,omitempty"`
	ReturnCompressed     bool           `json:"return_compressed,omitempty"`
	WebSocketCompression bool           `json:"websocket_compression,omitempty"`
	SyncURL              string         `json:"sync_url"`
	GPGPath              string         `json:"gpg_path"`
	GPGHome              string         `json:"gpg_home"`
	Fingerprint          string         `json:"fingerprint"`
	MasterFile           string         `json:"master_file"`
	QueueFile            string         `json:"queue_file"`
	Generation           string         `json:"generation"`
	SyncToken            vault.Secret   `json:"sync_token"`
	Upstreams            []Upstream     `json:"upstreams,omitempty"`
	Rules                []routing.Rule `json:"rules"`
}

// Upstream 是可由多条模型规则共同引用的目标服务。
type Upstream struct {
	ID                   string   `json:"id"`
	Name                 string   `json:"name"`
	URL                  string   `json:"url"`
	RequestCompression   string   `json:"request_compression,omitempty"`
	ResponseCompression  []string `json:"response_compression,omitempty"`
	ReturnCompressed     bool     `json:"return_compressed,omitempty"`
	WebSocketCompression bool     `json:"websocket_compression,omitempty"`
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
	for _, entry := range []struct {
		value string
	}{{c.Target}, {c.SyncURL}} {
		u, err := url.Parse(entry.value)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
			u.Scheme != "http" && u.Scheme != "https" {
			return errors.New("目标或同步服务地址无效")
		}
	}
	mode := c.Mode
	if mode == "" {
		mode = "direct_report"
	}
	if mode != "direct_report" && mode != "through_sseinspector" {
		return errors.New("客户端运行模式无效")
	}
	compression := c.RequestCompression
	if compression == "" {
		compression = "zstd"
	}
	if compression != "zstd" && compression != "identity" && compression != "gzip" && compression != "deflate" && compression != "br" {
		return errors.New("客户端请求压缩设置无效")
	}
	for _, algorithm := range c.ResponseCompression {
		if algorithm != "gzip" && algorithm != "deflate" && algorithm != "br" && algorithm != "zstd" {
			return errors.New("默认上游响应编码无效")
		}
	}
	upstreams := make(map[string]Upstream, len(c.Upstreams))
	for _, upstream := range c.Upstreams {
		if upstream.ID == "" || upstream.Name == "" || upstreams[upstream.ID].ID != "" {
			return errors.New("上游标识或名称无效")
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
	for ruleIndex, rule := range c.Rules {
		if !rule.Enabled {
			continue
		}
		if err := rule.Validate(); err != nil {
			return err
		}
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
	if c.Version != 1 || c.GPGPath == "" || !filepath.IsAbs(c.GPGHome) || !filepath.IsAbs(c.MasterFile) ||
		!filepath.IsAbs(c.QueueFile) || !fingerprint.MatchString(c.Fingerprint) || c.Generation == "" ||
		c.SyncToken.Version != 1 || c.SyncToken.ID != "sync-token" || c.SyncToken.Generation != c.Generation ||
		len(c.SyncToken.Nonce) != 12 || len(c.SyncToken.Ciphertext) < 16 {
		return errors.New("密钥、队列或加密凭据配置无效")
	}
	return nil
}

func read(path string) (Config, error) {
	file, err := os.Open(path)
	if err != nil {
		return Config{}, errors.New("无法读取客户端配置")
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	var c Config
	if err := decoder.Decode(&c); err != nil {
		return Config{}, errors.New("客户端配置格式无效")
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return Config{}, errors.New("客户端配置包含多余内容")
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
	c, err := read(path)
	if err != nil {
		return Config{}, err
	}
	// 模板描述的是即将创建的配置，版本由初始化决定；省略时按当前版本处理。
	if c.Version == 0 {
		c.Version = 1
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
	if c.Mode == "" {
		c.Mode = "direct_report"
	}
	if c.RequestCompression == "" {
		c.RequestCompression = "zstd"
	}
	return c, nil
}
