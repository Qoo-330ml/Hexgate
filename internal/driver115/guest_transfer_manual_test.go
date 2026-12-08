package driver115_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	pathpkg "path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/driver115"
	"github.com/Qoo-330ml/Hexgate/internal/driver115/models"
)

func TestManualGuestTransfer(t *testing.T) {
	adminCookie := os.Getenv("HEXGATE_ADMIN_COOKIE")
	guestCookie := os.Getenv("HEXGATE_GUEST_COOKIE")
	if adminCookie == "" || guestCookie == "" {
		t.Skip("manual test requires HEXGATE_ADMIN_COOKIE and HEXGATE_GUEST_COOKIE")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	admin := newCookieDriver(t, "admin", adminCookie)
	guest := newCookieDriver(t, "guest", guestCookie)

	sourcePath := "video/每日更新/movie/华语电影/苹果 (2007)/苹果 (2007).mp4"

	source, err := admin.GetFileByPath(ctx, sourcePath)
	if err != nil {
		t.Fatalf("admin source lookup failed: %v", err)
	}
	t.Logf("source: id=%s name=%s pick=%s size=%d sha1=%s", source.ID, source.Name, source.PickCode, source.Size, source.Sha1)

	targetDirPath := strings.Trim(pathpkg.Dir(strings.Trim(pathpkg.Clean(sourcePath), "/")), "/")
	targetDir, err := ensureManualGuestDir(ctx, guest, targetDirPath)
	if err != nil {
		t.Fatalf("guest target dir create failed: %v", err)
	}
	t.Logf("target dir: id=%s path=%s", targetDir.ID, targetDirPath)

	shareInfo, err := admin.ShareSend(ctx, source.ID)
	if err != nil {
		t.Fatalf("admin share send failed: %v", err)
	}
	t.Logf("share: code=%s receive=%s url=%s id=%s", shareInfo.ShareCode, shareInfo.ReceiveCode, shareInfo.ShareURL, shareInfo.ShareID)

	sharedFileID := source.ID
	if snap, err := guest.GetShareSnap(shareInfo.ShareCode, shareInfo.ReceiveCode, "0"); err == nil {
		for _, sf := range snap.Data.List {
			if sf.FileName == source.Name || strings.EqualFold(sf.Sha1, source.Sha1) {
				sharedFileID = sf.FileID
				break
			}
		}
		t.Logf("shared file id: %s", sharedFileID)
	} else {
		t.Logf("share snap failed, using source id: %v", err)
	}

	receiveResp, err := guest.ShareReceive(ctx, shareInfo.ShareCode, shareInfo.ReceiveCode, targetDir.ID, sharedFileID)
	if err != nil {
		if !alreadyReceived(err) {
			t.Fatalf("guest share receive failed: %v", err)
		}
		t.Logf("guest share already received: %v", err)
	} else {
		t.Logf("receive: %+v", receiveResp.Data)
	}

	var receivedFileID string
	var receivedFileIDs []string
	if receiveResp != nil {
		receivedFileID = receiveResp.Data.FileID
		receivedFileIDs = receiveResp.Data.FileIDs
	}
	guestFile, err := findReceivedFile(ctx, guest, receivedFileID, receivedFileIDs, targetDir.ID, source)
	if err != nil {
		t.Fatalf("received file lookup failed: %v", err)
	}
	t.Logf("guest file: id=%s name=%s pick=%s size=%d sha1=%s", guestFile.ID, guestFile.Name, guestFile.PickCode, guestFile.Size, guestFile.Sha1)

	dlInfo, err := guest.DownloadInfo(ctx, guestFile.PickCode)
	if err != nil {
		t.Fatalf("guest download info failed: %v", err)
	}
	fmt.Printf("\nHEXGATE_GUEST_CDN_URL=%s\n", dlInfo.URL)
	fmt.Printf("HEXGATE_GUEST_FILE_NAME=%s\n", dlInfo.FileName)
	fmt.Printf("HEXGATE_GUEST_FILE_SIZE=%d\n", dlInfo.FileSize)
}

func newCookieDriver(t *testing.T, name, cookie string) *driver115.Driver115 {
	t.Helper()
	d := &driver115.Driver115{}
	d.SetAccountName(name)
	payload, _ := json.Marshal(map[string]string{"cookie": cookie})
	if err := d.FromJSON(payload); err != nil {
		t.Fatalf("%s FromJSON failed: %v", name, err)
	}
	if err := d.LoginCheck(); err != nil {
		t.Fatalf("%s LoginCheck failed: %v", name, err)
	}
	return d
}

func ensureManualGuestDir(ctx context.Context, d *driver115.Driver115, dirPath string) (*models.File, error) {
	cleanPath := strings.Trim(pathpkg.Clean(dirPath), "/")
	if cleanPath == "" || cleanPath == "." {
		return &models.File{ID: "0", Name: "/", IsDirFlag: 1}, nil
	}
	currentID := "0"
	var current *models.File
	for _, part := range strings.Split(cleanPath, "/") {
		files, err := d.ListFiles(ctx, currentID)
		if err != nil {
			return nil, err
		}
		var found *models.File
		for i := range files {
			if files[i].Name == part && files[i].IsDirFlag == 1 {
				found = &files[i]
				break
			}
		}
		if found == nil {
			found, err = d.MakeDir(ctx, currentID, part)
			if err != nil {
				return nil, err
			}
		}
		current = found
		currentID = found.ID
	}
	return current, nil
}

func findReceivedFile(ctx context.Context, d *driver115.Driver115, fileID string, fileIDs []string, dirID string, source *models.File) (*models.File, error) {
	candidates := append([]string{}, fileID)
	candidates = append(candidates, fileIDs...)
	for _, id := range candidates {
		if id == "" {
			continue
		}
		if f, err := d.GetFileInfo(ctx, id); err == nil && f != nil && f.PickCode != "" {
			return f, nil
		}
	}

	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 500 * time.Millisecond)
		}

		results, err := d.Search(ctx, source.Name, dirID)
		if err == nil {
			for _, f := range results {
				if sameFile(&f, source) && f.PickCode != "" {
					return &f, nil
				}
			}
		} else {
			lastErr = err
		}

		files, err := d.ListFiles(ctx, dirID)
		if err != nil {
			lastErr = err
			continue
		}
		for _, f := range files {
			if sameFile(&f, source) && f.PickCode != "" {
				return &f, nil
			}
		}
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("not found")
}

func sameFile(candidate *models.File, source *models.File) bool {
	if candidate == nil || source == nil {
		return false
	}
	if source.Sha1 != "" && candidate.Sha1 != "" && strings.EqualFold(source.Sha1, candidate.Sha1) {
		return true
	}
	return candidate.Name == source.Name && (source.Size <= 0 || candidate.Size == source.Size)
}

func alreadyReceived(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "已接收") || strings.Contains(msg, "已经转存过") || strings.Contains(msg, "4100024") || strings.Contains(msg, "4200045")
}
