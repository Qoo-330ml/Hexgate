package organizer

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/database"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
	"gorm.io/gorm"
)

type fakeOrganizerRecordDriver struct {
	fakeOrganizerRemoteDriver
	filesByID       map[string]*models.File
	fileInfoErrors  map[string]error
	fileInfoCalls   []string
	filesByPickCode map[string]*models.File
	pickCodeErrors  map[string]error
	pickCodeCalls   []string
}

func (f *fakeOrganizerRecordDriver) GetFileInfo(_ context.Context, fileID string) (*models.File, error) {
	f.fileInfoCalls = append(f.fileInfoCalls, fileID)
	if err := f.fileInfoErrors[fileID]; err != nil {
		return nil, err
	}
	file := f.filesByID[fileID]
	if file == nil {
		return nil, fmt.Errorf("file not found by id")
	}
	copy := *file
	return &copy, nil
}

func (f *fakeOrganizerRecordDriver) GetFileByPickCode(_ context.Context, pickCode string) (*models.File, error) {
	f.pickCodeCalls = append(f.pickCodeCalls, pickCode)
	if err := f.pickCodeErrors[pickCode]; err != nil {
		return nil, err
	}
	file := f.filesByPickCode[pickCode]
	if file == nil {
		return nil, fmt.Errorf("file not found by pickcode")
	}
	copy := *file
	return &copy, nil
}

type fakeOrganizerRecordIdentityStore struct {
	pickCodes map[string]string
	calls     []string
}

func (f *fakeOrganizerRecordIdentityStore) GetPickCodeByPath(path string) (string, error) {
	f.calls = append(f.calls, path)
	if pickCode := f.pickCodes[path]; pickCode != "" {
		return pickCode, nil
	}
	return "", gorm.ErrRecordNotFound
}

func TestResolveRemoteOrganizerRecordFileUsesPersistedFileIDBeforePaths(t *testing.T) {
	drv := &fakeOrganizerRecordDriver{
		fakeOrganizerRemoteDriver: fakeOrganizerRemoteDriver{
			filesByDir: map[string][]models.File{},
			listCalls:  map[string]int{},
			listErr:    map[string]error{},
		},
		filesByID: map[string]*models.File{
			"file-upon-entry": {
				ID:       "file-upon-entry",
				CID:      "current-parent",
				Name:     "凡人修仙传 (2020) - 1080p.mkv",
				PickCode: "pc-upon-entry",
				Sha1:     "UPON-ENTRY-SHA1",
				Size:     123456,
			},
		},
		fileInfoErrors:  map[string]error{},
		filesByPickCode: map[string]*models.File{},
		pickCodeErrors:  map[string]error{},
	}
	identityStore := &fakeOrganizerRecordIdentityStore{pickCodes: map[string]string{}}
	record := &database.OrganizerRecord{
		CurrentPath:  "video/已经失效/错误文件.mkv",
		RemoteFileID: "file-upon-entry",
		PickCode:     "pc-upon-entry",
		SHA1:         "UPON-ENTRY-SHA1",
		FileSize:     123456,
	}

	file, err := resolveRemoteOrganizerRecordFile(
		context.Background(),
		newOrganizerPathCache(drv),
		drv,
		record,
		identityStore,
	)
	if err != nil {
		t.Fatalf("resolve persisted remote identity: %v", err)
	}
	if file.ID != "file-upon-entry" {
		t.Fatalf("resolved file = %+v, want persisted file ID", file)
	}
	if len(drv.fileInfoCalls) != 1 || drv.fileInfoCalls[0] != "file-upon-entry" {
		t.Fatalf("file info calls = %v, want [file-upon-entry]", drv.fileInfoCalls)
	}
	if len(drv.pickCodeCalls) != 0 || len(identityStore.calls) != 0 || len(drv.listCalls) != 0 {
		t.Fatalf("lower-priority fallback used: pickcode=%v store=%v paths=%v", drv.pickCodeCalls, identityStore.calls, drv.listCalls)
	}
}

