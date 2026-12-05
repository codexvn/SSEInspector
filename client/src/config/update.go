package config

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"sseinspector/client/src/routing"
	"sseinspector/client/src/vault"
)

// ValidationError 表示用户提交的配置内容不合法，文案可以直接展示给操作者。
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

// Editable 是管理页面允许修改的字段；密钥、队列路径、凭据和 GPG 设置不在此列，
// 它们只能在初始化时写入或由运维直接编辑配置文件。
type Editable struct {
	Version    int                 `json:"version"`
	Listen     string              `json:"listen"`
	Upstreams  []EditableUpstream  `json:"upstreams"`
	Rules      []routing.Rule      `json:"rules"`
	AccessKeys []EditableAccessKey `json:"access_keys,omitempty"`
}

// EditableAccessKey 是调用方访问密钥；读取时只返回是否已设置。
type EditableAccessKey struct {
	ID       string `json:"id"`
	Name     string `json:"name,omitempty"`
	Token    string `json:"token,omitempty"`
	HasToken bool   `json:"has_token,omitempty"`
}

// EditableUpstream 是页面上的上游配置。认证令牌与请求头只在提交时携带明文，
// 读取时只返回是否已设置，页面不会拿到已保存的密文或明文。
type EditableUpstream struct {
	ID                   string   `json:"id"`
	Name                 string   `json:"name"`
	URL                  string   `json:"url"`
	RequestCompression   string   `json:"request_compression,omitempty"`
	ResponseCompression  []string `json:"response_compression,omitempty"`
	ReturnCompressed     bool     `json:"return_compressed,omitempty"`
	WebSocketCompression bool     `json:"websocket_compression,omitempty"`
	HideChainHeaders     bool     `json:"hide_chain_headers,omitempty"`
	AuthScheme           string   `json:"auth_scheme,omitempty"`
	// AuthToken 是页面提交的新令牌明文；读取时必须为空，HasAuthToken 表示已保存过。
	AuthToken    string           `json:"auth_token,omitempty"`
	HasAuthToken bool             `json:"has_auth_token,omitempty"`
	Headers      []EditableHeader `json:"headers,omitempty"`
}

// EditableHeader 是页面上的一个请求头：名称可回显，值只提交新明文。
type EditableHeader struct {
	Name     string `json:"name"`
	Value    string `json:"value,omitempty"`
	HasValue bool   `json:"has_value,omitempty"`
}

// ReadEditable 返回管理页面可编辑的配置字段；请求头名称解密后回显，值只标记是否已设置。
func ReadEditable(path string, codec SecretCodec) (Editable, error) {
	c, err := read(path)
	if err != nil {
		return Editable{}, err
	}
	rules := make([]routing.Rule, len(c.Rules))
	for i, rule := range c.Rules {
		rules[i] = rule
		rules[i].SourceIndex = i + 1
	}
	if codec.Reveal == nil && len(c.Upstreams) > 0 {
		for _, upstream := range c.Upstreams {
			if len(upstream.Headers) > 0 {
				return Editable{}, errors.New("未配置凭据解密")
			}
		}
	}
	upstreams := make([]EditableUpstream, len(c.Upstreams))
	for i, upstream := range c.Upstreams {
		edit := EditableUpstream{
			ID: upstream.ID, Name: upstream.Name, URL: upstream.URL,
			RequestCompression: upstream.RequestCompression, ResponseCompression: upstream.ResponseCompression,
			ReturnCompressed: upstream.ReturnCompressed, WebSocketCompression: upstream.WebSocketCompression,
			HideChainHeaders: upstream.HideChainHeaders,
			AuthScheme:       upstream.AuthScheme, HasAuthToken: sealed(upstream.AuthToken),
		}
		for _, header := range upstream.Headers {
			name, err := codec.Reveal(header.Name)
			if err != nil {
				return Editable{}, errors.New("无法解密上游请求头名称")
			}
			edit.Headers = append(edit.Headers, EditableHeader{Name: string(name), HasValue: true})
		}
		upstreams[i] = edit
	}
	accessKeys := make([]EditableAccessKey, 0, len(c.AccessKeys))
	for _, key := range c.AccessKeys {
		accessKeys = append(accessKeys, EditableAccessKey{ID: key.ID, Name: key.Name, HasToken: sealed(key.Token)})
	}
	return Editable{Version: c.Version, Listen: c.Listen, Upstreams: upstreams, Rules: rules, AccessKeys: accessKeys}, nil
}

