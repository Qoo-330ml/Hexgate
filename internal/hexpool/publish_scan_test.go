package hexpool

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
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
