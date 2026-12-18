package subscription

import (
	"context"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/subscription/matcher"
)

type fakeUpgradeAuditBackend struct {
	fakeDeliveryBackend
	jobState       PipelineJobState
	deletionCalled int
	movieInEmby    bool
}

func (f *fakeUpgradeAuditBackend) CheckMediaPipelineJob(_ context.Context, _ uint) (PipelineJobState, error) {
	return f.jobState, nil
}

func (f *fakeUpgradeAuditBackend) EnqueueUpgradeDeletion(_ context.Context, _ UpgradeDeletionRequest) (uint, error) {
	f.deletionCalled++
	return uint(f.deletionCalled), nil
}

func (f *fakeUpgradeAuditBackend) MovieInEmbyLibrary(_ context.Context, _ int) (bool, error) {
	return f.movieInEmby, nil
}

func TestPollOrganizingWantedNeverDeletesOldFileWhenOrganizerProducedZeroPaths(t *testing.T) {
	svc, store := newTestService(t, nil)
	backend := &fakeUpgradeAuditBackend{
		jobState: PipelineJobState{
			Status:         database.MediaPipelineStatusSucceeded,
			Stage:          database.MediaPipelineStageCompleted,
			UsedOrganizer:  true,
			OrganizedPaths: nil, // Organizer produced zero new files!
		},
	}
	svc.delivery = backend

	media := &database.MediaItem{TMDBID: 603, Kind: "movie", Title: "The Matrix", Year: 1999}
	if err := store.DB.Create(media).Error; err != nil {
		t.Fatalf("save media: %v", err)
	}
	sub := &database.Subscription{MediaItemID: media.ID, Status: database.SubscriptionStatusActive, UpgradeEnabled: true}
	if err := store.Subscriptions.SaveSubscription(store.DB, sub); err != nil {
		t.Fatalf("save sub: %v", err)
	}
	att := &database.SubscriptionAttempt{
		SubscriptionID: sub.ID,
		DeliveryMethod: "cloud_share",
		Status:         database.AttemptStatusImported,
	}
	if err := store.Subscriptions.SaveAttempt(store.DB, att); err != nil {
		t.Fatalf("save attempt: %v", err)
	}

	oldQual := matcher.QualitySnapshot{Version: matcher.SnapshotVersion, Resolution: "1080p", SourceTier: "webdl"}
	selJSON := encodeSelectionState(&WantedSelectionState{
		Phase:                "upgrading",
		UpgradePending:       true,
		UpgradeFromStorageID: "main-115",
		UpgradeFromFilePath:  "/媒体库/电影/The Matrix (1999)/The Matrix (1999).mkv",
		UpgradeFromQuality:   &oldQual,
	})
	jobID := uint(88)
	attID := att.ID
	w := database.SubscriptionWantedItem{
		SubscriptionID:     sub.ID,
		MediaItemID:        media.ID,
		Kind:               "movie",
		InScope:            true,
		Status:             database.WantedStatusOrganizing,
		CurrentFilePath:    "/待整理",
		PipelineJobID:      &jobID,
		ActiveAttemptID:    &attID,
		SelectionStateJSON: selJSON,
	}
	if err := store.Subscriptions.SaveWantedItems(store.DB, []database.SubscriptionWantedItem{w}); err != nil {
		t.Fatalf("save wanted: %v", err)
	}

	rep, err := svc.PollOrganizingWanted(context.Background())
	if err != nil {
		t.Fatalf("PollOrganizingWanted error: %v", err)
	}
	if backend.deletionCalled != 0 {
		t.Fatalf("MUST NOT enqueue old healthy file for deletion when organizer produced 0 files, calls=%d", backend.deletionCalled)
	}
	if rep.Reverted != 1 {
		t.Fatalf("expected upgrade unit to safely revert, got rep=%+v", rep)
	}

	var reloadedAtt database.SubscriptionAttempt
	if err := store.DB.First(&reloadedAtt, att.ID).Error; err != nil {
		t.Fatalf("reload attempt: %v", err)
	}
	if reloadedAtt.Status != database.AttemptStatusFailed || !reloadedAtt.Blacklisted {
		t.Fatalf("expected failed attempt to be marked failed+blacklisted, got status=%s blacklisted=%v", reloadedAtt.Status, reloadedAtt.Blacklisted)
	}
}

func TestPollOrganizingWantedSkipsPausedSubscription(t *testing.T) {
	svc, store := newTestService(t, nil)
	backend := &fakeUpgradeAuditBackend{
		jobState: PipelineJobState{
			Status:         database.MediaPipelineStatusSucceeded,
			Stage:          database.MediaPipelineStageCompleted,
			UsedOrganizer:  true,
			OrganizedPaths: []string{"/媒体库/电影/A.mkv"},
		},
	}
	svc.delivery = backend

	media := &database.MediaItem{TMDBID: 604, Kind: "movie", Title: "Paused Film", Year: 2020}
	_ = store.DB.Create(media).Error
	sub := &database.Subscription{MediaItemID: media.ID, Status: database.SubscriptionStatusPaused}
	_ = store.Subscriptions.SaveSubscription(store.DB, sub)
	jobID := uint(99)
	_ = store.Subscriptions.SaveWantedItems(store.DB, []database.SubscriptionWantedItem{{
		SubscriptionID: sub.ID,
		MediaItemID:    media.ID,
		Kind:           "movie",
		InScope:        true,
		Status:         database.WantedStatusOrganizing,
		PipelineJobID:  &jobID,
	}})

	rep, err := svc.PollOrganizingWanted(context.Background())
	if err != nil {
		t.Fatalf("PollOrganizingWanted error: %v", err)
	}
	if rep.Checked != 0 || rep.Fulfilled != 0 {
		t.Fatalf("paused subscription should not advance organizing units, got rep=%+v", rep)
	}
}

