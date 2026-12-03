// Package vault 实现客户端凭据和队列密钥的密码学操作。
package vault

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"

	"sseinspector/client/src/queue"
)

const (
	masterSize = 32
	nonceSize  = 12
	secretInfo = "sseinspector-client/config-secret/v1"
	queueInfo  = "sseinspector-client/sqlcipher-queue/v1"
)

// Secret 是配置文件中的加密凭据。身份由调用方独立提供并参与认证。
type Secret struct {
	Version    int    `json:"version"`
	Generation string `json:"generation"`
	ID         string `json:"id"`
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

// GenerateMaster 创建新的随机主密钥；调用方负责将其交给 GPG 封装。
func GenerateMaster() ([]byte, error) {
	key := make([]byte, masterSize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("生成主密钥失败: %w", err)
	}
	return key, nil
}

func derive(master []byte, purpose string) ([]byte, error) {
	if len(master) != masterSize {
		return nil, errors.New("主密钥长度无效")
	}
	key, err := hkdf.Key(sha256.New, master, nil, purpose, masterSize)
	if err != nil {
		return nil, fmt.Errorf("派生子密钥失败: %w", err)
	}
	return key, nil
}

// QueueKey 按独立用途派生 SQLCipher 数据库密钥。
func QueueKey(master []byte) ([]byte, error) {
	return derive(master, queueInfo)
}

func secretCipher(master []byte) (cipher.AEAD, error) {
	key, err := derive(master, secretInfo)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("初始化凭据加密失败: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("初始化凭据认证失败: %w", err)
	}
	return gcm, nil
}

// associatedData 使用长度前缀绑定密钥代和凭据标识，避免不同字段组合产生歧义。
func associatedData(generation, id string) ([]byte, error) {
	if generation == "" || id == "" {
		return nil, errors.New("密钥代和凭据标识不能为空")
	}
	var data []byte
	for _, field := range []string{"sseinspector-client-secret-v1", generation, id} {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(field)))
		data = append(data, size[:]...)
		data = append(data, field...)
	}
	return data, nil
}

// Seal 先持久化 nonce 再加密，避免中断后再次使用已分配的随机数。
func Seal(ctx context.Context, master []byte, generation, id string, plaintext []byte, allocator *queue.Queue) (Secret, error) {
	if allocator == nil {
		return Secret{}, errors.New("未配置凭据随机数持久化")
	}
	aad, err := associatedData(generation, id)
	if err != nil {
		return Secret{}, err
	}
	gcm, err := secretCipher(master)
	if err != nil {
		return Secret{}, err
	}
	key, err := QueueKey(master)
	if err != nil {
		return Secret{}, err
	}
	defer clear(key)
	nonce, err := allocator.ReserveCredentialNonce(ctx, key)
	if err != nil {
		return Secret{}, fmt.Errorf("保留凭据随机数失败: %w", err)
	}
	if len(nonce) != nonceSize {
		return Secret{}, errors.New("凭据随机数长度无效")
	}
	return Secret{
		Version: 1, Generation: generation, ID: id,
		Nonce:      append([]byte(nil), nonce...),
		Ciphertext: gcm.Seal(nil, nonce, plaintext, aad),
	}, nil
}

// Open 校验凭据身份及密文完整性后返回明文；错误信息不包含凭据内容。
func Open(master []byte, generation, id string, secret Secret) ([]byte, error) {
	if secret.Version != 1 || secret.Generation != generation || secret.ID != id || len(secret.Nonce) != nonceSize {
		return nil, errors.New("加密凭据的版本或身份不匹配")
	}
	aad, err := associatedData(generation, id)
	if err != nil {
		return nil, err
	}
	gcm, err := secretCipher(master)
	if err != nil {
		return nil, err
	}
	plaintext, err := gcm.Open(nil, secret.Nonce, secret.Ciphertext, aad)
	if err != nil {
		return nil, fmt.Errorf("凭据解密或完整性校验失败: %w", err)
	}
	return plaintext, nil
}