// Update 用可编辑字段覆盖当前配置，保留密钥、队列与凭据字段，再以原子方式写回。
// 调用方负责在写回前完成鉴权；提交的明文令牌和请求头在写回前加密。
func Update(ctx context.Context, path string, edit Editable, codec SecretCodec) error {
	current, err := read(path)
	if err != nil {
		return err
	}
	if edit.Version != current.Version {
		return &ValidationError{"配置版本与当前文件不一致，请刷新后重试"}
	}
	upstreams, err := mergeUpstreams(ctx, current.Upstreams, edit.Upstreams, codec)
	if err != nil {
		return err
	}
	accessKeys, err := mergeAccessKeys(ctx, current.AccessKeys, edit.AccessKeys, codec)
	if err != nil {
		return err
	}
	current.Listen = edit.Listen
	current.Upstreams = upstreams
	current.AccessKeys = accessKeys
	usedSources := make(map[int]bool, len(edit.Rules))
	for ruleIndex := range edit.Rules {
		editRule := &edit.Rules[ruleIndex]
		if editRule.SourceIndex > 0 && editRule.SourceIndex <= len(current.Rules) {
			if usedSources[editRule.SourceIndex] {
				return &ValidationError{"分流规则来源重复，请刷新后重试"}
			}
			usedSources[editRule.SourceIndex] = true
			previous := current.Rules[editRule.SourceIndex-1]
			if previous.ID != "" && previous.ID != editRule.ID {
				return &ValidationError{"分流规则已变化，请刷新后重试"}
			}
		} else if editRule.SourceIndex != 0 {
			return &ValidationError{"分流规则来源无效，请刷新后重试"}
		}
		editRule.SourceIndex = 0
	}
	current.Rules = edit.Rules
	if err := current.Validate(); err != nil {
		return &ValidationError{err.Error()}
	}
	data, err := json.MarshalIndent(current, "", "  ")
	if err != nil {
		return errors.New("无法编码客户端配置")
	}
	data = append(data, '\n')
	return writeAtomic(path, data)
}

// mergeUpstreams 把页面提交的上游配置转换为文件中的形态：令牌和请求头在这里加密，
// 已保存但页面未重新填写的值按名称沿用原密文解密后的明文重新封装。
func mergeUpstreams(ctx context.Context, old []Upstream, edits []EditableUpstream, codec SecretCodec) ([]Upstream, error) {
	previous := make(map[string]Upstream, len(old))
	for _, upstream := range old {
		previous[upstream.ID] = upstream
	}
	out := make([]Upstream, 0, len(edits))
	for _, edit := range edits {
		upstream := Upstream{
			ID: edit.ID, Name: edit.Name, URL: edit.URL,
			RequestCompression: edit.RequestCompression, ResponseCompression: edit.ResponseCompression,
			ReturnCompressed: edit.ReturnCompressed, WebSocketCompression: edit.WebSocketCompression,
			HideChainHeaders: edit.HideChainHeaders,
		}
		past := previous[edit.ID]
		token := strings.TrimSpace(edit.AuthToken)
		scheme := strings.TrimSpace(edit.AuthScheme)
		switch {
		case token != "":
			sealedToken, err := sealValue(ctx, codec, AuthTokenID(edit.ID), []byte(token), "上游认证令牌")
			if err != nil {
				return nil, err
			}
			upstream.AuthToken = sealedToken
			if scheme == "" {
				scheme = "Bearer"
			}
		case edit.HasAuthToken:
			if !sealed(past.AuthToken) {
				return nil, &ValidationError{"上游认证令牌已丢失，请重新填写"}
			}
			upstream.AuthToken = past.AuthToken
		default:
			return nil, &ValidationError{"上游认证令牌必填"}
		}
		upstream.AuthScheme = scheme
		seen := make(map[string]bool, len(edit.Headers))
		for index, header := range edit.Headers {
			name := strings.TrimSpace(header.Name)
			if !validHeaderName(name) {
				return nil, &ValidationError{"请求头名称无效"}
			}
			if strings.EqualFold(name, "host") || strings.EqualFold(name, "content-length") {
				return nil, &ValidationError{"不能配置请求头 " + name}
			}
			if seen[strings.ToLower(name)] {
				return nil, &ValidationError{"请求头名称重复：" + name}
			}
			seen[strings.ToLower(name)] = true
			value := []byte(header.Value)
			if header.Value == "" {
				if !header.HasValue {
					return nil, &ValidationError{"请求头 " + name + " 需要填写值"}
				}
				plain, ok, err := uncoverHeader(past.Headers, name, codec)
				if err != nil {
					return nil, err
				}
				if !ok {
					return nil, &ValidationError{"请求头 " + name + " 的值已丢失，请重新填写"}
				}
				value = plain
			}
			sealedName, err := sealValue(ctx, codec, HeaderNameID(edit.ID, index), []byte(name), "请求头名称")
			if err != nil {
				return nil, err
			}
			sealedValue, err := sealValue(ctx, codec, HeaderValueID(edit.ID, index), value, "请求头值")
			if err != nil {
				return nil, err
			}
			upstream.Headers = append(upstream.Headers, Header{Name: sealedName, Value: sealedValue})
		}
		out = append(out, upstream)
	}
	return out, nil
}

