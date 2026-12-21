package subscription

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

type fakeOfflineCompleteDelivery struct {
	fakeUpgradeAuditBackend
}

func (f *fakeOfflineCompleteDelivery) CheckCloudOffline(_ context.Context, _, taskID, _ string) (CloudOfflineStatus, error) {
	return CloudOfflineStatus{State: "completed", Message: taskID}, nil
}

func TestCompactFailureReason_Strips115EchoedURLAndHTML(t *testing.T) {
	longED2K := strings.Repeat(`ed2k://|file|石纪元.Dr.Stone.2019.S01E01.mkv|1117657599|50F8F536571EEB7D6DBA38B68B68B2F6|/\n`, 30)
	raw := `offline download add: {"state":false,"error_msg":"任务已存在，请勿输入重复的链接地址","errno":0,"errtype":"war","errcode":10008,"info_hash":"8dd8de","url":"` + longED2K + `"}: offline task existed`

	got := compactFailureReason(raw)
	if strings.Contains(got, "ed2k://") || strings.Contains(got, `"state"`) {
		t.Fatalf("expected raw JSON and ed2k links stripped, got %q", got)
	}
	if !strings.Contains(got, "任务已存在，请勿输入重复的链接地址") || !strings.Contains(got, "10008") {
		t.Fatalf("expected readable Chinese error and errcode preserved, got %q", got)
	}

	htmlRaw := `hexpool receive failed (INTERNAL_ERROR): gateway returned 504: <!DOCTYPE html><html><head><title>504</title></head><body>timeout</body></html>`
	htmlGot := compactFailureReason(htmlRaw)
	if strings.Contains(htmlGot, "<html") || !strings.Contains(htmlGot, "504") {
		t.Fatalf("expected HTML stripped while keeping status prefix, got %q", htmlGot)
	}
}

func TestPollCloudOfflineAttempts_AggregatesCompletedActivityPerSubscription(t *testing.T) {
	svc, store := newIsolatedTestService(t, nil)
	svc.delivery = &fakeOfflineCompleteDelivery{}

	media := &database.MediaItem{TMDBID: 86039, Kind: "tv", Title: "石纪元", Year: 2019}
	if err := store.DB.Create(media).Error; err != nil {
		t.Fatalf("create media: %v", err)
	}
	sub := &database.Subscription{MediaItemID: media.ID, Status: database.SubscriptionStatusActive}
	if err := store.Subscriptions.SaveSubscription(store.DB, sub); err != nil {
		t.Fatalf("save sub: %v", err)
	}

	for ep := 1; ep <= 5; ep++ {
		w := database.SubscriptionWantedItem{
			SubscriptionID: sub.ID,
			MediaItemID:    media.ID,
			Kind:           "episode",
			SeasonNumber:   1,
			EpisodeNumber:  ep,
			InScope:        true,
			Status:         database.WantedStatusDownloading,
		}
		if err := store.DB.Create(&w).Error; err != nil {
			t.Fatalf("create wanted %d: %v", ep, err)
		}
		att := &database.SubscriptionAttempt{
			SubscriptionID:       sub.ID,
			CandidateFingerprint: fmt.Sprintf("fp-ep-%d", ep),
			UnitsJSON:            fmt.Sprintf("[%d]", w.ID),
			DeliveryMethod:       "cloud_offline",
			TargetStorageID:      "Qoo",
			OfflineTaskID:        fmt.Sprintf("task-%d", ep),
			RemotePath:           fmt.Sprintf("ed2k://|file|Stone.S01E%02d.mkv|12345|HASH%02d|/", ep, ep),
			Status:               database.AttemptStatusActive,
		}
		if err := store.Subscriptions.CreateAttempt(store.DB, att); err != nil {
			t.Fatalf("create attempt %d: %v", ep, err)
		}
	}

	completed, timedOut, err := svc.PollCloudOfflineAttempts(context.Background())
	if err != nil {
		t.Fatalf("PollCloudOfflineAttempts: %v", err)
	}
	if completed != 5 || timedOut != 0 {
		t.Fatalf("expected completed=5 timedOut=0, got completed=%d timedOut=%d", completed, timedOut)
	}

	acts, _, err := store.Subscriptions.ListActivities(store.DB, sub.ID, 50, 0)
	if err != nil {
		t.Fatalf("ListActivities: %v", err)
	}
	var completedActs []database.SubscriptionActivity
	for _, a := range acts {
		if a.EventType == "cloud_offline_completed" {
			completedActs = append(completedActs, a)
		}
	}
	if len(completedActs) != 1 {
		t.Fatalf("expected 1 aggregated cloud_offline_completed activity, got %d", len(completedActs))
	}
	if !strings.Contains(completedActs[0].Summary, "5 个任务") || !strings.Contains(completedActs[0].Summary, "5 单元") {
		t.Fatalf("unexpected aggregated summary: %q", completedActs[0].Summary)
	}
}
