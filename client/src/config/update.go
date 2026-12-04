package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"sseinspector/client/src/routing"
)

// ValidationError 表示用户提交的配置内容不合法，文案可以直接展示给操作者。
type ValidationError struct{ Message string }

func (e *ValidationError) Error() string { return e.Message }

// HeaderName 返回配置文件中指定请求头的名称，不暴露其值。
func HeaderBinding(path string, ruleIndex, headerIndex int) (string, string, string, error) {
	c, err := read(path)
	if err != nil {
		return "", "", "", err
	}
	if ruleIndex < 0 || ruleIndex >= len(c.Rules) || headerIndex < 0 || headerIndex >= len(c.Rules[ruleIndex].Headers) {
		return "", "", "", &ValidationError{"请求头规则已变化，请刷新后重试"}
	}
	rule := c.Rules[ruleIndex]
	header := rule.Headers[headerIndex]
	return header.Name, rule.ID, header.ID, nil
}

// Editable 是管理页面允许修改的字段；密钥、队列路径、凭据和 GPG 设置不在此列，
// 它们只能在初始化时写入或由运维直接编辑配置文件。
type Editable struct {
	Version              int            `json:"version"`
	Mode                 string         `json:"mode"`
	Listen               string         `json:"listen"`
	RequestCompression   string         `json:"request_compression"`
	ResponseCompression  []string       `json:"response_compression"`
	ReturnCompressed     bool           `json:"return_compressed"`
	WebSocketCompression bool           `json:"websocket_compression"`
	Upstreams            []Upstream     `json:"upstreams"`
	Rules                []routing.Rule `json:"rules"`
}

// ReadEditable 返回可编辑配置，隐藏仅能通过配置文件管理的请求头。
func ReadEditable(path string) (Editable, error) {
	c, err := read(path)
	if err != nil {
		return Editable{}, err
	}
	rules := make([]routing.Rule, len(c.Rules))
	for i, rule := range c.Rules {
		rules[i] = rule
		rules[i].SourceIndex = i + 1
		rules[i].Headers = nil
	}
	return Editable{
		Version: c.Version, Mode: c.Mode, Listen: c.Listen,
		RequestCompression:  c.RequestCompression,
		ResponseCompression: c.ResponseCompression, ReturnCompressed: c.ReturnCompressed, WebSocketCompression: c.WebSocketCompression,
		Upstreams: c.Upstreams,
		Rules:     rules,
	}, nil
}

// Update 用可编辑字段覆盖当前配置，保留密钥、队列与凭据字段，再以原子方式写回。
// 调用方负责在写回前完成鉴权；新配置在进程下次启动时生效。
func Update(path string, edit Editable) error {
	current, err := read(path)
	if err != nil {
		return err
	}
	if edit.Version != current.Version {
		return &ValidationError{"配置版本与当前文件不一致，请刷新后重试"}
	}
	current.Mode = edit.Mode
	current.Listen = edit.Listen
	current.RequestCompression = edit.RequestCompression
	current.ResponseCompression = edit.ResponseCompression
	current.ReturnCompressed = edit.ReturnCompressed
	current.WebSocketCompression = edit.WebSocketCompression
	current.Upstreams = edit.Upstreams
	currentByID := make(map[string]routing.Rule, len(current.Rules))
	for _, rule := range current.Rules {
		if rule.ID != "" {
			currentByID[rule.ID] = rule
		}
	}
	usedSources := make(map[int]bool, len(edit.Rules))
	for ruleIndex := range edit.Rules {
		editRule := &edit.Rules[ruleIndex]
		previous, exists := routing.Rule{}, false
		if editRule.SourceIndex > 0 && editRule.SourceIndex <= len(current.Rules) {
			if usedSources[editRule.SourceIndex] {
				return &ValidationError{"模型规则来源重复，请刷新后重试"}
			}
			usedSources[editRule.SourceIndex] = true
			previous, exists = current.Rules[editRule.SourceIndex-1], true
			if previous.ID != "" && previous.ID != editRule.ID {
				return &ValidationError{"模型规则已变化，请刷新后重试"}
			}
		} else if editRule.SourceIndex != 0 {
			return &ValidationError{"模型规则来源无效，请刷新后重试"}
		} else {
			previous, exists = currentByID[editRule.ID]
		}
		if !exists && editRule.ID == "" && ruleIndex < len(current.Rules) && current.Rules[ruleIndex].ID == "" {
			previous, exists = current.Rules[ruleIndex], true
		}
		if exists {
			editRule.Headers = append([]routing.HeaderRule(nil), previous.Headers...)
		} else {
			editRule.Headers = nil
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
