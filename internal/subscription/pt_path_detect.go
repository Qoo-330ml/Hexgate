package subscription

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

const (
	probePieceLength      = 16384 // 16 KiB per file = 1 independent BitTorrent piece per candidate dir
	defaultDetectMaxDepth = 4
	defaultMaxProbeDirs   = 32
	defaultProbeTimeout   = 8 * time.Second
)

// DownloaderProbeClient is the minimal downloader interface required by path auto-detection.
// It can be backed by either a saved downloader catalog entry or an ephemeral unsaved draft client.
type DownloaderProbeClient interface {
	GetStatus(ctx context.Context) (*vfsplugin.DownloaderStatusResponse, error)
	ListTasks(ctx context.Context, req vfsplugin.DownloaderListRequest) (*vfsplugin.DownloaderListResponse, error)
	GetTorrent(ctx context.Context, req vfsplugin.DownloaderGetRequest) (*vfsplugin.DownloaderTask, error)
	Submit(ctx context.Context, req vfsplugin.DownloaderSubmitRequest) (*vfsplugin.DownloaderSubmitResponse, error)
	Recheck(ctx context.Context, infoHash string) error
	DeleteTasks(ctx context.Context, req vfsplugin.DownloaderDeleteRequest) (*vfsplugin.DownloaderDeleteResponse, error)
}

// DownloaderPathCandidate represents one suggested local directory inside Hexgate.
type DownloaderPathCandidate struct {
	LocalPath string `json:"local_path"`
	Reason    string `json:"reason,omitempty"`
}

// DownloaderPathDetectResult describes the outcome of automatic downloader->Hexgate path detection.
type DownloaderPathDetectResult struct {
	Detected            bool                      `json:"detected"`
	Method              string                    `json:"method"` // "fingerprint" | "hash_probe" | "candidates" | "unmapped"
	SamePath            bool                      `json:"same_path"`
	RemoteSavePath      string                    `json:"remote_save_path"`
	LocalSavePath       string                    `json:"local_save_path,omitempty"`
	SuggestedLocalField string                    `json:"suggested_local_field,omitempty"`
	Writable            bool                      `json:"writable"`
	MatchedSamples      int                       `json:"matched_samples,omitempty"`
	CheckedDirs         int                       `json:"checked_dirs,omitempty"`
	MountRoots          []string                  `json:"mount_roots,omitempty"`
	Candidates          []DownloaderPathCandidate `json:"candidates,omitempty"`
	Message             string                    `json:"message"`
}

// PathDetectOptions customizes path auto-detection (mainly for timeouts and test root injection).
type PathDetectOptions struct {
	RemoteSavePath     string
	HintLocalDirs      []string
	MountRoots         []string
	ExcludePaths       []string
	MaxDepth           int
	MaxProbeDirs       int
	DisableActiveProbe bool
	ProbeTimeout       time.Duration
	ProbePollInterval  time.Duration
}

// CatalogProbeClient adapts a saved DownloaderCatalog + downloaderID into a DownloaderProbeClient.
type CatalogProbeClient struct {
	Catalog      DownloaderCatalog
	DownloaderID string
}

func (c *CatalogProbeClient) GetStatus(ctx context.Context) (*vfsplugin.DownloaderStatusResponse, error) {
	return c.Catalog.GetStatus(ctx, c.DownloaderID)
}

func (c *CatalogProbeClient) ListTasks(ctx context.Context, req vfsplugin.DownloaderListRequest) (*vfsplugin.DownloaderListResponse, error) {
	return c.Catalog.ListTasks(ctx, c.DownloaderID, req)
}

func (c *CatalogProbeClient) GetTorrent(ctx context.Context, req vfsplugin.DownloaderGetRequest) (*vfsplugin.DownloaderTask, error) {
	return c.Catalog.GetTorrent(ctx, c.DownloaderID, req)
}

func (c *CatalogProbeClient) Submit(ctx context.Context, req vfsplugin.DownloaderSubmitRequest) (*vfsplugin.DownloaderSubmitResponse, error) {
	return c.Catalog.Submit(ctx, c.DownloaderID, req)
}

func (c *CatalogProbeClient) Recheck(ctx context.Context, infoHash string) error {
	if rc, ok := c.Catalog.(DownloaderRecheckerCatalog); ok {
		return rc.Recheck(ctx, c.DownloaderID, infoHash)
	}
	return fmt.Errorf("当前下载器客户端不支持触发校验")
}

func (c *CatalogProbeClient) DeleteTasks(ctx context.Context, req vfsplugin.DownloaderDeleteRequest) (*vfsplugin.DownloaderDeleteResponse, error) {
	return c.Catalog.DeleteTasks(ctx, c.DownloaderID, req)
}

