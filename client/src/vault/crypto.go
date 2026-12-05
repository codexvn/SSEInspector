// Package vault 实现客户端凭据和队列密钥的密码学操作。
package vault

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"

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

// headerValueID 是请求头密文的固定身份。密文不绑定具体请求头名称，
// 同一份密文可以出现在任意请求头中，由客户端自动识别。
const headerValueID = "header-value"

// HeaderValuePrefix 标识一个请求头值是本客户端可以解密的密文；
// 调用工具在配置里写入带此前缀的值，客户端只对带前缀的部分解密。
const HeaderValuePrefix = "ssei_enc_v1."

// headerValueMarker 也用于识别未来版本，避免将不支持的密文当成普通凭据转发。
const headerValueMarker = "ssei_enc_"

// SealHeaderValue 加密请求头明文，返回带标识的单行密文。
// 该值由调用工具写入自己的配置，客户端转发前解密；generation 随密文携带，
// 换代后的旧密文会被识别为不可解，而不是被当成普通明文透传。
func SealHeaderValue(ctx context.Context, master []byte, generation string, plaintext []byte, allocator *queue.Queue) (string, error) {
	secret, err := Seal(ctx, master, generation, headerValueID, plaintext, allocator)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString
	// 点号和 base64url 字符均可用于 Bearer 令牌，兼容自动添加认证方案的客户端。
	return HeaderValuePrefix + encoded([]byte(secret.Generation)) + "." + encoded(secret.Nonce) + "." + encoded(secret.Ciphertext), nil
}

// OpenHeaderValue 解析带标识的请求头密文并返回明文。
// 返回值 wrapped 报告该值是否带有本客户端的标识：不带标识的值由调用方原样透传；
// 带标识但无法解析或解密时返回错误，由调用方拒绝请求，避免把密文当凭据发给上游。
func OpenHeaderValue(master []byte, generation string, value string) (plaintext []byte, wrapped bool, err error) {
	if !strings.HasPrefix(value, headerValueMarker) {
		return nil, false, nil
	}
	if !strings.HasPrefix(value, HeaderValuePrefix) {
		return nil, true, errors.New("请求头密文版本不受支持")
	}
	parts := strings.Split(strings.TrimPrefix(value, HeaderValuePrefix), ".")
	if len(parts) != 3 {
		return nil, true, errors.New("请求头密文格式无效")
	}
	decoded := make([][]byte, 3)
	for index, part := range parts {
		data, err := base64.RawURLEncoding.DecodeString(part)
		if err != nil {
			return nil, true, errors.New("请求头密文格式无效")
		}
		decoded[index] = data
	}
	secret := Secret{Version: 1, Generation: string(decoded[0]), ID: headerValueID, Nonce: decoded[1], Ciphertext: decoded[2]}
	if secret.Generation != generation {
		return nil, true, errors.New("请求头密文由其他密钥代加密")
	}
	plaintext, err = Open(master, generation, headerValueID, secret)
	if err != nil {
		return nil, true, err
	}
	return plaintext, true, nil
}
