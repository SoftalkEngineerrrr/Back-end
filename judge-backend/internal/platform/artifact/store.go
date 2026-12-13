package artifact

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Store 定义测试数据制品存储接口（对应 P01、§4.7、§5.3.5）。
// 测试数据仅由主应用访问，禁止向学生或沙箱暴露主机目录路径。
type Store interface {
	PutTemp(ctx context.Context, r io.Reader, maxBytes int64) (tempKey string, size int64, sha256Hex string, err error)
	CommitFromTemp(ctx context.Context, tempKey, contentHash string) (objectKey string, err error)
	DeleteTemp(ctx context.Context, tempKey string) error
	Open(ctx context.Context, objectKey string) (io.ReadCloser, error)
	CleanupOrphanTemp(ctx context.Context, olderThan time.Duration) error
}

// LocalFSStore 基于主应用本地受限目录实现内容寻址制品存储（对应 §5.3.5、N01）。
type LocalFSStore struct {
	baseDir string
	tempDir string
	objDir  string
}

// NewLocalFSStore 初始化本地制品存储目录。
func NewLocalFSStore(baseDir string) (*LocalFSStore, error) {
	tempDir := filepath.Join(baseDir, "tmp")
	objDir := filepath.Join(baseDir, "objects")
	if err := os.MkdirAll(tempDir, 0o750); err != nil {
		return nil, fmt.Errorf("create temp dir: %w", err)
	}
	if err := os.MkdirAll(objDir, 0o750); err != nil {
		return nil, fmt.Errorf("create objects dir: %w", err)
	}
	return &LocalFSStore{
		baseDir: baseDir,
		tempDir: tempDir,
		objDir:  objDir,
	}, nil
}

// PutTemp 将上传流写入临时文件并计算字节大小与 SHA-256 摘要（对应 §5.3.5）。
func (s *LocalFSStore) PutTemp(_ context.Context, r io.Reader, maxBytes int64) (string, int64, string, error) {
	tempKey := uuid.NewString()
	tempPath := filepath.Join(s.tempDir, tempKey)

	f, err := os.OpenFile(tempPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o640)
	if err != nil {
		return "", 0, "", fmt.Errorf("create temp artifact: %w", err)
	}

	hasher := sha256.New()
	limited := io.LimitReader(r, maxBytes+1)
	n, err := io.Copy(io.MultiWriter(f, hasher), limited)
	closeErr := f.Close()
	if err != nil {
		_ = os.Remove(tempPath)
		return "", 0, "", fmt.Errorf("write temp artifact: %w", err)
	}
	if closeErr != nil {
		_ = os.Remove(tempPath)
		return "", 0, "", fmt.Errorf("close temp artifact: %w", closeErr)
	}
	if n > maxBytes {
		_ = os.Remove(tempPath)
		return "", 0, "", fmt.Errorf("artifact exceeds max bytes %d", maxBytes)
	}

	return tempKey, n, hex.EncodeToString(hasher.Sum(nil)), nil
}

func isValidSHA256Hex(h string) bool {
	if len(h) != 64 {
		return false
	}
	for i := 0; i < len(h); i++ {
		c := h[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// DeleteTemp 删除尚未提交的临时制品文件（用于前置校验或事务回滚后立即清理，ISSUE-012）。
func (s *LocalFSStore) DeleteTemp(_ context.Context, tempKey string) error {
	if tempKey == "" || strings.Contains(tempKey, "..") || strings.ContainsAny(tempKey, `/\`) {
		return nil
	}
	err := os.Remove(filepath.Join(s.tempDir, filepath.Base(tempKey)))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// CommitFromTemp 按内容哈希将临时文件原子转入只读对象区（对应 §5.3.5）。
func (s *LocalFSStore) CommitFromTemp(_ context.Context, tempKey, contentHash string) (string, error) {
	if tempKey == "" || strings.Contains(tempKey, "..") || strings.ContainsAny(tempKey, `/\`) || !isValidSHA256Hex(contentHash) {
		return "", fmt.Errorf("invalid artifact key or hash")
	}
	tempPath := filepath.Join(s.tempDir, filepath.Base(tempKey))
	subDir := contentHash[:2]
	objectKey := filepath.ToSlash(filepath.Join(subDir, contentHash))
	destDir := filepath.Join(s.objDir, subDir)
	destPath := filepath.Join(s.objDir, objectKey)

	if err := os.MkdirAll(destDir, 0o750); err != nil {
		return "", fmt.Errorf("create object subdir: %w", err)
	}
	if _, err := os.Stat(destPath); err == nil {
		// 内容寻址去重命中，清理冗余临时文件（失败由 CleanupOrphanTemp 兜底）。
		_ = os.Remove(tempPath)
		return objectKey, nil
	}
	if err := os.Rename(tempPath, destPath); err != nil {
		return "", fmt.Errorf("commit artifact: %w", err)
	}
	// 设置只读权限属防御加固，不阻断已落盘的内容寻址提交。
	_ = os.Chmod(destPath, 0o440)
	return objectKey, nil
}

// Open 打开已提交的只读测试数据对象。
func (s *LocalFSStore) Open(_ context.Context, objectKey string) (io.ReadCloser, error) {
	clean := filepath.Clean(objectKey)
	if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
		return nil, fmt.Errorf("invalid object key")
	}
	return os.Open(filepath.Join(s.objDir, clean))
}

// CleanupOrphanTemp 定时清理超时的孤立临时文件（对应 §5.3.5）。
func (s *LocalFSStore) CleanupOrphanTemp(ctx context.Context, olderThan time.Duration) error {
	entries, err := os.ReadDir(s.tempDir)
	if err != nil {
		return fmt.Errorf("read temp dir: %w", err)
	}
	cutoff := time.Now().UTC().Add(-olderThan)
	for _, entry := range entries {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().UTC().Before(cutoff) {
			// 孤立临时文件可能已被并发请求移除，单文件删除失败跳过并在下轮重试。
			_ = os.Remove(filepath.Join(s.tempDir, entry.Name()))
		}
	}
	return nil
}