// DetectDownloaderPath automatically identifies which container/host path inside Hexgate
// corresponds to the downloader's save path using a multi-layer strategy:
//  1. Completed torrent file fingerprint matching (relative path + exact byte size; read-only safe)
//  2. Reverse active hash probe (write 16KB hidden probe files + paused no-tracker torrent recheck; works on empty downloaders)
//  3. Mount-root candidate suggestions + actionable diagnostics
func DetectDownloaderPath(ctx context.Context, dl DownloaderProbeClient, opts PathDetectOptions) (*DownloaderPathDetectResult, error) {
	if dl == nil {
		return nil, fmt.Errorf("下载器客户端不能为空")
	}
	if opts.MaxDepth <= 0 {
		opts.MaxDepth = defaultDetectMaxDepth
	}
	if opts.MaxProbeDirs <= 0 {
		opts.MaxProbeDirs = defaultMaxProbeDirs
	}
	if opts.ProbeTimeout <= 0 {
		opts.ProbeTimeout = defaultProbeTimeout
	}
	if opts.ProbePollInterval <= 0 {
		opts.ProbePollInterval = 180 * time.Millisecond
	}

	remoteSavePath := cleanPosixDir(opts.RemoteSavePath)
	if remoteSavePath == "" {
		st, err := dl.GetStatus(ctx)
		if err != nil {
			return nil, fmt.Errorf("连接下载器获取默认保存路径失败: %w", err)
		}
		if st != nil {
			remoteSavePath = cleanPosixDir(st.DefaultSavePath)
		}
	}
	if remoteSavePath == "" {
		return &DownloaderPathDetectResult{
			Detected: false,
			Method:   "unmapped",
			Message:  "未能从下载器获取到默认下载目录，请先填写「默认下载目录」后重试",
		}, nil
	}

	mountRoots := opts.MountRoots
	if len(mountRoots) == 0 {
		mountRoots = DiscoverExternalMountRoots(opts.ExcludePaths)
	}
	mountRoots = dedupeCleanDirs(mountRoots)

	// Layer 1: Completed torrent file fingerprint matching (read-only safe, zero disk writes).
	if fpRes := detectByCompletedTorrentFingerprints(ctx, dl, remoteSavePath, mountRoots, opts.HintLocalDirs, opts.MaxDepth+1); fpRes != nil {
		fpRes.MountRoots = mountRoots
		return fpRes, nil
	}

	// Layer 2: Reverse active hash probe (works even when downloader has 0 torrents, and catches
	// same-name-but-different-mount false positives).
	var checkedDirs int
	var readOnlySkipped int
	var probeErr error
	if !opts.DisableActiveProbe {
		var probeRes *DownloaderPathDetectResult
		probeRes, checkedDirs, readOnlySkipped, probeErr = detectByReverseHashProbe(ctx, dl, remoteSavePath, mountRoots, opts)
		if probeRes != nil {
			probeRes.MountRoots = mountRoots
			return probeRes, nil
		}
	}

	// Layer 3: Fallback candidate suggestions & precise diagnostics.
	candidates := buildFallbackCandidates(remoteSavePath, mountRoots, opts.HintLocalDirs, opts.MaxDepth)
	res := &DownloaderPathDetectResult{
		Detected:       false,
		Method:         "unmapped",
		RemoteSavePath: remoteSavePath,
		CheckedDirs:    checkedDirs,
		MountRoots:     mountRoots,
		Candidates:     candidates,
	}
	if len(candidates) > 0 {
		res.Method = "candidates"
	}

	switch {
	case checkedDirs > 0 && probeErr == nil:
		res.Message = fmt.Sprintf("已对 %d 个可写挂载目录执行反向哈希探针，均未命中下载器目录 %s；请确认已将下载目录挂载到 Hexgate 容器，或在下方候选目录中手动指定（也可等首个任务下载完成后自动学习）", checkedDirs, remoteSavePath)
	case checkedDirs == 0 && readOnlySkipped > 0:
		res.Message = fmt.Sprintf("检测到 %d 个外部挂载目录但均为只读权限（:ro），且下载器暂无已完成任务用于指纹反查；请在下方手动选择对应路径，或等待首个任务下载完成后自动学习", readOnlySkipped)
	case len(mountRoots) == 0 && !dirExists(remoteSavePath):
		res.Message = fmt.Sprintf("未在 Hexgate 容器内检测到外部数据卷挂载，且 %s 不存在；请先在 Docker 中将下载器的下载目录挂载进 Hexgate 容器", remoteSavePath)
	case probeErr != nil:
		res.Message = fmt.Sprintf("自动探针未能完成（%v），可从候选目录中手动选择，或等待首个任务下载完成后自动学习", probeErr)
	default:
		res.Message = fmt.Sprintf("暂未自动定位到 %s 在 Hexgate 内的对应目录，请从候选目录中选择或手动填写", remoteSavePath)
	}
	return res, nil
}