func TestCloudShareOrganizeFailureBlacklistsAttemptAndPreventsLoop(t *testing.T) {
	svc, store := newTestService(t, nil)
	backend := &fakeUpgradeAuditBackend{
		jobState: PipelineJobState{
			Status:       database.MediaPipelineStatusFailed,
			Stage:        database.MediaPipelineStageOrganize,
			ErrorMessage: "ORGANIZE_FAILED: simulated error",
		},
	}
	svc.delivery = backend

	media := &database.MediaItem{TMDBID: 605, Kind: "tv", Title: "Loop Guard Show", Year: 2026}
	_ = store.DB.Create(media).Error
	sub := &database.Subscription{MediaItemID: media.ID, Status: database.SubscriptionStatusActive}
	_ = store.Subscriptions.SaveSubscription(store.DB, sub)

	w := database.SubscriptionWantedItem{
		SubscriptionID: sub.ID,
		MediaItemID:    media.ID,
		Kind:           "episode",
		SeasonNumber:   1,
		EpisodeNumber:  7,
		InScope:        true,
		Status:         database.WantedStatusWanted,
	}
	_ = store.Subscriptions.SaveWantedItems(store.DB, []database.SubscriptionWantedItem{w})
	var savedWanted database.SubscriptionWantedItem
	if err := store.DB.Where("subscription_id = ?", sub.ID).First(&savedWanted).Error; err != nil {
		t.Fatalf("load wanted: %v", err)
	}

	att := &database.SubscriptionAttempt{
		SubscriptionID:       sub.ID,
		CandidateFingerprint: "fp-cloud-share-loop-guard",
		DeliveryMethod:       "cloud_share",
		TargetStorageID:      "Qoo",
		Status:               database.AttemptStatusSubmitting,
	}
	if err := store.Subscriptions.CreateAttempt(store.DB, att); err != nil {
		t.Fatalf("create attempt: %v", err)
	}

	svc.markTransferSucceeded(sub, att, []uint{savedWanted.ID}, &ShareTransferOutcome{
		SavePath:      "/HexGate收件箱",
		RemotePath:    "/HexGate收件箱",
		PipelineJobID: 88,
	}, matcher.QualitySnapshot{Version: matcher.SnapshotVersion, Resolution: "2160p"})

	var organizing database.SubscriptionWantedItem
	if err := store.DB.First(&organizing, savedWanted.ID).Error; err != nil {
		t.Fatalf("reload organizing wanted: %v", err)
	}
	if organizing.Status != database.WantedStatusOrganizing || organizing.ActiveAttemptID == nil || *organizing.ActiveAttemptID != att.ID {
		t.Fatalf("expected wanted unit in organizing with active_attempt_id=%d, got status=%s active_attempt_id=%v", att.ID, organizing.Status, organizing.ActiveAttemptID)
	}

	rep, err := svc.PollOrganizingWanted(context.Background())
	if err != nil {
		t.Fatalf("PollOrganizingWanted error: %v", err)
	}
	if rep.Reverted != 1 {
		t.Fatalf("expected 1 reverted unit, got %+v", rep)
	}

	var reloadedAtt database.SubscriptionAttempt
	if err := store.DB.First(&reloadedAtt, att.ID).Error; err != nil {
		t.Fatalf("reload attempt: %v", err)
	}
	if reloadedAtt.Status != database.AttemptStatusFailed || !reloadedAtt.Blacklisted {
		t.Fatalf("expected failed+blacklisted attempt after organize failure, got status=%s blacklisted=%v", reloadedAtt.Status, reloadedAtt.Blacklisted)
	}
	bl, err := store.Subscriptions.IsCandidateBlacklisted(store.DB, sub.ID, att.CandidateFingerprint)
	if err != nil || !bl {
		t.Fatalf("expected candidate fingerprint to be blacklisted to prevent 5m retry loop, bl=%v err=%v", bl, err)
	}
}

func TestReconcileSubscriptionChecksMovieEmbyAndBackfillsEmbySynced(t *testing.T) {
	svc, store := newTestService(t, nil)
	backend := &fakeUpgradeAuditBackend{movieInEmby: true}
	svc.delivery = backend

	media := &database.MediaItem{TMDBID: 27205, Kind: "movie", Title: "Inception", Year: 2010}
	if err := store.DB.Create(media).Error; err != nil {
		t.Fatalf("save media: %v", err)
	}
	sub := &database.Subscription{MediaItemID: media.ID, Status: database.SubscriptionStatusActive}
	if err := store.Subscriptions.SaveSubscription(store.DB, sub); err != nil {
		t.Fatalf("save sub: %v", err)
	}
	// Pre-create a fulfilled movie wanted item with EmbySynced=false (simulating subscription self-download).
	if err := store.Subscriptions.SaveWantedItems(store.DB, []database.SubscriptionWantedItem{{
		SubscriptionID:  sub.ID,
		MediaItemID:     media.ID,
		Kind:            "movie",
		InScope:         true,
		Status:          database.WantedStatusFulfilled,
		EmbySynced:      false,
		CurrentFilePath: "/媒体库/电影/Inception (2010)/Inception (2010).mkv",
	}}); err != nil {
		t.Fatalf("save wanted: %v", err)
	}

	wanted, err := svc.ReconcileSubscription(sub, media, nil)
	if err != nil {
		t.Fatalf("ReconcileSubscription error: %v", err)
	}
	if len(wanted) != 1 || !wanted[0].EmbySynced {
		t.Fatalf("expected fulfilled movie unit to backfill EmbySynced=true from Emby movie lookup, got %+v", wanted)
	}
}
