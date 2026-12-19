package subscription

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type syncPartDelivery struct {
	*fakeUpgradeDelivery
}

func (s *syncPartDelivery) TransferShare(ctx context.Context, req ShareTransferRequest) (*ShareTransferOutcome, error) {
	out, err := s.fakeDeliveryBackend.TransferShare(ctx, req)
	if err == nil && out != nil {
		out.PipelineJobID = 0
	}
	return out, err
}

func newVarietyTestMeta(tmdbID int, title, origTitle string, seasonNum int) *fakeMetaProvider {
	return &fakeMetaProvider{
		details: map[int]*organizer.TMDBSubscriptionDetails{
			tmdbID: {
				Kind:             "tv",
				TMDBID:           tmdbID,
				Title:            title,
				OriginalTitle:    origTitle,
				Aliases:          []string{origTitle},
				Year:             2024,
				OriginalLanguage: "zh",
				Status:           "Ended",
				ReleaseDate:      "2024-02-14",
				Seasons: []organizer.TMDBSubscriptionSeason{
					{
						SeasonNumber: seasonNum,
						Name:         "第9季",
						AirDate:      "2024-02-14",
						EpisodeCount: 1,
						Episodes: []organizer.TMDBSubscriptionEpisode{
							{Number: 1, Name: "第1期 沉默的三面羊", AirDate: "2024-02-14"},
						},
					},
				},
			},
		},
	}
}