// detectByCompletedTorrentFingerprints inspects up to 5 completed torrents in the downloader
// and locates their exact files (relative path + byte size) under Hexgate's mounted roots.
func detectByCompletedTorrentFingerprints(
	ctx context.Context,
	dl DownloaderProbeClient,
	remoteSavePath string,
	mountRoots []string,
	hintDirs []string,
	maxDepth int,
) *DownloaderPathDetectResult {
	listResp, err := dl.ListTasks(ctx, vfsplugin.DownloaderListRequest{IncludeFiles: false})
	if err != nil || listResp == nil || len(listResp.Tasks) == 0 {
		return nil
	}

	var completed []vfsplugin.DownloaderTask
	for _, t := range listResp.Tasks {
		if strings.TrimSpace(t.InfoHash) == "" || strings.TrimSpace(t.SavePath) == "" {
			continue
		}
		if t.Progress >= 0.99 || t.State == "seeding" || t.State == "completed" {
			completed = append(completed, t)
		}
	}
	if len(completed) == 0 {
		return nil
	}

	// Prefer tasks whose SavePath matches or sits inside remoteSavePath, then newest/largest.
	sort.Slice(completed, func(i, j int) bool {
		pi := savePathAffinity(cleanPosixDir(completed[i].SavePath), remoteSavePath)
		pj := savePathAffinity(cleanPosixDir(completed[j].SavePath), remoteSavePath)
		if pi != pj {
			return pi > pj
		}
		return completed[i].CompletedAt > completed[j].CompletedAt
	})

	searchRoots := buildFingerprintSearchRoots(mountRoots, hintDirs, remoteSavePath)
	const maxSamples = 5
	type vote struct {
		localPath string
		count     int
	}
	votes := map[string]*vote{}
	inspected := 0

	for _, t := range completed {
		if inspected >= maxSamples {
			break
		}
		task := &t
		if len(task.Files) == 0 {
			full, gErr := dl.GetTorrent(ctx, vfsplugin.DownloaderGetRequest{
				InfoHash:     t.InfoHash,
				IncludeFiles: true,
			})
			if gErr != nil || full == nil {
				continue
			}
			task = full
		}
		if len(task.Files) == 0 {
			continue
		}
		inspected++
		sampleLocalDir, matchedFiles := FindLocalSaveDirForTask(task, searchRoots, maxDepth)
		if sampleLocalDir == "" || matchedFiles == 0 {
			continue
		}
		derivedLocal := mapTargetRemoteUsingSample(remoteSavePath, cleanPosixDir(task.SavePath), sampleLocalDir)
		if derivedLocal == "" {
			continue
		}
		key := filepath.Clean(derivedLocal)
		if v, ok := votes[key]; ok {
			v.count++
		} else {
			votes[key] = &vote{localPath: key, count: 1}
		}
		// Early exit once 2 independent torrents agree on the exact same mapping.
		if votes[key].count >= 2 {
			break
		}
	}

	var best *vote
	for _, v := range votes {
		if best == nil || v.count > best.count {
			best = v
		}
	}
	if best == nil {
		return nil
	}

	localClean := filepath.Clean(best.localPath)
	samePath := cleanPosixDir(localClean) == remoteSavePath
	writable := isDirWritable(localClean)
	suggested := localClean
	if samePath {
		suggested = ""
	}
	msg := fmt.Sprintf("已通过 %d 个已完成任务的文件指纹自动匹配到路径（%s → %s）", best.count, remoteSavePath, localClean)
	if samePath {
		msg = fmt.Sprintf("已通过 %d 个已完成任务验证同路径直通（%s），本机对应路径留空即可", best.count, remoteSavePath)
	}
	if !writable && dirExists(localClean) {
		msg += "；注意该目录当前为只读，上传时将自动退化到 data/staging 复制暂存"
	}
	return &DownloaderPathDetectResult{
		Detected:            true,
		Method:              "fingerprint",
		SamePath:            samePath,
		RemoteSavePath:      remoteSavePath,
		LocalSavePath:       localClean,
		SuggestedLocalField: suggested,
		Writable:            writable,
		MatchedSamples:      best.count,
		Message:             msg,
	}
}

// FindLocalSaveDirForTask locates the host/container directory corresponding to task.SavePath
// by matching the task's completed files' relative paths and exact byte sizes under searchRoots.
// Returns (localSaveDir, matchedFileCount).
func FindLocalSaveDirForTask(task *vfsplugin.DownloaderTask, searchRoots []string, maxDepth int) (string, int) {
	if task == nil || len(task.Files) == 0 {
		return "", 0
	}
	if maxDepth <= 0 {
		maxDepth = defaultDetectMaxDepth + 1
	}

	// Pick up to 4 completed files with non-zero size, prioritizing largest files (uniqueness).
	type targetFile struct {
		relSlash string
		base     string
		size     int64
	}
	var targets []targetFile
	for _, f := range task.Files {
		if f.Size <= 0 || f.Progress < 0.99 {
			continue
		}
		rel := strings.TrimLeft(path.Clean("/"+strings.ReplaceAll(strings.TrimSpace(f.Name), "\\", "/")), "/")
		if rel == "" || rel == "." || strings.HasPrefix(rel, "..") {
			continue
		}
		targets = append(targets, targetFile{
			relSlash: rel,
			base:     path.Base(rel),
			size:     f.Size,
		})
	}
	if len(targets) == 0 {
		return "", 0
	}
	sort.Slice(targets, func(i, j int) bool {
		return targets[i].size > targets[j].size
	})
	if len(targets) > 4 {
		targets = targets[:4]
	}

	// Verify helper: count how many target files exist with exact size under candidateSaveDir.
	verifyDir := func(candidateSaveDir string) int {
		if strings.TrimSpace(candidateSaveDir) == "" {
			return 0
		}
		hits := 0
		for _, tf := range targets {
			full := filepath.Join(candidateSaveDir, filepath.FromSlash(tf.relSlash))
			if info, err := os.Stat(full); err == nil && !info.IsDir() && info.Size() == tf.size {
				hits++
			}
		}
		return hits
	}

	// Fast path: check task.SavePath directly first (same-path deployment).
	if sp := cleanPosixDir(task.SavePath); sp != "" && dirExists(sp) {
		if hits := verifyDir(sp); hits > 0 {
			return filepath.Clean(sp), hits
		}
	}

	// Build basename -> targets lookup for bounded scan across external mounts.
	byBase := make(map[string][]targetFile, len(targets))
	for _, tf := range targets {
		byBase[tf.base] = append(byBase[tf.base], tf)
	}

	bestDir := ""
	bestHits := 0
	visitedDirs := 0
	const maxVisitedDirs = 5000

	for _, root := range dedupeCleanDirs(searchRoots) {
		if !dirExists(root) {
			continue
		}
		rootClean := filepath.Clean(root)
		_ = filepath.WalkDir(rootClean, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if p != rootClean {
					if shouldSkipScanDirName(d.Name()) {
						return filepath.SkipDir
					}
					if relDepth(rootClean, p) > maxDepth {
						return filepath.SkipDir
					}
				}
				visitedDirs++
				if visitedDirs > maxVisitedDirs {
					return filepath.SkipAll
				}
				return nil
			}

			cands, ok := byBase[d.Name()]
			if !ok {
				return nil
			}
			info, statErr := d.Info()
			if statErr != nil || info.IsDir() {
				return nil
			}
			pSlash := filepath.ToSlash(filepath.Clean(p))
			for _, tf := range cands {
				if info.Size() != tf.size {
					continue
				}
				suffix := "/" + tf.relSlash
				if !strings.HasSuffix(pSlash, suffix) {
					continue
				}
				derived := strings.TrimSuffix(pSlash, suffix)
				if derived == "" {
					derived = "/"
				}
				derivedLocal := filepath.FromSlash(derived)
				hits := verifyDir(derivedLocal)
				if hits > bestHits {
					bestHits = hits
					bestDir = filepath.Clean(derivedLocal)
					if bestHits == len(targets) {
						return filepath.SkipAll
					}
				}
			}
			return nil
		})
		if bestHits == len(targets) {
			break
		}
	}
	return bestDir, bestHits
}