// mergeAccessKeys 把页面提交的访问密钥加密；已保存但未重新填写的按标识沿用原密文。
func mergeAccessKeys(ctx context.Context, old []AccessKey, edits []EditableAccessKey, codec SecretCodec) ([]AccessKey, error) {
	if len(edits) == 0 {
		return nil, &ValidationError{"至少需要配置一把访问密钥"}
	}
	previous := make(map[string]AccessKey, len(old))
	for _, key := range old {
		previous[key.ID] = key
	}
	out := make([]AccessKey, 0, len(edits))
	seen := make(map[string]bool, len(edits))
	for _, edit := range edits {
		if edit.ID == "" {
			return nil, &ValidationError{"访问密钥标识不能为空"}
		}
		if seen[edit.ID] {
			return nil, &ValidationError{"访问密钥标识重复"}
		}
		seen[edit.ID] = true
		key := AccessKey{ID: edit.ID, Name: edit.Name}
		token := strings.TrimSpace(edit.Token)
		switch {
		case token != "":
			sealedToken, err := sealValue(ctx, codec, AccessKeyTokenID(edit.ID), []byte(token), "访问密钥")
			if err != nil {
				return nil, err
			}
			key.Token = sealedToken
		case edit.HasToken:
			if !sealed(previous[edit.ID].Token) {
				return nil, &ValidationError{"访问密钥已丢失，请重新填写"}
			}
			key.Token = previous[edit.ID].Token
		default:
			return nil, &ValidationError{"访问密钥需要填写令牌"}
		}
		out = append(out, key)
	}
	return out, nil
}

// sealValue 在配置页保存时加密单个字段；错误信息不包含明文。
func sealValue(ctx context.Context, codec SecretCodec, id string, plaintext []byte, label string) (vault.Secret, error) {
	if codec.Seal == nil {
		return vault.Secret{}, errors.New("未配置凭据加密")
	}
	secret, err := codec.Seal(ctx, id, plaintext)
	if err != nil {
		return vault.Secret{}, errors.New("无法加密" + label)
	}
	return secret, nil
}

// uncoverHeader 按名称找回旧请求头并解密其值，供页面留空时沿用。
func uncoverHeader(headers []Header, name string, codec SecretCodec) ([]byte, bool, error) {
	if codec.Reveal == nil {
		return nil, false, errors.New("未配置凭据解密")
	}
	for _, header := range headers {
		pastName, err := codec.Reveal(header.Name)
		if err != nil {
			return nil, false, errors.New("无法解密已保存的请求头名称")
		}
		if !strings.EqualFold(string(pastName), name) {
			continue
		}
		value, err := codec.Reveal(header.Value)
		if err != nil {
			return nil, false, errors.New("无法解密已保存的请求头值")
		}
		return value, true, nil
	}
	return nil, false, nil
}

// writeAtomic 先写同目录临时文件并 fsync，再重命名覆盖；重命名在同一卷上是原子的。
func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return fmt.Errorf("无法创建临时配置文件: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err = tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("写入临时配置文件失败: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("临时配置文件同步失败: %w", err)
	}
	if err = tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("关闭临时配置文件失败: %w", err)
	}
	if err = os.Chmod(tmpName, 0o600); err != nil {
		cleanup()
		return fmt.Errorf("设置配置文件权限失败: %w", err)
	}
	if err = os.Rename(tmpName, path); err != nil {
		cleanup()
		return fmt.Errorf("替换配置文件失败: %w", err)
	}
	return nil
}
