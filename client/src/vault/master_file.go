package vault

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

// 文件路径可能包含用户信息；保留系统原因但不把路径写入错误链。
func fileError(operation string, err error) error {
	if err == nil {
		return nil
	}
	var pathError *os.PathError
	if errors.As(err, &pathError) {
		err = pathError.Err
	}
	return fmt.Errorf("%s: %w", operation, err)
}

// CreateMasterFile 使用已有 GPG 公钥保护新主密钥；不得覆盖已有密钥文件。
func CreateMasterFile(ctx context.Context, gpg GPG, path string) ([]byte, error) {
	master, err := GenerateMaster()
	if err != nil {
		return nil, err
	}
	wrapped, err := gpg.Wrap(ctx, master)
	if err != nil {
		clear(master)
		return nil, err
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		clear(master)
		return nil, fileError("无法创建主密钥文件", err)
	}
	// 文件先独占创建；失败时不把未完成的密文当作可用密钥。
	written, writeErr := file.Write(wrapped)
	if writeErr == nil && written != len(wrapped) {
		writeErr = io.ErrShortWrite
	}
	if writeErr == nil {
		writeErr = file.Sync()
	}
	closeErr := file.Close()
	if writeErr != nil || closeErr != nil {
		clear(master)
		cleanupErr := os.Remove(path)
		return nil, errors.Join(fileError("保存主密钥文件失败", writeErr),
			fileError("关闭主密钥文件失败", closeErr), fileError("清理未完成的主密钥文件失败", cleanupErr))
	}
	return master, nil
}

// UnlockMasterFile 只解锁现有主密钥；缺失或损坏时不得创建替代密钥。
func UnlockMasterFile(ctx context.Context, gpg GPG, path string) ([]byte, error) {
	wrapped, err := os.ReadFile(path)
	if err != nil {
		return nil, fileError("无法读取主密钥文件", err)
	}
	return gpg.Unwrap(ctx, wrapped)
}