func TestPartFollowupSequentialRSSAndNoDuplicateSamePart(t *testing.T) {
	meta := newVarietyTestMeta(66001, "大侦探", "Who is the Murderer", 9)
	svc, _ := newTestService(t, meta)
	attachTestStorageCfg(svc)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	baseDel := &fakeDeliveryBackend{provider: "115"}
	upDel := &fakeUpgradeDelivery{fakeDeliveryBackend: baseDel}
	svc.SetDeliveryBackend(&syncPartDelivery{fakeUpgradeDelivery: upDel})

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          66001,
		Seasons:         []int{9},
		SelectionMode:   "smart",
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_share"},
		UpgradeEnabled:  false, // 即使未开启洗版，同集多 Part 追更也必须默认生效
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// 1. RSS 推来 Part1 -> 正常派发并进入 fulfilled + FulfilledParts=[1]，且保持 RSS 保活窗口与 active 状态
	sum1, err := svc.IngestSourceItems(context.Background(), "src-pt", []vfsplugin.SourceItem{{
		ExternalID:  "p1-ubweb",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Who.is.the.Murderer.S09E01.Part1.2160p.WEB-DL.H265.DDP-UBWEB",
		Subtitle:    "大侦探 第九季 第1期上 | 芒果TV 4K",
		DownloadURL: "https://115cdn.com/s/p1",
		TMDBID:      66001,
	}}, true)
	if err != nil {
		t.Fatalf("ingest part1: %v", err)
	}
	if sum1.Dispatched != 1 {
		t.Fatalf("part1 dispatched = %d, want 1", sum1.Dispatched)
	}
	det1, _ := svc.GetSubscriptionDetail(detail.ID)
	w1 := det1.WantedItems[0]
	if w1.Status != database.WantedStatusFulfilled {
		t.Fatalf("after part1 status = %q, want fulfilled", w1.Status)
	}
	if w1.SelectionState == nil || !reflect.DeepEqual(w1.SelectionState.FulfilledParts, []int{1}) {
		t.Fatalf("after part1 FulfilledParts = %+v, want [1]", w1.SelectionState)
	}
	if w1.SelectionState.PartWindowUntil == nil || !w1.SelectionState.PartWindowUntil.After(now) {
		t.Fatalf("expected active PartWindowUntil after part1, got %+v", w1.SelectionState)
	}
	if det1.Status != database.SubscriptionStatusActive {
		t.Fatalf("subscription should stay active during part followup window, got %q", det1.Status)
	}
	subRow, _ := svc.store.Subscriptions.GetSubscriptionByID(svc.store.DB, detail.ID)
	if needs, _ := svc.subscriptionNeedsPassiveFeed(subRow, now); !needs {
		t.Fatalf("expected passive RSS to stay awake while waiting for sibling parts")
	}

	// 2. RSS 推来另一个压制组的同分片 Part1 -> 必须跳过不重复抓取
	sumDup, err := svc.IngestSourceItems(context.Background(), "src-pt", []vfsplugin.SourceItem{{
		ExternalID:  "p1-adweb",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Who.is.the.Murderer.S09E01.Part1.2160p.WEB-DL.H265.AAC-ADWeb",
		Subtitle:    "大侦探 第九季 第1期上 | 4K",
		DownloadURL: "https://115cdn.com/s/p1-dup",
		TMDBID:      66001,
	}}, true)
	if err != nil {
		t.Fatalf("ingest duplicate part1: %v", err)
	}
	if sumDup.Dispatched != 0 {
		t.Fatalf("duplicate part1 must NOT dispatch again, got %d", sumDup.Dispatched)
	}

	// 3. 2 小时后 RSS 推来 Part2 -> 自动补抓，FulfilledParts=[1,2]，且绝不删除 Part1
	now = now.Add(2 * time.Hour)
	sum2, err := svc.IngestSourceItems(context.Background(), "src-pt", []vfsplugin.SourceItem{{
		ExternalID:  "p2-ubweb",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Who.is.the.Murderer.S09E01.Part2.2160p.WEB-DL.H265.DDP-UBWEB",
		Subtitle:    "大侦探 第九季 第1期中 | 芒果TV 4K",
		DownloadURL: "https://115cdn.com/s/p2",
		TMDBID:      66001,
	}}, true)
	if err != nil {
		t.Fatalf("ingest part2: %v", err)
	}
	if sum2.Dispatched != 1 {
		t.Fatalf("part2 dispatched = %d, want 1", sum2.Dispatched)
	}
	if len(upDel.queuedDeletions) != 0 {
		t.Fatalf("part followup MUST NEVER enqueue earlier part for deletion, got %+v", upDel.queuedDeletions)
	}
	det2, _ := svc.GetSubscriptionDetail(detail.ID)
	if det2.WantedItems[0].SelectionState == nil || !reflect.DeepEqual(det2.WantedItems[0].SelectionState.FulfilledParts, []int{1, 2}) {
		t.Fatalf("after part2 FulfilledParts = %+v, want [1 2]", det2.WantedItems[0].SelectionState)
	}

	// 4. 再推来 Part3 -> 自动补抓，集齐 [1,2,3] 后关闭保活窗口，订阅完成
	now = now.Add(2 * time.Hour)
	sum3, err := svc.IngestSourceItems(context.Background(), "src-pt", []vfsplugin.SourceItem{{
		ExternalID:  "p3-ubweb",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Who.is.the.Murderer.S09E01.Part3.2160p.WEB-DL.H265.DDP-UBWEB",
		Subtitle:    "大侦探 第九季 第1期下 | 芒果TV 4K",
		DownloadURL: "https://115cdn.com/s/p3",
		TMDBID:      66001,
	}}, true)
	if err != nil {
		t.Fatalf("ingest part3: %v", err)
	}
	if sum3.Dispatched != 1 {
		t.Fatalf("part3 dispatched = %d, want 1", sum3.Dispatched)
	}
	det3, _ := svc.GetSubscriptionDetail(detail.ID)
	sel3 := det3.WantedItems[0].SelectionState
	if sel3 == nil || !reflect.DeepEqual(sel3.FulfilledParts, []int{1, 2, 3}) || sel3.PartWindowUntil != nil {
		t.Fatalf("after part3 state = %+v, want FulfilledParts=[1 2 3] and nil PartWindowUntil", sel3)
	}
	if det3.Status != database.SubscriptionStatusCompleted {
		t.Fatalf("subscription should complete after 3 parts collected on ended show, got %q", det3.Status)
	}
	if len(baseDel.transferReqs) != 3 {
		t.Fatalf("expected 3 total transfers (part1+part2+part3), got %d", len(baseDel.transferReqs))
	}
}

