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

// Editable 是管理页面允许修改的字段；密钥、队列路径、凭据和 GPG 设置不在此列，
// 它们只能在初始化时写入或由运维直接编辑配置文件。
type Editable struct {
	Version            int            `json:"version"`
	Mode               string         `json:"mode"`
	Listen             string         `json:"listen"`
	Target             string         `json:"target"`
	RequestCompression string         `json:"request_compression"`
	SyncURL            string         `json:"sync_url"`
	Rules              []routing.Rule `json:"rules"`
}

// ReadEditable 返回当前配置中可编辑的部分，不包含明文凭据与主密钥；
// 规则中的请求头密文原样返回，供页面编辑回显。
func ReadEditable(path string) (Editable, error) {
	c, err := read(path)
	if err != nil {
		return Editable{}, err
	}
	return Editable{
		Version: c.Version, Mode: c.Mode, Listen: c.Listen, Target: c.Target,
		RequestCompression: c.RequestCompression, SyncURL: c.SyncURL,
		Rules: c.Rules,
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
	current.Target = edit.Target
	current.RequestCompression = edit.RequestCompression
	current.SyncURL = edit.SyncURL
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
