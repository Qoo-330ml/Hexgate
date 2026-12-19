package gcfg

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"
)

// ErrConfigRevisionConflict 表示写入配置时客户端携带的 revision 与磁盘当前版本不一致。
var ErrConfigRevisionConflict = errors.New("config revision conflict")

// NormalizeRevision 标准化 ETag / X-Hexgate-Config-Revision 头的值，
// 去除可选的弱校验前缀 W/ 以及首尾双引号与空白。
func NormalizeRevision(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "W/")
	s = strings.TrimPrefix(s, "w/")
	s = strings.TrimSpace(s)
	s = strings.Trim(s, `"`)
	return strings.TrimSpace(s)
}

func computeRevisionFromBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:16])
}

func currentRevisionUnlocked(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return computeRevisionFromBytes(nil), nil
		}
		return "", fmt.Errorf("读取配置文件版本失败: %w", err)
	}
	return computeRevisionFromBytes(raw), nil
}

// LoadWithRevision 在排他文件锁内原子读取配置及对应内容版本号。
func LoadWithRevision(path string) (*Config, string, error) {
	var (
		cfg *Config
		rev string
	)
	err := withConfigLock(path, func() error {
		var loadErr error
		cfg, loadErr = loadUncached(path)
		if loadErr != nil {
			return loadErr
		}
		rev, loadErr = currentRevisionUnlocked(path)
		return loadErr
	})
	if err != nil {
		return nil, "", err
	}
	return cfg, rev, nil
}

// SaveIfMatch 在排他文件锁内执行乐观锁校验并原子写入配置。
// 当 expectedRevision 为空或 "*" 时跳过版本校验（兼容无头脚本/旧客户端）；
// 若版本不匹配则返回 ErrConfigRevisionConflict 以及当前磁盘最新版本号。
func SaveIfMatch(path string, cfg *Config, expectedRevision string) (newRevision string, currentRevision string, err error) {
	expected := NormalizeRevision(expectedRevision)
	err = withConfigLock(path, func() error {
		curr, revErr := currentRevisionUnlocked(path)
		if revErr != nil {
			return revErr
		}
		currentRevision = curr
		if expected != "" && expected != "*" && expected != curr {
			return ErrConfigRevisionConflict
		}
		if saveErr := save(path, cfg); saveErr != nil {
			return saveErr
		}
		next, revErr := currentRevisionUnlocked(path)
		if revErr != nil {
			return revErr
		}
		newRevision = next
		currentRevision = next
		return nil
	})
	return newRevision, currentRevision, err
}