func TestPartFollowupSameRoundChainingPart1AndPart2(t *testing.T) {
	meta := newVarietyTestMeta(66002, "新说唱2024", "The Rap of China", 7)
	svc, _ := newTestService(t, meta)
	attachTestStorageCfg(svc)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	del := &syncPartDelivery{fakeUpgradeDelivery: &fakeUpgradeDelivery{fakeDeliveryBackend: &fakeDeliveryBackend{provider: "115"}}}
	svc.SetDeliveryBackend(del)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          66002,
		Seasons:         []int{7},
		SelectionMode:   "smart",
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_share"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// 同一轮入池同时包含 Part1 和 Part2 -> 同步通道下应在同一轮内连续抓齐两段
	sum, err := svc.IngestSourceItems(context.Background(), "src-pt", []vfsplugin.SourceItem{
		{
			ExternalID:  "rap-p1",
			SourceKind:  "cloud_share",
			Provider:    "115",
			Title:       "The.Rap.of.China.2024.S07E01.Part1.2160p.iQIYI.WEB-DL.H265.DDP-UBWEB",
			Subtitle:    "新说唱2024 第1期上 | 爱奇艺 4K",
			DownloadURL: "https://115cdn.com/s/rap1",
			TMDBID:      66002,
		},
		{
			ExternalID:  "rap-p2",
			SourceKind:  "cloud_share",
			Provider:    "115",
			Title:       "The.Rap.of.China.2024.S07E01.Part2.2160p.iQIYI.WEB-DL.H265.DDP-UBWEB",
			Subtitle:    "新说唱2024 第1期下 | 爱奇艺 4K",
			DownloadURL: "https://115cdn.com/s/rap2",
			TMDBID:      66002,
		},
	}, true)
	if err != nil {
		t.Fatalf("ingest batch: %v", err)
	}
	if sum.Dispatched != 2 {
		t.Fatalf("same-round Part1+Part2 dispatched = %d, want 2", sum.Dispatched)
	}
	det, _ := svc.GetSubscriptionDetail(detail.ID)
	if det.WantedItems[0].SelectionState == nil || !reflect.DeepEqual(det.WantedItems[0].SelectionState.FulfilledParts, []int{1, 2}) {
		t.Fatalf("FulfilledParts = %+v, want [1 2]", det.WantedItems[0].SelectionState)
	}
}

func TestPartFollowupAsyncOrganizingFailureRollbackPreservesPart1(t *testing.T) {
	meta := newVarietyTestMeta(66003, "这！就是街舞", "Street Dance of China", 6)
	svc, _ := newTestService(t, meta)
	attachTestStorageCfg(svc)
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	svc.SetNowFunc(func() time.Time { return now })

	baseDel := &fakeDeliveryBackend{provider: "115"}
	upDel := &fakeUpgradeDelivery{
		fakeDeliveryBackend: baseDel,
		transferJobID:       96601,
		jobStates: map[uint]PipelineJobState{
			96601: {
				Status:         database.MediaPipelineStatusSucceeded,
				UsedOrganizer:  true,
				OrganizedPaths: []string{"/综艺/这！就是街舞/Season 6/这！就是街舞 - S06E01 - part1.mkv"},
			},
			96602: {
				Status:       database.MediaPipelineStatusFailed,
				ErrorMessage: "云整理临时网络错误",
			},
		},
	}
	svc.SetDeliveryBackend(upDel)

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          66003,
		Seasons:         []int{6},
		SelectionMode:   "smart",
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_share"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// 1. Part1 进入异步整理并成功
	if _, err := svc.IngestSourceItems(context.Background(), "src-pt", []vfsplugin.SourceItem{{
		ExternalID:  "sdc-p1",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Street.Dance.of.China.S06E01.Part1.2160p.YOUKU.WEB-DL.H265.AAC-ADWeb",
		Subtitle:    "这！就是街舞 第六季 第1期上",
		DownloadURL: "https://115cdn.com/s/sdc1",
		TMDBID:      66003,
	}}, true); err != nil {
		t.Fatalf("ingest p1: %v", err)
	}
	rep1, err := svc.PollOrganizingWanted(context.Background())
	if err != nil || rep1.Fulfilled < 1 {
		t.Fatalf("poll p1 = %+v, err=%v", rep1, err)
	}
	det1, _ := svc.GetSubscriptionDetail(detail.ID)
	if det1.WantedItems[0].Status != database.WantedStatusFulfilled {
		t.Fatalf("after async p1 status = %q, want fulfilled", det1.WantedItems[0].Status)
	}
	if det1.WantedItems[0].SelectionState == nil || !reflect.DeepEqual(det1.WantedItems[0].SelectionState.FulfilledParts, []int{1}) {
		t.Fatalf("after async p1 FulfilledParts = %+v, want [1]", det1.WantedItems[0].SelectionState)
	}

	// 2. Part2 触发分片追更，但整理流水线 #96602 失败 -> 必须无损回退到 fulfilled 且保留 Part1 记录
	upDel.transferJobID = 96602
	sum2, err := svc.IngestSourceItems(context.Background(), "src-pt", []vfsplugin.SourceItem{{
		ExternalID:  "sdc-p2-bad",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Street.Dance.of.China.S06E01.Part2.2160p.YOUKU.WEB-DL.H265.AAC-ADWeb",
		Subtitle:    "这！就是街舞 第六季 第1期下",
		DownloadURL: "https://115cdn.com/s/sdc2-bad",
		TMDBID:      66003,
	}}, true)
	if err != nil || sum2.Dispatched != 1 {
		t.Fatalf("ingest p2-bad sum=%+v err=%v", sum2, err)
	}
	rep2, err := svc.PollOrganizingWanted(context.Background())
	if err != nil || rep2.Reverted < 1 {
		t.Fatalf("poll p2-bad = %+v, err=%v", rep2, err)
	}
	det2, _ := svc.GetSubscriptionDetail(detail.ID)
	w2 := det2.WantedItems[0]
	if w2.Status != database.WantedStatusFulfilled {
		t.Fatalf("failed part2 must revert to fulfilled (preserving part1), got %q", w2.Status)
	}
	if w2.SelectionState == nil || !reflect.DeepEqual(w2.SelectionState.FulfilledParts, []int{1}) || w2.SelectionState.PartFollowupPending {
		t.Fatalf("reverted state unexpected: %+v", w2.SelectionState)
	}
	if len(upDel.queuedDeletions) != 0 {
		t.Fatalf("part1 must never be deleted on part2 failure")
	}
}

