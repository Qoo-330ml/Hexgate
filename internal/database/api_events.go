package database

const (
	CategoryAuth     = "auth"
	CategoryUser     = "user"
	CategoryFile     = "file"
	CategoryFileOp   = "file_op"
	CategoryDownload = "download"
	CategoryUpload   = "upload"
	CategoryOffline  = "offline"
	CategoryShare    = "share"
	CategoryRecycle  = "recycle"
	CategoryExport   = "export"
	CategoryCDN      = "cdn"

	DriverTypeCookie = "cookie"
	DriverTypeOpen   = "115open"
)

const (
	EventCookieCheck  = "cookie_check"
	EventLoginCheck   = "login_check"
	EventQRCodeStart  = "qrcode_start"
	EventQRCodeStatus = "qrcode_status"
	EventQRCodeLogin  = "qrcode_login"
	EventTokenRefresh = "token_refresh"
	EventDeviceCode   = "device_code"
	EventCodeToToken  = "code_to_token"

	EventUserInfo    = "user_info"
	EventAccountInfo = "account_info"
	EventIndexInfo   = "index_info"

	EventFileList    = "file_list"
	EventFileInfo    = "file_info"
	EventFileSearch  = "file_search"
	EventFileStat    = "file_stat"
	EventDirAdd      = "dir_add"
	EventDirName2CID = "dir_name2cid"

	EventFileDelete = "file_delete"
	EventFileMove   = "file_move"
	EventFileCopy   = "file_copy"
	EventFileRename = "file_rename"

	EventDownloadURL     = "download_url"
	EventDownloadShare   = "download_share"
	EventDownloadContent = "download_content"

	EventUploadInfo     = "upload_info"
	EventUploadEndpoint = "upload_endpoint"
	EventUploadInit     = "upload_init"
	EventUploadOSSToken = "upload_oss_token"
	EventUploadOSS      = "upload_oss"
	EventUploadRapid    = "upload_rapid"

	EventOfflineAdd   = "offline_add"
	EventOfflineDel   = "offline_del"
	EventOfflineList  = "offline_list"
	EventOfflineClear = "offline_clear"

	EventShareSnap     = "share_snap"
	EventShareDownload = "share_download"

	EventRecycleList   = "recycle_list"
	EventRecycleClean  = "recycle_clean"
	EventRecycleRevert = "recycle_revert"

	EventExportDir    = "export_dir"
	EventExportStatus = "export_status"

	EventCDNProxy    = "cdn_proxy"
	EventCDNRedirect = "cdn_redirect"
)

func LogApiEvent(eventType, category, method, reqURL, driverType, accountName string, statusCode int, duration int64, isSuccess bool, errMsg string, clientIP string, extra any) {
	s := GetStore()
	if s == nil {
		return
	}
	s.LogApiRequest(eventType, category, method, reqURL, driverType, accountName, statusCode, duration, isSuccess, errMsg, clientIP, extra)
}