// detectByReverseHashProbe writes 16KB hidden probe files into candidate mounted directories,
// submits one paused private no-tracker .torrent to the downloader, triggers local hash recheck,
// and identifies with SHA-1 certainty which local directory maps to remoteSavePath.
func detectByReverseHashProbe(
	ctx context.Context,
	dl DownloaderProbeClient,
	remoteSavePath string,
	mountRoots []string,
	opts PathDetectOptions,
) (result *DownloaderPathDetectResult, checkedDirs int, readOnlySkipped int, retErr error) {
	probeDirs, roCount := collectProbeCandidateDirs(remoteSavePath, mountRoots, opts.HintLocalDirs, opts.MaxDepth, opts.MaxProbeDirs)
	readOnlySkipped = roCount
	if len(probeDirs) == 0 {
		return nil, 0, roCount, nil
	}

	matchedDir, err := runSingleReverseHashProbe(ctx, dl, remoteSavePath, probeDirs, opts.ProbeTimeout, opts.ProbePollInterval)
	checkedDirs = len(probeDirs)
	if err != nil {
		return nil, checkedDirs, roCount, err
	}
	if matchedDir != "" {
		return buildProbeHitResult(remoteSavePath, matchedDir, checkedDirs, false), checkedDirs, roCount, nil
	}

	// If remoteSavePath (e.g. /downloads/hexgate) does not exist yet on disk, retry one level up
	// (/downloads) so we can still accurately map /downloads/hexgate -> <matchedParent>/hexgate.
	parentRemote := cleanPosixDir(path.Dir(remoteSavePath))
	if parentRemote != "" && parentRemote != "/" && parentRemote != remoteSavePath {
		parentProbeDirs, _ := collectProbeCandidateDirs(parentRemote, mountRoots, opts.HintLocalDirs, opts.MaxDepth, opts.MaxProbeDirs)
		if len(parentProbeDirs) > 0 {
			matchedParent, pErr := runSingleReverseHashProbe(ctx, dl, parentRemote, parentProbeDirs, opts.ProbeTimeout, opts.ProbePollInterval)
			if pErr == nil && matchedParent != "" {
				derived := filepath.Join(matchedParent, path.Base(remoteSavePath))
				return buildProbeHitResult(remoteSavePath, derived, checkedDirs, true), checkedDirs, roCount, nil
			}
		}
	}

	return nil, checkedDirs, roCount, nil
}

func buildProbeHitResult(remoteSavePath, localDir string, checkedDirs int, viaParent bool) *DownloaderPathDetectResult {
	localClean := filepath.Clean(localDir)
	samePath := cleanPosixDir(localClean) == remoteSavePath
	suggested := localClean
	if samePath {
		suggested = ""
	}
	var msg string
	switch {
	case samePath && !viaParent:
		msg = fmt.Sprintf("反向哈希探针验证通过：同路径直通（%s），本机对应路径留空即可", remoteSavePath)
	case samePath && viaParent:
		msg = fmt.Sprintf("反向哈希探针通过上级目录验证同路径直通（%s），下载子目录将在首个任务时自动创建", remoteSavePath)
	case viaParent:
		msg = fmt.Sprintf("反向哈希探针通过上级目录精确推导映射（%s → %s）", remoteSavePath, localClean)
	default:
		msg = fmt.Sprintf("反向哈希探针精确命中容器目录（%s → %s）", remoteSavePath, localClean)
	}
	return &DownloaderPathDetectResult{
		Detected:            true,
		Method:              "hash_probe",
		SamePath:            samePath,
		RemoteSavePath:      remoteSavePath,
		LocalSavePath:       localClean,
		SuggestedLocalField: suggested,
		Writable:            true,
		MatchedSamples:      1,
		CheckedDirs:         checkedDirs,
		Message:             msg,
	}
}

