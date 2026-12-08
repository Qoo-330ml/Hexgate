package driver115open

import (
	"fmt"
	"strings"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/database"
)

func openURLToEventType(rawURL string) (eventType, category string) {
	u := strings.ToLower(rawURL)

	switch {
	case strings.Contains(u, "passportapi.115.com") && strings.Contains(u, "authdevicecode"):
		return database.EventDeviceCode, database.CategoryAuth
	case strings.Contains(u, "qrcodeapi.115.com") && strings.Contains(u, "status"):
		return database.EventQRCodeStatus, database.CategoryAuth
	case strings.Contains(u, "passportapi.115.com") && strings.Contains(u, "devicetokentotoken") || strings.Contains(u, "devicetokentotoken"):
		return database.EventCodeToToken, database.CategoryAuth
	case strings.Contains(u, "passportapi.115.com") && strings.Contains(u, "refreshtoken"):
		return database.EventTokenRefresh, database.CategoryAuth
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "user/info"):
		return database.EventUserInfo, database.CategoryUser
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "ufile/files") && !strings.Contains(u, "search"):
		return database.EventFileList, database.CategoryFile
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "folder/get_info"):
		return database.EventFileInfo, database.CategoryFile
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "folder/add"):
		return database.EventDirAdd, database.CategoryFile
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "ufile/downurl"):
		return database.EventDownloadURL, database.CategoryDownload
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "ufile/copy"):
		return database.EventFileCopy, database.CategoryFileOp
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "ufile/move"):
		return database.EventFileMove, database.CategoryFileOp
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "ufile/delete"):
		return database.EventFileDelete, database.CategoryFileOp
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "ufile/search"):
		return database.EventFileSearch, database.CategoryFile
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "ufile/update"):
		return database.EventFileRename, database.CategoryFileOp
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "upload/get_token"):
		return database.EventUploadOSSToken, database.CategoryUpload
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "upload/init"):
		return database.EventUploadInit, database.CategoryUpload
	case strings.Contains(u, "proapi.115.com") && strings.Contains(u, "upload/resume"):
		return database.EventUploadInit, database.CategoryUpload
	default:
		return "unknown", "other"
	}
}

func logOpenAPIEvent(method, url string, statusCode int, duration time.Duration, isSuccess bool, errMsg, accountName string) {
	eventType, category := openURLToEventType(url)
	database.LogApiEvent(
		eventType,
		category,
		method,
		truncateOpenURL(url),
		database.DriverTypeOpen,
		accountName,
		statusCode,
		duration.Milliseconds(),
		isSuccess,
		errMsg,
		"",
		nil,
	)

	if s := database.GetStore(); s != nil && s.IsDebug115Mode() {
		level := "info"
		if !isSuccess {
			level = "warn"
		}
		shortURL := truncateLogURL(url)
		msg := fmt.Sprintf("%s %s %d (%dms)", method, shortURL, statusCode, duration.Milliseconds())
		if errMsg != "" {
			msg += " " + errMsg
		}
		if accountName != "" {
			msg += " [" + accountName + "]"
		}
		s.LogSystem(level, "115open", msg)
	}
}

func truncateOpenURL(url string) string {
	if len(url) > 512 {
		return url[:512]
	}
	return url
}

func truncateLogURL(url string) string {
	if len(url) > 200 {
		return url[:200] + "..."
	}
	return url
}