func TestResolveRemoteOrganizerRecordFileRecoversLegacyRecordByPickCode(t *testing.T) {
	stalePath := "video/每日更新/movie/动画电影/凡人修仙传 (2020)/凡人修仙传 (2020) - 1080p.mkv"
	drv := &fakeOrganizerRecordDriver{
		fakeOrganizerRemoteDriver: fakeOrganizerRemoteDriver{
			filesByDir: map[string][]models.File{},
			listCalls:  map[string]int{},
			listErr:    map[string]error{},
		},
		filesByPickCode: map[string]*models.File{
			"pc-upon-entry": {
				ID:       "file-upon-entry",
				CID:      "current-parent",
				Name:     "凡人修仙传 (2020) - 1080p.mkv",
				PickCode: "pc-upon-entry",
				Sha1:     "UPON-ENTRY-SHA1",
				Size:     123456,
			},
		},
		pickCodeErrors: map[string]error{},
	}
	identityStore := &fakeOrganizerRecordIdentityStore{pickCodes: map[string]string{
		stalePath: "pc-upon-entry",
	}}
	record := &database.OrganizerRecord{
		OriginalPath: "Hexgate/网盘转存/入境时分 (2023)/Upon Entry.2023.1080p.mkv",
		CurrentPath:  stalePath,
		TargetPath:   stalePath,
	}

	file, err := resolveRemoteOrganizerRecordFile(
		context.Background(),
		newOrganizerPathCache(drv),
		drv,
		record,
		identityStore,
	)
	if err != nil {
		t.Fatalf("resolve remote organizer record: %v", err)
	}
	if file.ID != "file-upon-entry" || file.PickCode != "pc-upon-entry" {
		t.Fatalf("resolved file = %+v, want immutable Upon Entry resource", file)
	}
	if len(drv.pickCodeCalls) != 1 || drv.pickCodeCalls[0] != "pc-upon-entry" {
		t.Fatalf("pickcode calls = %v, want [pc-upon-entry]", drv.pickCodeCalls)
	}
	if len(drv.listCalls) != 0 {
		t.Fatalf("path fallback was used despite immutable identity: %v", drv.listCalls)
	}
}

func TestResolveRemoteOrganizerRecordFileTriesEveryStoredPath(t *testing.T) {
	drv := &fakeOrganizerRecordDriver{
		fakeOrganizerRemoteDriver: fakeOrganizerRemoteDriver{
			filesByDir: map[string][]models.File{},
			listCalls:  map[string]int{},
			listErr:    map[string]error{},
		},
		filesByPickCode: map[string]*models.File{},
		pickCodeErrors:  map[string]error{},
	}
	cache := newOrganizerPathCache(drv)
	cache.cacheFile("Hexgate/网盘转存/入境时分 (2023)/Upon Entry.2023.mkv", &models.File{
		ID:   "file-upon-entry",
		Name: "Upon Entry.2023.mkv",
	})
	record := &database.OrganizerRecord{
		CurrentPath:  "video/错误目录/错误文件.mkv",
		TargetPath:   "video/另一个错误目录/错误文件.mkv",
		OriginalPath: "Hexgate/网盘转存/入境时分 (2023)/Upon Entry.2023.mkv",
	}

	file, err := resolveRemoteOrganizerRecordFile(context.Background(), cache, drv, record, nil)
	if err != nil {
		t.Fatalf("resolve remote organizer record: %v", err)
	}
	if file.ID != "file-upon-entry" {
		t.Fatalf("resolved file = %+v, want original-path file", file)
	}
}

func TestResolveRemoteOrganizerRecordFileDoesNotUseReoccupiedPathWhenIdentityIsUnavailable(t *testing.T) {
	stalePath := "video/错误目录/错误文件.mkv"
	drv := &fakeOrganizerRecordDriver{
		fakeOrganizerRemoteDriver: fakeOrganizerRemoteDriver{
			filesByDir: map[string][]models.File{},
			listCalls:  map[string]int{},
			listErr:    map[string]error{},
		},
		filesByPickCode: map[string]*models.File{},
		pickCodeErrors: map[string]error{
			"pc-deleted": fmt.Errorf("file not found by pickcode"),
		},
	}
	cache := newOrganizerPathCache(drv)
	cache.cacheFile(stalePath, &models.File{ID: "unrelated-file", Name: "错误文件.mkv"})
	identityStore := &fakeOrganizerRecordIdentityStore{pickCodes: map[string]string{
		stalePath: "pc-deleted",
	}}
	record := &database.OrganizerRecord{CurrentPath: stalePath}

	file, err := resolveRemoteOrganizerRecordFile(context.Background(), cache, drv, record, identityStore)
	if err == nil {
		t.Fatalf("resolved unrelated file %+v after immutable identity disappeared", file)
	}
	if !strings.Contains(err.Error(), "已删除或不可用") {
		t.Fatalf("error = %q, want deleted/unavailable explanation", err)
	}
	if len(drv.listCalls) != 0 {
		t.Fatalf("path fallback was used after identity failure: %v", drv.listCalls)
	}
}