func runSingleReverseHashProbe(
	ctx context.Context,
	dl DownloaderProbeClient,
	remoteSavePath string,
	candidateDirs []string,
	timeout time.Duration,
	pollInterval time.Duration,
) (string, error) {
	if len(candidateDirs) == 0 {
		return "", nil
	}
	tokenBytes := make([]byte, 8)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", err
	}
	token := hex.EncodeToString(tokenBytes)
	probeRootName := ".hexgate-probe-" + token

	type writtenProbe struct {
		candidateDir string
		probeDir     string
		fileName     string
		payload      []byte
	}
	written := make([]writtenProbe, 0, len(candidateDirs))
	defer func() {
		for _, w := range written {
			_ = os.RemoveAll(w.probeDir)
		}
	}()

	for i, dir := range candidateDirs {
		probeDir := filepath.Join(dir, probeRootName)
		if err := os.MkdirAll(probeDir, 0o755); err != nil {
			continue
		}
		_ = os.Chmod(probeDir, 0o755)
		fileName := fmt.Sprintf("p%d.bin", i)
		payload := buildProbeFilePayload(token, i, probePieceLength)
		filePath := filepath.Join(probeDir, fileName)
		if err := os.WriteFile(filePath, payload, 0o644); err != nil {
			_ = os.RemoveAll(probeDir)
			continue
		}
		_ = os.Chmod(filePath, 0o644)
		written = append(written, writtenProbe{
			candidateDir: dir,
			probeDir:     probeDir,
			fileName:     fileName,
			payload:      payload,
		})
	}
	if len(written) == 0 {
		return "", nil
	}

	probeFiles := make([]probeTorrentFile, 0, len(written))
	fileToDir := make(map[string]string, len(written))
	for _, w := range written {
		probeFiles = append(probeFiles, probeTorrentFile{
			Name:    w.fileName,
			Payload: w.payload,
		})
		fileToDir[w.fileName] = w.candidateDir
	}

	torrentBytes, infoHash := buildProbeTorrent(probeRootName, probePieceLength, probeFiles)
	autoTMM := false
	subResp, err := dl.Submit(ctx, vfsplugin.DownloaderSubmitRequest{
		Kind:          "torrent",
		PayloadB64:    base64.StdEncoding.EncodeToString(torrentBytes),
		InfoHash:      infoHash,
		SavePath:      remoteSavePath,
		Category:      "",
		Tags:          []string{"hexgate-probe"},
		Paused:        true,
		ContentLayout: "original",
		AutoTMM:       &autoTMM,
	})
	if err != nil {
		return "", fmt.Errorf("提交探针种子失败: %w", err)
	}
	if subResp != nil && strings.TrimSpace(subResp.InfoHash) != "" {
		infoHash = strings.ToLower(strings.TrimSpace(subResp.InfoHash))
	}

	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = dl.DeleteTasks(cleanCtx, vfsplugin.DownloaderDeleteRequest{
			Hashes:      []string{infoHash},
			DeleteFiles: false,
		})
	}()

	if err := dl.Recheck(ctx, infoHash); err != nil {
		return "", fmt.Errorf("触发探针校验失败: %w", err)
	}

	deadline := time.Now().Add(timeout)
	sawChecking := false
	settledPolls := 0

	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(pollInterval):
		}

		task, gErr := dl.GetTorrent(ctx, vfsplugin.DownloaderGetRequest{
			InfoHash:     infoHash,
			IncludeFiles: true,
		})
		if gErr == nil && task != nil {
			for _, f := range task.Files {
				if f.Progress < 0.99 {
					continue
				}
				base := path.Base(strings.ReplaceAll(strings.TrimSpace(f.Name), "\\", "/"))
				if matched, ok := fileToDir[base]; ok {
					return matched, nil
				}
			}
			if task.State == "checking" {
				sawChecking = true
				settledPolls = 0
			} else if sawChecking {
				// Recheck finished and no probe file matched.
				return "", nil
			} else {
				settledPolls++
				// Give asynchronous recheck scheduling up to 3 polls (~540ms) to either report a hit or enter "checking".
				if settledPolls >= 3 {
					return "", nil
				}
			}
		}

		if time.Now().After(deadline) {
			return "", nil
		}
	}
}

type probeTorrentFile struct {
	Name    string
	Payload []byte
}

func buildProbeFilePayload(token string, idx int, size int) []byte {
	out := make([]byte, size)
	var seedBuf [8]byte
	binary.BigEndian.PutUint64(seedBuf[:], uint64(idx))
	h := sha256.Sum256(append([]byte("hexgate-probe:"+token+":"), seedBuf[:]...))
	for off := 0; off < size; off += len(h) {
		binary.BigEndian.PutUint32(h[:4], uint32(off))
		block := sha256.Sum256(h[:])
		copy(out[off:], block[:])
	}
	return out
}

