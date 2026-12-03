package config

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"sseinspector/client/src/queue"
	"sseinspector/client/src/vault"
)

// Initialize 创建新的主密钥、加密队列和配置；任何已存在的目标都不能覆盖。
// 调用方负责提供已存在的 GPG 密钥，并安全处理同步令牌明文。
func Initialize(ctx context.Context, path string, c Config, token []byte) (Config, error) {
	if len(token) == 0 {
		return Config{}, errors.New("同步令牌格式无效")
	}
	for _, c := range token {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return Config{}, errors.New("同步令牌格式无效")
		}
	}
	var generation [16]byte
	if _, err := rand.Read(generation[:]); err != nil {
		return Config{}, fmt.Errorf("生成密钥代失败: %w", err)
	}
	c.Generation = hex.EncodeToString(generation[:])
	// 先验证非敏感配置，密文占位只用于验证字段形状。
	c.SyncToken = vault.Secret{Version: 1, ID: "sync-token", Generation: c.Generation, Nonce: make([]byte, 12), Ciphertext: make([]byte, 16)}
	if err := c.Validate(); err != nil {
		return Config{}, err
	}
	if !filepath.IsAbs(path) || filepath.Clean(c.MasterFile) == filepath.Clean(c.QueueFile) ||
		filepath.Clean(path) == filepath.Clean(c.MasterFile) || filepath.Clean(path) == filepath.Clean(c.QueueFile) {
		return Config{}, errors.New("初始化文件路径无效")
	}
	for _, filename := range []string{path, c.MasterFile, c.QueueFile} {
		if _, err := os.Lstat(filename); err == nil {
			return Config{}, errors.New("初始化目标已经存在，不能覆盖")
		} else if !errors.Is(err, os.ErrNotExist) {
			return Config{}, errors.New("无法检查初始化目标")
		}
	}
	for _, filename := range []string{path, c.MasterFile, c.QueueFile} {
		if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
			return Config{}, errors.New("无法创建客户端数据目录")
		}
	}
	gpg := vault.GPG{Executable: c.GPGPath, Home: c.GPGHome, Fingerprint: c.Fingerprint}
	master, err := vault.CreateMasterFile(ctx, gpg, c.MasterFile)
	if err != nil {
		return Config{}, err
	}
	defer clear(master)
	key, err := vault.QueueKey(master)
	if err != nil {
		return Config{}, err
	}
	defer clear(key)
	q, err := queue.Open(ctx, c.QueueFile, key, true)
	if err != nil {
		return Config{}, fmt.Errorf("创建队列失败，已创建的主密钥文件仍保留: %w", err)
	}
	secret, sealErr := vault.Seal(ctx, master, c.Generation, "sync-token", token, q)
	closeErr := q.Close()
	if err = errors.Join(sealErr, closeErr); err != nil {
		return Config{}, fmt.Errorf("初始化凭据失败，已创建的数据文件仍保留: %w", err)
	}
	c.SyncToken = secret
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return Config{}, errors.New("无法编码客户端配置")
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return Config{}, errors.New("无法创建客户端配置，已创建的数据文件仍保留")
	}
	data = append(data, '\n')
	written, writeErr := file.Write(data)
	if writeErr == nil && written != len(data) {
		writeErr = io.ErrShortWrite
	}
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr = file.Close()
	if err = errors.Join(writeErr, closeErr); err != nil {
		return Config{}, errors.New("保存客户端配置失败，已创建的数据文件仍保留")
	}
	return c, nil
}
