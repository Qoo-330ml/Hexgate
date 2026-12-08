package filemanager

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	sdkdriver "github.com/Qoo-330ml/Hexgate/internal/driver115/sdk"
	"github.com/Qoo-330ml/Hexgate/internal/httpx"
)

type RapidTransferDriver interface {
	GetFileInfo(ctx context.Context, fileID string) (*models.File, error)
	GetFileByPathFresh(ctx context.Context, path string) (*models.File, error)
	ListFiles(ctx context.Context, dirID string) ([]models.File, error)
	RapidUploadBySHA1(ctx context.Context, dirID, fileName string, fileSize int64, sha1Value, rangeSignKey, rangeSignValue string) (*models.File, error)
	DownloadInfoWithUA(ctx context.Context, pickCode, ua string) (*models.DownloadInfo, error)
}

type RapidTransferResult struct {
	File    *models.File
	Existed bool
}

func RapidTransfer(ctx context.Context, source, target RapidTransferDriver, sourceFileID, targetDirPath string, client *http.Client) (*RapidTransferResult, error) {
	sourceFile, err := source.GetFileInfo(ctx, strings.TrimSpace(sourceFileID))
	if err != nil {
		return nil, fmt.Errorf("读取源文件失败: %w", err)
	}
	if sourceFile == nil || sourceFile.IsDir() {
		return nil, fmt.Errorf("跨账号秒传暂不支持目录")
	}
	targetDir, err := target.GetFileByPathFresh(ctx, targetDirPath)
	if err != nil {
		return nil, fmt.Errorf("读取目标目录失败: %w", err)
	}
	if targetDir == nil || !targetDir.IsDir() {
		return nil, fmt.Errorf("目标路径不是目录")
	}

	children, err := target.ListFiles(ctx, targetDir.ID)
	if err != nil {
		return nil, fmt.Errorf("检查目标目录失败: %w", err)
	}
	return RapidTransferFile(ctx, source, target, sourceFile, targetDir, children, client)
}

func RapidTransferFile(ctx context.Context, source, target RapidTransferDriver, sourceFile, targetDir *models.File, targetChildren []models.File, client *http.Client) (*RapidTransferResult, error) {
	if sourceFile == nil || sourceFile.IsDir() {
		return nil, fmt.Errorf("跨账号秒传暂不支持目录")
	}
	if sourceFile.Size <= 0 || strings.TrimSpace(sourceFile.Sha1) == "" {
		return nil, fmt.Errorf("源文件缺少秒传所需的大小或 SHA1")
	}
	if targetDir == nil || !targetDir.IsDir() {
		return nil, fmt.Errorf("目标路径不是目录")
	}
	for i := range targetChildren {
		if targetChildren[i].Name != sourceFile.Name {
			continue
		}
		if !targetChildren[i].IsDir() && strings.EqualFold(targetChildren[i].Sha1, sourceFile.Sha1) {
			return &RapidTransferResult{File: &targetChildren[i], Existed: true}, nil
		}
		return nil, fmt.Errorf("目标目录已存在同名项目: %s", sourceFile.Name)
	}

	created, err := target.RapidUploadBySHA1(ctx, targetDir.ID, sourceFile.Name, sourceFile.Size, sourceFile.Sha1, "", "")
	if err == nil {
		if created == nil {
			return nil, fmt.Errorf("秒传返回空文件")
		}
		return &RapidTransferResult{File: created}, nil
	}

	var rangeErr *sdkdriver.RapidUploadRangeRequiredError
	if !errors.As(err, &rangeErr) || rangeErr.SignKey == "" || rangeErr.SignCheck == "" {
		return nil, err
	}
	if strings.TrimSpace(sourceFile.PickCode) == "" {
		return nil, fmt.Errorf("115 要求 Range 校验，但源文件缺少 PickCode")
	}
	signValue, err := RangeSHA1(ctx, source, sourceFile.PickCode, rangeErr.SignCheck, client)
	if err != nil {
		return nil, fmt.Errorf("计算源文件 range SHA1 失败: %w", err)
	}
	created, err = target.RapidUploadBySHA1(ctx, targetDir.ID, sourceFile.Name, sourceFile.Size, sourceFile.Sha1, rangeErr.SignKey, signValue)
	if err != nil {
		return nil, err
	}
	if created == nil {
		return nil, fmt.Errorf("秒传返回空文件")
	}
	return &RapidTransferResult{File: created}, nil
}

func RangeSHA1(ctx context.Context, source RapidTransferDriver, pickCode, rangeSpec string, client *http.Client) (string, error) {
	var start, end int64
	if _, err := fmt.Sscanf(rangeSpec, "%d-%d", &start, &end); err != nil || start < 0 || end < start {
		return "", fmt.Errorf("无效的 range: %s", rangeSpec)
	}
	// 秒传 Range 校验属于后台批量任务：标记为低优先级，避免与播放取链抢 115 限速队列。
	info, err := source.DownloadInfoWithUA(driver115.WithBackgroundPriority(ctx), pickCode, sdkdriver.UA115Disk)
	if err != nil {
		return "", err
	}
	if info == nil || info.URL == "" {
		return "", fmt.Errorf("源文件下载地址为空")
	}
	if client == nil {
		// range 校验只取一个区间的字节（远小于响应上限），用带整体超时的共享 client。
		client = httpx.Default()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, info.URL, nil)
	if err != nil {
		return "", err
	}
	for _, key := range []string{"User-Agent", "Cookie", "Referer"} {
		if value := info.Header.Get(key); value != "" {
			req.Header.Set(key, value)
		}
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", sdkdriver.UA115Disk)
	}
	if req.Header.Get("Referer") == "" {
		req.Header.Set("Referer", "https://115.com/")
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, end))

	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusPartialContent {
		return "", fmt.Errorf("range 请求返回状态码 %d", resp.StatusCode)
	}
	hash := sha1.New()
	if _, err := io.CopyN(hash, resp.Body, end-start+1); err != nil {
		return "", err
	}
	return strings.ToUpper(hex.EncodeToString(hash.Sum(nil))), nil
}