// buildProbeTorrent constructs a valid private, trackerless BitTorrent v1 .torrent in memory
// where each probe file has exact length == pieceLength (1 independent SHA-1 piece per file),
// plus a trailing sentinel file that is never written to disk so the torrent never seeds.
func buildProbeTorrent(rootName string, pieceLength int, files []probeTorrentFile) ([]byte, string) {
	sentinel := buildProbeFilePayload(rootName+"-sentinel", 999999, pieceLength)
	allFiles := make([]probeTorrentFile, 0, len(files)+1)
	allFiles = append(allFiles, files...)
	allFiles = append(allFiles, probeTorrentFile{Name: "sentinel.bin", Payload: sentinel})

	pieces := make([]byte, 0, len(allFiles)*sha1.Size)
	for _, f := range allFiles {
		sum := sha1.Sum(f.Payload)
		pieces = append(pieces, sum[:]...)
	}

	// Build info dictionary with strictly sorted keys: files, name, piece length, pieces, private.
	var infoBuf bytes.Buffer
	infoBuf.WriteByte('d')

	writeBencodeString(&infoBuf, "files")
	infoBuf.WriteByte('l')
	for _, f := range allFiles {
		infoBuf.WriteByte('d')
		writeBencodeString(&infoBuf, "length")
		writeBencodeInt(&infoBuf, int64(len(f.Payload)))
		writeBencodeString(&infoBuf, "path")
		infoBuf.WriteByte('l')
		writeBencodeString(&infoBuf, f.Name)
		infoBuf.WriteByte('e')
		infoBuf.WriteByte('e')
	}
	infoBuf.WriteByte('e')

	writeBencodeString(&infoBuf, "name")
	writeBencodeString(&infoBuf, rootName)

	writeBencodeString(&infoBuf, "piece length")
	writeBencodeInt(&infoBuf, int64(pieceLength))

	writeBencodeString(&infoBuf, "pieces")
	writeBencodeBytes(&infoBuf, pieces)

	writeBencodeString(&infoBuf, "private")
	writeBencodeInt(&infoBuf, 1)

	infoBuf.WriteByte('e')

	infoRaw := infoBuf.Bytes()
	infoSum := sha1.Sum(infoRaw)
	infoHash := strings.ToLower(hex.EncodeToString(infoSum[:]))

	var rootBuf bytes.Buffer
	rootBuf.WriteByte('d')
	writeBencodeString(&rootBuf, "created by")
	writeBencodeString(&rootBuf, "Hexgate Path Probe")
	writeBencodeString(&rootBuf, "info")
	rootBuf.Write(infoRaw)
	rootBuf.WriteByte('e')

	return rootBuf.Bytes(), infoHash
}

func writeBencodeString(buf *bytes.Buffer, s string) {
	buf.WriteString(strconv.Itoa(len(s)))
	buf.WriteByte(':')
	buf.WriteString(s)
}

func writeBencodeBytes(buf *bytes.Buffer, b []byte) {
	buf.WriteString(strconv.Itoa(len(b)))
	buf.WriteByte(':')
	buf.Write(b)
}

func writeBencodeInt(buf *bytes.Buffer, n int64) {
	buf.WriteByte('i')
	buf.WriteString(strconv.FormatInt(n, 10))
	buf.WriteByte('e')
}

// DiscoverExternalMountRoots reads /proc/self/mountinfo (on Linux/Docker) to identify external
// user-mounted storage volumes while excluding virtual filesystems and Hexgate internal paths.
func DiscoverExternalMountRoots(extraExclude []string) []string {
	raw, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	candidates := parseMountInfo(string(raw), extraExclude)
	out := make([]string, 0, len(candidates))
	for _, p := range candidates {
		if dirExists(p) {
			out = append(out, p)
		}
	}
	return dedupeCleanDirs(out)
}

var ignoredMountFSTypes = map[string]bool{
	"proc":        true,
	"sysfs":       true,
	"tmpfs":       true,
	"devtmpfs":    true,
	"devpts":      true,
	"cgroup":      true,
	"cgroup2":     true,
	"mqueue":      true,
	"hugetlbfs":   true,
	"debugfs":     true,
	"tracefs":     true,
	"securityfs":  true,
	"pstore":      true,
	"bpf":         true,
	"overlay":     true,
	"squashfs":    true,
	"autofs":      true,
	"rpc_pipefs":  true,
	"fusectl":     true,
	"configfs":    true,
	"efivarfs":    true,
	"nsfs":        true,
	"ramfs":       true,
	"binfmt_misc": true,
	"devfs":       true,
}

var ignoredMountPrefixes = []string{
	"/proc", "/sys", "/dev", "/run", "/etc", "/usr", "/bin", "/sbin",
	"/lib", "/lib64", "/var", "/tmp", "/root", "/boot", "/app",
	"/data", "/strm", "/config",
}

func parseMountInfo(content string, extraExclude []string) []string {
	excludes := make([]string, 0, len(ignoredMountPrefixes)+len(extraExclude))
	excludes = append(excludes, ignoredMountPrefixes...)
	for _, ex := range extraExclude {
		if c := cleanPosixDir(ex); c != "" && c != "/" {
			excludes = append(excludes, c)
		}
	}

	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, " - ", 2)
		if len(parts) != 2 {
			continue
		}
		left := strings.Fields(parts[0])
		right := strings.Fields(parts[1])
		if len(left) < 5 || len(right) < 1 {
			continue
		}
		fsType := strings.ToLower(strings.TrimSpace(right[0]))
		if ignoredMountFSTypes[fsType] {
			continue
		}
		mp := cleanPosixDir(unescapeMountPath(left[4]))
		if mp == "" || mp == "/" {
			continue
		}
		excluded := false
		for _, pref := range excludes {
			if mp == pref || strings.HasPrefix(mp, pref+"/") {
				excluded = true
				break
			}
		}
		if excluded || seen[mp] {
			continue
		}
		seen[mp] = true
		out = append(out, mp)
	}
	sort.Strings(out)
	return out
}

