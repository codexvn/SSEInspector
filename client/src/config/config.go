// Package config 读取客户端启动配置；凭据只能以加密形式保存。
package config

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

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

// currentVersion 是当前配置版本。版本 1 与版本 2 的运行模式不做迁移：
// 旧版本的配置文件会被拒绝，需要按当前版本重新初始化。
const currentVersion = 3

// Config 描述本机代理的启动参数，不包含明文凭据。
// 转发目标只来自规则：命中规则时使用规则引用的上游，未命中时返回 404。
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
	// AccessKeys 是调用方访问本机客户端时使用的密钥；至少一把，为空时代理拒绝全部请求。
	AccessKeys []AccessKey `json:"access_keys,omitempty"`
}

// Upstream 是可由多条模型规则共同引用的目标服务。
// 认证令牌与请求头覆盖项在配置文件中只保存密文，运行时解密后写入发往上游的请求。
type Upstream struct {
	ID                   string   `json:"id"`
	Name                 string   `json:"name"`
	URL                  string   `json:"url"`
	RequestCompression   string   `json:"request_compression,omitempty"`
	ResponseCompression  []string `json:"response_compression,omitempty"`
	ReturnCompressed     bool     `json:"return_compressed,omitempty"`
	WebSocketCompression bool     `json:"websocket_compression,omitempty"`
	// HideChainHeaders 为真时不向上游发送 X-Ssei-* 客户端标识头，避免暴露客户端特征。
	HideChainHeaders bool `json:"hide_chain_headers,omitempty"`
	// AuthScheme 与 AuthToken 是旧版单凭据字段，读取时等价于一把默认权重的凭据。
	AuthScheme string       `json:"auth_scheme,omitempty"`
	AuthToken  vault.Secret `json:"auth_token,omitempty"`
	Headers    []Header     `json:"headers,omitempty"`
}

// AccessKey 是调用方访问本机客户端时使用的凭据；令牌只以密文保存。
type AccessKey struct {
	ID    string       `json:"id"`
	Name  string       `json:"name,omitempty"`
	Token vault.Secret `json:"token"`
}

// Header 是上游请求头覆盖项；名称与值都只以密文保存。
type Header struct {
	Name  vault.Secret `json:"name"`
	Value vault.Secret `json:"value"`
}

// SecretCodec 让配置读写在不持有主密钥的前提下完成加密与解密。
// Seal 使用给定标识绑定密文身份；Reveal 解密配置中已有的密文字段。
type SecretCodec struct {
	Seal   func(ctx context.Context, id string, plaintext []byte) (vault.Secret, error)
	Reveal func(secret vault.Secret) ([]byte, error)
}

// AuthTokenID 返回某个上游认证令牌的密文标识；标识参与认证，避免密文被挪用到其他字段。
func AuthTokenID(upstreamID string) string { return "upstream-auth-token:" + upstreamID }

// AccessKeyTokenID 返回调用方访问密钥的密文标识。
func AccessKeyTokenID(id string) string { return "access-key:" + id }

// HeaderNameID 与 HeaderValueID 返回请求头名称和值的密文标识，按上游与序号绑定。
func HeaderNameID(upstreamID string, index int) string {
	return "upstream-header-name:" + upstreamID + ":" + strconv.Itoa(index)
}

// HeaderValueID 返回请求头值的密文标识。
func HeaderValueID(upstreamID string, index int) string {
	return "upstream-header-value:" + upstreamID + ":" + strconv.Itoa(index)
}

// sealed 判断一个密文字段是否已设置：未设置的字段整体为零值。
func sealed(secret vault.Secret) bool { return secret.Version != 0 }

// validSealed 校验密文的版本、密钥代、身份和形状；不接触明文。
func validSealed(secret vault.Secret, generation, id string) bool {
	return secret.Version == 1 && secret.Generation == generation && secret.ID == id &&
		len(secret.Nonce) == 12 && len(secret.Ciphertext) >= 16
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
		// 认证令牌与请求头密文必须属于当前密钥代并绑定到本上游，避免密文被挪用到其他字段。
		if sealed(upstream.AuthToken) {
			if !validSealed(upstream.AuthToken, c.Generation, AuthTokenID(upstream.ID)) {
				return errors.New("上游认证令牌密文无效")
			}
			if upstream.AuthScheme != "" && strings.ContainsAny(upstream.AuthScheme, " \t\r\n") {
				return errors.New("上游认证方案无效")
			}
		} else if upstream.AuthScheme != "" {
			return errors.New("上游认证方案缺少令牌")
		}
		for index, header := range upstream.Headers {
			if !validSealed(header.Name, c.Generation, HeaderNameID(upstream.ID, index)) ||
				!validSealed(header.Value, c.Generation, HeaderValueID(upstream.ID, index)) {
				return errors.New("上游请求头密文无效")
			}
		}
		upstreams[upstream.ID] = upstream
	}
	for _, rule := range c.Rules {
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
	}
	seenAccess := make(map[string]bool, len(c.AccessKeys))
	for _, key := range c.AccessKeys {
		if key.ID == "" || seenAccess[key.ID] {
			return errors.New("访问密钥标识无效或重复")
		}
		seenAccess[key.ID] = true
		if !validSealed(key.Token, c.Generation, AccessKeyTokenID(key.ID)) {
			return errors.New("访问密钥密文无效")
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
		if errors.Is(err, routing.ErrLegacyHeaderOverrides) {
			return Config{}, err
		}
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
	// 模板里的上游按声明原样保留：未标类型的就是直连上游，不再把第一项默认为 SSEInspector。
	for index := range c.Upstreams {
		upstream := &c.Upstreams[index]
		if upstream.ID == "" {
			upstream.ID = "upstream-" + strconv.Itoa(index+1)
		}
		if upstream.Name == "" {
			upstream.Name = upstream.ID
		}
	}
	return c, nil
}