func TestPartFollowupFullEpisodeDoesNotGrabLatePart(t *testing.T) {
	meta := newVarietyTestMeta(66004, "花儿与少年", "Divas Hit the Road", 5)
	svc, _ := newTestService(t, meta)
	attachTestStorageCfg(svc)
	svc.SetDeliveryBackend(&syncPartDelivery{fakeUpgradeDelivery: &fakeUpgradeDelivery{fakeDeliveryBackend: &fakeDeliveryBackend{provider: "115"}}})

	detail, _, err := svc.CreateSubscription(context.Background(), CreateSubscriptionRequest{
		Kind:            "tv",
		TMDBID:          66004,
		Seasons:         []int{5},
		SelectionMode:   "smart",
		TargetStorageID: "115-main",
		DeliveryOrder:   []string{"cloud_share"},
	})
	if err != nil {
		t.Fatalf("create sub: %v", err)
	}

	// 1. 先收到完整不分段正片 S05E01 -> FulfilledParts 应为空
	sumFull, err := svc.IngestSourceItems(context.Background(), "src-pt", []vfsplugin.SourceItem{{
		ExternalID:  "full-e01",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Divas.Hit.the.Road.S05E01.2160p.MGTV.WEB-DL.H265.AAC-ADWeb",
		Subtitle:    "花儿与少年·丝路季 第1期 | 芒果TV 4K",
		DownloadURL: "https://115cdn.com/s/full1",
		TMDBID:      66004,
	}}, true)
	if err != nil || sumFull.Dispatched != 1 {
		t.Fatalf("full e01 dispatch failed: sum=%+v err=%v", sumFull, err)
	}
	det, _ := svc.GetSubscriptionDetail(detail.ID)
	if det.WantedItems[0].SelectionState != nil && len(det.WantedItems[0].SelectionState.FulfilledParts) > 0 {
		t.Fatalf("full episode should not record FulfilledParts: %+v", det.WantedItems[0].SelectionState)
	}

	// 2. 后续再推来 S05E01.Part2 -> 不应重复抓取
	sumPart, err := svc.IngestSourceItems(context.Background(), "src-pt", []vfsplugin.SourceItem{{
		ExternalID:  "late-p2",
		SourceKind:  "cloud_share",
		Provider:    "115",
		Title:       "Divas.Hit.the.Road.S05E01.Part2.2160p.MGTV.WEB-DL.H265.AAC-ADWeb",
		Subtitle:    "花儿与少年·丝路季 第1期下 | 芒果TV 4K",
		DownloadURL: "https://115cdn.com/s/late2",
		TMDBID:      66004,
	}}, true)
	if err != nil {
		t.Fatalf("ingest late part2: %v", err)
	}
	if sumPart.Dispatched != 0 {
		t.Fatalf("late Part2 must NOT be grabbed after full episode is fulfilled, got %d", sumPart.Dispatched)
	}
}