func unescapeMountPath(raw string) string {
	if !strings.Contains(raw, "\\") {
		return raw
	}
	replacer := strings.NewReplacer(
		`\040`, " ",
		`\011`, "\t",
		`\012`, "\n",
		`\134`, `\`,
	)
	return replacer.Replace(raw)
}

func collectProbeCandidateDirs(remoteSavePath string, mountRoots, hintDirs []string, maxDepth, maxDirs int) (writable []string, readOnlyCount int) {
	type scoredDir struct {
		path  string
		score int
	}
	scores := map[string]int{}
	add := func(p string, score int) {
		c := filepath.Clean(strings.TrimSpace(p))
		if c == "" || c == "." || c == "/" {
			return
		}
		if prev, ok := scores[c]; !ok || score > prev {
			scores[c] = score
		}
	}

	if dirExists(remoteSavePath) {
		add(remoteSavePath, 1000)
	}
	for _, h := range hintDirs {
		if dirExists(h) {
			add(h, 900)
		}
	}

	remoteSegs := splitPosixSegments(remoteSavePath)
	lastSeg := ""
	last2Seg := ""
	if len(remoteSegs) >= 1 {
		lastSeg = strings.ToLower(remoteSegs[len(remoteSegs)-1])
	}
	if len(remoteSegs) >= 2 {
		last2Seg = strings.ToLower(remoteSegs[len(remoteSegs)-2] + "/" + remoteSegs[len(remoteSegs)-1])
	}

	for _, root := range dedupeCleanDirs(mountRoots) {
		if !dirExists(root) {
			continue
		}
		add(root, 400+tailAffinityBonus(root, lastSeg, last2Seg))
		rootClean := filepath.Clean(root)
		visited := 0
		_ = filepath.WalkDir(rootClean, func(p string, d os.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			if p == rootClean {
				return nil
			}
			if shouldSkipScanDirName(d.Name()) {
				return filepath.SkipDir
			}
			depth := relDepth(rootClean, p)
			if depth > maxDepth {
				return filepath.SkipDir
			}
			visited++
			if visited > 1500 {
				return filepath.SkipAll
			}
			bonus := tailAffinityBonus(p, lastSeg, last2Seg)
			if bonus > 0 {
				add(p, 500+bonus-depth*10)
			} else if depth <= 2 {
				add(p, 250-depth*40)
			}
			return nil
		})
	}

	list := make([]scoredDir, 0, len(scores))
	for p, sc := range scores {
		list = append(list, scoredDir{path: p, score: sc})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].score != list[j].score {
			return list[i].score > list[j].score
		}
		return len(list[i].path) < len(list[j].path)
	})

	for _, item := range list {
		if len(writable) >= maxDirs {
			break
		}
		if isDirWritable(item.path) {
			writable = append(writable, item.path)
		} else {
			readOnlyCount++
		}
	}
	return writable, readOnlyCount
}

func buildFallbackCandidates(remoteSavePath string, mountRoots, hintDirs []string, maxDepth int) []DownloaderPathCandidate {
	type item struct {
		path   string
		reason string
		score  int
	}
	seen := map[string]item{}
	add := func(p, reason string, score int) {
		c := filepath.Clean(strings.TrimSpace(p))
		if c == "" || c == "." || c == "/" || !dirExists(c) {
			return
		}
		if prev, ok := seen[c]; !ok || score > prev.score {
			seen[c] = item{path: c, reason: reason, score: score}
		}
	}

	remoteSegs := splitPosixSegments(remoteSavePath)
	lastSeg := ""
	last2Seg := ""
	if len(remoteSegs) >= 1 {
		lastSeg = strings.ToLower(remoteSegs[len(remoteSegs)-1])
	}
	if len(remoteSegs) >= 2 {
		last2Seg = strings.ToLower(remoteSegs[len(remoteSegs)-2] + "/" + remoteSegs[len(remoteSegs)-1])
	}

	if dirExists(remoteSavePath) {
		add(remoteSavePath, "与下载器路径同名目录", 900)
	}
	for _, h := range hintDirs {
		add(h, "当前配置路径", 850)
	}
	for _, root := range dedupeCleanDirs(mountRoots) {
		if !dirExists(root) {
			continue
		}
		add(root, "外部挂载卷根目录", 400+tailAffinityBonus(root, lastSeg, last2Seg))
		rootClean := filepath.Clean(root)
		visited := 0
		_ = filepath.WalkDir(rootClean, func(p string, d os.DirEntry, err error) error {
			if err != nil || !d.IsDir() || p == rootClean {
				return nil
			}
			if shouldSkipScanDirName(d.Name()) {
				return filepath.SkipDir
			}
			depth := relDepth(rootClean, p)
			if depth > maxDepth {
				return filepath.SkipDir
			}
			visited++
			if visited > 1000 {
				return filepath.SkipAll
			}
			if bonus := tailAffinityBonus(p, lastSeg, last2Seg); bonus > 0 {
				add(p, "目录尾段与下载器保存路径匹配", 600+bonus-depth*10)
			} else if depth == 1 {
				add(p, "外部挂载卷子目录", 260)
			}
			return nil
		})
	}

	items := make([]item, 0, len(seen))
	for _, it := range seen {
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].score != items[j].score {
			return items[i].score > items[j].score
		}
		return items[i].path < items[j].path
	})
	if len(items) > 10 {
		items = items[:10]
	}
	out := make([]DownloaderPathCandidate, 0, len(items))
	for _, it := range items {
		out = append(out, DownloaderPathCandidate{LocalPath: it.path, Reason: it.reason})
	}
	return out
}

// DerivePrefixPair folds a concrete (taskRemoteSavePath -> taskLocalSaveDir) pair into a clean
// reusable (remotePrefix -> localPrefix) mapping, preferring alignment to defaultRemoteSavePath
// when taskRemoteSavePath sits inside it, and never collapsing remotePrefix to "/".
func DerivePrefixPair(taskRemoteSavePath, taskLocalSaveDir, defaultRemoteSavePath string) (remotePrefix, localPrefix string) {
	tr := cleanPosixDir(taskRemoteSavePath)
	tl := cleanPosixDir(filepath.ToSlash(filepath.Clean(taskLocalSaveDir)))
	if tr == "" || tl == "" {
		return tr, tl
	}

	dr := cleanPosixDir(defaultRemoteSavePath)
	if dr != "" && dr != "/" {
		if tr == dr {
			return dr, filepath.FromSlash(tl)
		}
		if strings.HasPrefix(tr, dr+"/") {
			rel := strings.TrimPrefix(tr, dr+"/")
			if strings.HasSuffix(tl, "/"+rel) {
				stripped := strings.TrimSuffix(tl, "/"+rel)
				if stripped != "" {
					return dr, filepath.FromSlash(stripped)
				}
			}
		}
	}

	// Strip matching trailing segments while preserving at least 1 segment on remotePrefix.
	rSegs := splitPosixSegments(tr)
	lSegs := splitPosixSegments(tl)
	for len(rSegs) > 1 && len(lSegs) > 1 && rSegs[len(rSegs)-1] == lSegs[len(lSegs)-1] {
		rSegs = rSegs[:len(rSegs)-1]
		lSegs = lSegs[:len(lSegs)-1]
	}
	return "/" + strings.Join(rSegs, "/"), filepath.FromSlash("/" + strings.Join(lSegs, "/"))
}

func mapTargetRemoteUsingSample(targetRemote, sampleRemote, sampleLocal string) string {
	tr := cleanPosixDir(targetRemote)
	sr := cleanPosixDir(sampleRemote)
	sl := cleanPosixDir(filepath.ToSlash(filepath.Clean(sampleLocal)))
	if tr == "" || sr == "" || sl == "" {
		return ""
	}
	if tr == sr {
		return filepath.FromSlash(sl)
	}
	if strings.HasPrefix(sr, tr+"/") {
		rel := strings.TrimPrefix(sr, tr+"/")
		if strings.HasSuffix(sl, "/"+rel) {
			stripped := strings.TrimSuffix(sl, "/"+rel)
			if stripped != "" {
				return filepath.FromSlash(stripped)
			}
		}
	}
	if strings.HasPrefix(tr, sr+"/") {
		rel := strings.TrimPrefix(tr, sr+"/")
		return filepath.Join(filepath.FromSlash(sl), filepath.FromSlash(rel))
	}

	// Find longest common non-root ancestor between targetRemote and sampleRemote.
	tSegs := splitPosixSegments(tr)
	sSegs := splitPosixSegments(sr)
	common := 0
	for common < len(tSegs) && common < len(sSegs) && tSegs[common] == sSegs[common] {
		common++
	}
	if common > 0 {
		sampleSuffix := strings.Join(sSegs[common:], "/")
		targetSuffix := strings.Join(tSegs[common:], "/")
		if sampleSuffix != "" && strings.HasSuffix(sl, "/"+sampleSuffix) {
			ancLocal := strings.TrimSuffix(sl, "/"+sampleSuffix)
			if ancLocal != "" {
				return filepath.Join(filepath.FromSlash(ancLocal), filepath.FromSlash(targetSuffix))
			}
		}
	}
	return ""
}

func buildFingerprintSearchRoots(mountRoots, hintDirs []string, remoteSavePath string) []string {
	all := make([]string, 0, len(mountRoots)+len(hintDirs)+1)
	if dirExists(remoteSavePath) {
		all = append(all, remoteSavePath)
	}
	all = append(all, hintDirs...)
	all = append(all, mountRoots...)
	return dedupeCleanDirs(all)
}

func savePathAffinity(taskSavePath, targetSavePath string) int {
	if taskSavePath == targetSavePath {
		return 3
	}
	if strings.HasPrefix(taskSavePath, targetSavePath+"/") {
		return 2
	}
	if strings.HasPrefix(targetSavePath, taskSavePath+"/") {
		return 1
	}
	return 0
}

func tailAffinityBonus(p, lastSeg, last2Seg string) int {
	sl := strings.ToLower(filepath.ToSlash(filepath.Clean(p)))
	if last2Seg != "" && (strings.HasSuffix(sl, "/"+last2Seg) || sl == last2Seg) {
		return 300
	}
	if lastSeg != "" && strings.EqualFold(filepath.Base(p), lastSeg) {
		return 180
	}
	return 0
}

func shouldSkipScanDirName(name string) bool {
	if name == "" || strings.HasPrefix(name, ".") {
		return true
	}
	switch strings.ToLower(name) {
	case "@eadir", "#recycle", "lost+found", "$recycle.bin", "system volume information":
		return true
	}
	return false
}

func cleanPosixDir(p string) string {
	s := strings.TrimSpace(strings.ReplaceAll(p, "\\", "/"))
	if s == "" {
		return ""
	}
	cleaned := path.Clean(s)
	if cleaned == "." {
		return ""
	}
	if cleaned != "/" {
		cleaned = strings.TrimRight(cleaned, "/")
	}
	return cleaned
}

func splitPosixSegments(p string) []string {
	c := strings.Trim(cleanPosixDir(p), "/")
	if c == "" {
		return nil
	}
	return strings.Split(c, "/")
}

func relDepth(root, target string) int {
	rel, err := filepath.Rel(root, target)
	if err != nil || rel == "." {
		return 0
	}
	return strings.Count(filepath.ToSlash(rel), "/") + 1
}

func dirExists(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

func isDirWritable(dir string) bool {
	if !dirExists(dir) {
		return false
	}
	f, err := os.CreateTemp(dir, ".hexgate-rw-check-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func dedupeCleanDirs(dirs []string) []string {
	seen := make(map[string]bool, len(dirs))
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		c := filepath.Clean(strings.TrimSpace(d))
		if c == "" || c == "." || seen[c] {
			continue
		}
		seen[c] = true
		out = append(out, c)
	}
	return out
}
