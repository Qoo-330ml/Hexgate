package hexpool

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexpoolserver"
	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

func TestInferVideoMetaFromPath(t *testing.T) {
	tv := inferVideoMetaFromPath("/video/每日更新/此刻的生活/Season 01/此刻的生活.S01E09.2026.2160p.WEB-DL.HEVC.mkv", "此刻的生活.S01E09.2026.2160p.WEB-DL.HEVC.mkv")
	if tv.MediaType != "tv" || tv.Season != 1 || tv.Episode != 9 || tv.Year != 2026 || tv.Quality != "2160P" || tv.VideoCodec != "HEVC" {
		t.Fatalf("unexpected tv meta: %+v", tv)
	}
	if tv.Title != "此刻的生活" {
		t.Fatalf("expected title 此刻的生活, got %q", tv.Title)
	}

	mov := inferVideoMetaFromPath("/video/电影/Dune.Part.Two.2024.4K.Remux.H265.mkv", "Dune.Part.Two.2024.4K.Remux.H265.mkv")
	if mov.MediaType != "movie" || mov.Year != 2024 || mov.Quality != "4K" || mov.Source != "REMUX" || mov.VideoCodec != "HEVC" {
		t.Fatalf("unexpected movie meta: %+v", mov)
	}
}

func TestLiveDirScanAndPublishPaths(t *testing.T) {
	gw, err := hexpoolserver.NewServer(hexpoolserver.Options{
		DBPath:     ":memory:",
		AdminToken: "adm",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	cli := NewGatewayClient(ts.URL, "", nil)
	applyResp, err := cli.ApplyNode(context.Background(), hexpoolproto.ApplyNodeRequest{NodeName: "NAS-A"})
	if err != nil {
		t.Fatalf("ApplyNode: %v", err)
	}
	approveReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/hexpool/admin/api/nodes/"+applyResp.NodeID+"/approve", nil)
	approveReq.Header.Set("X-Admin-Token", "adm")
	approveResp, err := http.DefaultClient.Do(approveReq)
	if err != nil || approveResp.StatusCode != http.StatusOK {
		t.Fatalf("approve node failed: err=%v resp=%v", err, approveResp)
	}
	approveResp.Body.Close()

	statusResp, err := cli.CheckApplyStatus(context.Background(), hexpoolproto.ApplyStatusRequest{
		NodeID:      applyResp.NodeID,
		ApplySecret: applyResp.ApplySecret,
	})
	if err != nil || statusResp.NodeToken == "" {
		t.Fatalf("CheckApplyStatus failed: %v %+v", err, statusResp)
	}

	store := openTestHexgateStore(t)

	sha1Bytes := sha1.Sum([]byte("video-content-1"))
	sha1Hex := strings.ToUpper(hex.EncodeToString(sha1Bytes[:]))
	sha2Bytes := sha1.Sum([]byte("video-content-2"))
	sha2Hex := strings.ToUpper(hex.EncodeToString(sha2Bytes[:]))

	drv := newFakeRapidDriver("")
	drv.dirs["/video/每日更新"] = &vfs.File{ID: "cid_root", Name: "每日更新", IsDirFlag: 1}
	drv.dirs["/video/每日更新/孤单电影.2025.1080p.mkv"] = &vfs.File{
		ID: "f_single", Name: "孤单电影.2025.1080p.mkv", Size: 2048, PickCode: "pc_single", Sha1: sha2Hex,
	}
	drv.children["cid_root"] = []vfs.File{
		{ID: "cid_sub", Name: "好剧", IsDirFlag: 1},
		{ID: "f_nfo", Name: "readme.txt", Size: 100, PickCode: "pc_txt", Sha1: sha1Hex},
	}
	drv.children["cid_sub"] = []vfs.File{
		{ID: "f_ep1", Name: "好剧.S01E01.2026.2160p.WEB-DL.HEVC.mkv", Size: 4096, PickCode: "pc_ep1", Sha1: sha1Hex},
	}

	cfg := &gcfg.Config{
		HexPool: gcfg.HexPoolConfig{
			Enabled:       true,
			PoolURL:       ts.URL,
			NodeID:        applyResp.NodeID,
			NodeToken:     statusResp.NodeToken,
			PublishDriver: "Qoo 微信小程序",
			PublishMode:   "dirs",
			PublishDirs:   []string{"video/每日更新"},
			AssistEnabled: true,
		},
	}

	mgr := NewManager(ManagerOptions{
		Store:        store,
		ConfigLoader: func() *gcfg.Config { return cfg },
		DriverProvider: func(name string) (RapidDriver, string, error) {
			return drv, "Qoo 微信小程序", nil
		},
	})

	// 1. Live recursive dir scan in dirs mode uses BackgroundPriority, ignores readme.txt, uploads S01E01 video
	sum, err := mgr.SyncPublished(context.Background())
	if err != nil {
		t.Fatalf("SyncPublished dirs mode: %v", err)
	}
	if sum.Scanned != 1 || sum.Upserted != 1 {
		t.Fatalf("expected 1 video scanned & upserted, got %+v", sum)
	}
	if !drv.bgPrioritySeen {
		t.Fatalf("expected dir scan to run with BackgroundPriority")
	}

	items, total, err := store.HexPool.ListPublished(store.DB, "", false, 1, 10)
	if err != nil || total != 1 || len(items) != 1 {
		t.Fatalf("ListPublished: err=%v total=%d", err, total)
	}
	if items[0].PickCode != "pc_ep1" || items[0].Season != 1 || items[0].Episode != 1 || items[0].Quality != "2160P" {
		t.Fatalf("unexpected local allowlist entry: %+v", items[0])
	}

	// 2. Direct single-file PublishPaths (from FileManager button)
	sum2, err := mgr.PublishPaths(context.Background(), "Qoo 微信小程序", []string{"/video/每日更新/孤单电影.2025.1080p.mkv"})
	if err != nil {
		t.Fatalf("PublishPaths single file: %v", err)
	}
	if sum2.Scanned != 1 || sum2.LocalEnabled != 2 || sum2.Upserted != 2 {
		t.Fatalf("unexpected PublishPaths summary: %+v", sum2)
	}

	gwCli := NewGatewayClient(ts.URL, statusResp.NodeToken, nil)
	resList, err := gwCli.BrowseResources(context.Background(), BrowseQuery{Page: 1, PageSize: 20})
	if err != nil || resList.Total != 2 {
		t.Fatalf("gateway BrowseResources: err=%v total=%d", err, resList.Total)
	}
}

func TestDirSyncReconcileMoveDeleteAndManualProtection(t *testing.T) {
	gw, err := hexpoolserver.NewServer(hexpoolserver.Options{
		DBPath:     ":memory:",
		AdminToken: "adm",
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	defer gw.Close()
	ts := httptest.NewServer(gw.Handler())
	defer ts.Close()

	cli := NewGatewayClient(ts.URL, "", nil)
	applyResp, err := cli.ApplyNode(context.Background(), hexpoolproto.ApplyNodeRequest{NodeName: "NAS-Reconcile"})
	if err != nil {
		t.Fatalf("ApplyNode: %v", err)
	}
	approveReq, _ := http.NewRequest(http.MethodPost, ts.URL+"/hexpool/admin/api/nodes/"+applyResp.NodeID+"/approve", nil)
	approveReq.Header.Set("X-Admin-Token", "adm")
	approveResp, err := http.DefaultClient.Do(approveReq)
	if err != nil || approveResp.StatusCode != http.StatusOK {
		t.Fatalf("approve failed: %v", err)
	}
	approveResp.Body.Close()

	statusResp, err := cli.CheckApplyStatus(context.Background(), hexpoolproto.ApplyStatusRequest{
		NodeID:      applyResp.NodeID,
		ApplySecret: applyResp.ApplySecret,
	})
	if err != nil || statusResp.NodeToken == "" {
		t.Fatalf("CheckApplyStatus failed: %v", err)
	}

	store := openTestHexgateStore(t)

	// Use deterministic valid 40-hex SHA1 sums
	h1 := sha1.Sum([]byte("file-keep-moved"))
	shaKeep := strings.ToUpper(hex.EncodeToString(h1[:]))
	h2 := sha1.Sum([]byte("file-will-delete"))
	shaDelete := strings.ToUpper(hex.EncodeToString(h2[:]))
	h3 := sha1.Sum([]byte("file-manual-pin"))
	shaManual := strings.ToUpper(hex.EncodeToString(h3[:]))

	drv := newFakeRapidDriver("")
	drv.dirs["/video/共享"] = &vfs.File{ID: "cid_share", Name: "共享", IsDirFlag: 1}
	drv.dirs["/video/手动单选/Pinned.2025.1080p.mkv"] = &vfs.File{
		ID: "f_manual", Name: "Pinned.2025.1080p.mkv", Size: 3000, PickCode: "pc_manual", Sha1: shaManual,
	}
	drv.children["cid_share"] = []vfs.File{
		{ID: "f_keep", Name: "OldName.2024.1080p.mkv", Size: 4000, PickCode: "pc_keep", Sha1: shaKeep},
		{ID: "f_del", Name: "ToDelete.2024.1080p.mkv", Size: 5000, PickCode: "pc_del", Sha1: shaDelete},
	}

	cfg := &gcfg.Config{
		HexPool: gcfg.HexPoolConfig{
			Enabled:             true,
			PoolURL:             ts.URL,
			NodeID:              applyResp.NodeID,
			NodeToken:           statusResp.NodeToken,
			PublishDriver:       "Qoo 微信小程序",
			PublishMode:         "dirs",
			PublishDirs:         []string{"/video/共享"},
			AutoSyncIntervalMin: 360,
			AssistEnabled:       true,
		},
	}
	if cfg.HexPool.EffectiveAutoSyncIntervalMin() != 360 {
		t.Fatalf("expected effective interval 360")
	}

	mgr := NewManager(ManagerOptions{
		Store:        store,
		ConfigLoader: func() *gcfg.Config { return cfg },
		DriverProvider: func(name string) (RapidDriver, string, error) {
			return drv, "Qoo 微信小程序", nil
		},
	})

	// Initial dirs sync -> 2 files published with origin="dirs"
	sum1, err := mgr.SyncPublished(context.Background())
	if err != nil {
		t.Fatalf("initial SyncPublished: %v", err)
	}
	if sum1.Scanned != 2 || sum1.Pruned != 0 || sum1.Upserted != 2 {
		t.Fatalf("unexpected sum1: %+v", sum1)
	}

	// Manually publish a pinned file outside /video/共享
	sumMan, err := mgr.PublishPaths(context.Background(), "Qoo 微信小程序", []string{"/video/手动单选/Pinned.2025.1080p.mkv"})
	if err != nil || sumMan.LocalEnabled != 3 {
		t.Fatalf("PublishPaths manual: err=%v sum=%+v", err, sumMan)
	}

	// Simulate: f_keep moved into subfolder & renamed (same pick_code + sha1); f_del deleted from 115!
	drv.children["cid_share"] = []vfs.File{
		{ID: "cid_moved", Name: "子目录", IsDirFlag: 1},
	}
	drv.children["cid_moved"] = []vfs.File{
		{ID: "f_keep", Name: "NewName.2024.2160p.mkv", Size: 4000, PickCode: "pc_keep", Sha1: shaKeep},
	}

	// Rescan -> should update f_keep's path/name, prune f_del locally & on gateway, and KEEP manual pin!
	sum2, err := mgr.SyncPublished(context.Background())
	if err != nil {
		t.Fatalf("reconcile SyncPublished: %v", err)
	}
	if sum2.Scanned != 1 || sum2.Pruned != 1 || sum2.RemovedFromGateway != 1 || sum2.LocalEnabled != 2 {
		t.Fatalf("unexpected reconcile sum2: %+v", sum2)
	}

	// Verify local allowlist state
	if ok, err := store.HexPool.HasEnabledSHA1(store.DB, shaKeep); err != nil || !ok {
		t.Fatalf("expected moved file to remain enabled, ok=%v err=%v", ok, err)
	}
	if ok, err := store.HexPool.HasEnabledSHA1(store.DB, shaDelete); err != nil || ok {
		t.Fatalf("expected deleted file to be disabled locally, ok=%v err=%v", ok, err)
	}
	if ok, err := store.HexPool.HasEnabledSHA1(store.DB, shaManual); err != nil || !ok {
		t.Fatalf("expected manually pinned file to survive dirs reconcile, ok=%v err=%v", ok, err)
	}
	movedRec, err := store.HexPool.FindEnabledBySHA1(store.DB, shaKeep)
	if err != nil || movedRec.FileName != "NewName.2024.2160p.mkv" || movedRec.FilePath != "/video/共享/子目录/NewName.2024.2160p.mkv" {
		t.Fatalf("expected moved file metadata refreshed, got %+v err=%v", movedRec, err)
	}

	// Verify gateway index only contains shaKeep and shaManual (orphan shaDelete removed!)
	gwCli := NewGatewayClient(ts.URL, statusResp.NodeToken, nil)
	resList, err := gwCli.BrowseResources(context.Background(), BrowseQuery{Page: 1, PageSize: 20})
	if err != nil || resList.Total != 2 {
		t.Fatalf("expected 2 resources remaining on gateway after reconcile, got err=%v total=%d", err, resList.Total)
	}
	for _, item := range resList.Items {
		if item.SHA1 == shaDelete {
			t.Fatalf("deleted sha1 %s should have been pruned from gateway index", shaDelete)
		}
	}

	// Verify status snapshot reflects last sync summary & auto-sync config
	st := mgr.Status()
	if st.AutoSyncIntervalMin != 360 || st.LastSyncAt == nil || st.LastSyncSummary == nil || st.LastSyncSummary.Pruned != 1 {
		t.Fatalf("unexpected status snapshot after sync: %+v", st)
	}
}

type flatCapableFakeDriver struct {
	*fakeRapidDriver
	flatFiles     []vfs.File
	flatTruncated bool
	flatErr       error
	flatCalls     int
	listCalls     int
	flatBgSeen    bool
	flatExtsSeen  []string
}

func (f *flatCapableFakeDriver) ListFiles(ctx context.Context, cid string) ([]vfs.File, error) {
	f.listCalls++
	return f.fakeRapidDriver.ListFiles(ctx, cid)
}

func (f *flatCapableFakeDriver) ListFlatFilesWithPaths(ctx context.Context, dirID, rootPath string, maxFiles int, extensions []string) ([]vfs.File, bool, error) {
	f.flatCalls++
	if vfs.IsBackgroundPriority(ctx) {
		f.flatBgSeen = true
	}
	f.flatExtsSeen = append([]string(nil), extensions...)
	if f.flatErr != nil {
		return nil, false, f.flatErr
	}
	return f.flatFiles, f.flatTruncated, nil
}

func TestFlatDirScanFastPathAndBFSHallback(t *testing.T) {
	store := openTestHexgateStore(t)

	h1 := sha1.Sum([]byte("flat-ep1"))
	sha1Hex := strings.ToUpper(hex.EncodeToString(h1[:]))
	h2 := sha1.Sum([]byte("bfs-fallback-ep2"))
	sha2Hex := strings.ToUpper(hex.EncodeToString(h2[:]))

	baseDrv := newFakeRapidDriver("")
	baseDrv.dirs["/video/剧集"] = &vfs.File{ID: "cid_tv", Name: "剧集", IsDirFlag: 1}
	baseDrv.children["cid_tv"] = []vfs.File{
		{ID: "cid_sub", Name: "大明王朝 (2007)", IsDirFlag: 1},
	}
	baseDrv.children["cid_sub"] = []vfs.File{
		{ID: "f_bfs", Name: "大明王朝.S01E02.1080p.mkv", Size: 8192, PickCode: "pc_bfs", Sha1: sha2Hex},
	}

	drv := &flatCapableFakeDriver{
		fakeRapidDriver: baseDrv,
		flatFiles: []vfs.File{
			{
				ID:       "f_flat",
				CID:      "cid_s1",
				Name:     "S01E01.2160p.WEB-DL.HEVC.mkv",
				Path:     "video/剧集/此刻的生活 (2026)/Season 01/S01E01.2160p.WEB-DL.HEVC.mkv",
				Size:     4096,
				PickCode: "pc_flat",
				Sha1:     sha1Hex,
			},
		},
	}

	cfg := &gcfg.Config{
		HexPool: gcfg.HexPoolConfig{
			Enabled:       false, // local allowlist sync without gateway
			PublishDriver: "Qoo 微信小程序",
			PublishMode:   "dirs",
			PublishDirs:   []string{"/video/剧集"},
		},
	}
	mgr := NewManager(ManagerOptions{
		Store:        store,
		ConfigLoader: func() *gcfg.Config { return cfg },
		DriverProvider: func(name string) (RapidDriver, string, error) {
			return drv, "Qoo 微信小程序", nil
		},
	})

	// 1. Flat scan fast path: 0 per-directory ListFiles calls, reconstructs TV title/year/season from folder path
	sum1, err := mgr.SyncPublished(context.Background())
	if err != nil {
		t.Fatalf("SyncPublished flat path: %v", err)
	}
	if sum1.Scanned != 1 || drv.flatCalls != 1 || drv.listCalls != 0 {
		t.Fatalf("expected 1 flat call and 0 ListFiles calls, got sum=%+v flat=%d list=%d", sum1, drv.flatCalls, drv.listCalls)
	}
	if !drv.flatBgSeen || len(drv.flatExtsSeen) == 0 {
		t.Fatalf("expected BackgroundPriority and video extensions passed to flat scanner")
	}
	rec, err := store.HexPool.FindEnabledBySHA1(store.DB, sha1Hex)
	if err != nil {
		t.Fatalf("FindEnabledBySHA1: %v", err)
	}
	if rec.MediaType != "tv" || rec.TMDBTitle != "此刻的生活" || rec.TMDBYear != 2026 || rec.Season != 1 || rec.Episode != 1 {
		t.Fatalf("unexpected inferred metadata from flat path: %+v", rec)
	}
	if rec.FilePath != "/video/剧集/此刻的生活 (2026)/Season 01/S01E01.2160p.WEB-DL.HEVC.mkv" {
		t.Fatalf("unexpected normalized FilePath: %q", rec.FilePath)
	}

	// 2. When flat scan returns an error, fail fast instead of falling back to per-directory BFS ListFiles.
	drv.flatErr = fmt.Errorf("downfolders temporarily unavailable")
	if _, err := mgr.SyncPublished(context.Background()); err == nil {
		t.Fatalf("expected SyncPublished to return flat scan error without BFS fallback")
	}
	if drv.listCalls != 0 {
		t.Fatalf("expected 0 BFS ListFiles calls when flat scan fails, got listCalls=%d", drv.listCalls)
	}
	if ok, err := store.HexPool.HasEnabledSHA1(store.DB, sha2Hex); err != nil || ok {
		t.Fatalf("expected BFS fallback video NOT to be published, ok=%v err=%v", ok, err)
	}
}
