package server

import (
	"github.com/gin-gonic/gin"
)

func registerRoutes(r *gin.Engine) {
	registerPublicAPIRoutes(r)
	registerProtectedAPIRoutes(r.Group("/api"))
	registerFrontendRoutes(r)
}

func registerPublicAPIRoutes(r *gin.Engine) {
	r.POST("/api/login", login)
	r.GET("/api/share-transfer", receiveShareTransferPublic)
	r.POST("/api/share-transfer", receiveShareTransferPublic)
	r.GET("/api/emby/fanart", serveEmbyFanart)
	r.GET("/api/emby/user-avatar/:user_id", serveEmbyUserAvatar)
	r.GET("/api/emby/monitor/poster/:item_id", serveEmbyMonitorPoster)
	r.POST("/api/emby/event", receiveEmbyEvent)
	r.GET("/api/wechatwork/callback/:index", receiveWeChatWorkCallback)
	r.POST("/api/wechatwork/callback/:index", receiveWeChatWorkCallback)
	r.GET("/api/shortcut/search", handleShortcutSearch)
	r.POST("/api/shortcut/transfer", handleShortcutTransfer)
	r.GET("/uploads/avatars/:filename", serveUploadedAvatar)
}

func registerProtectedAPIRoutes(api *gin.RouterGroup) {
	api.Use(authMiddleware())

	api.GET("/session", sessionInfo)
	api.GET("/users/emby", listEmbyUsers)

	api.GET("/115/qrcode/token", qrcode115Token)
	api.GET("/115/qrcode/status", qrcode115Status)
	api.POST("/115/qrcode/result", qrcode115Result)
	api.GET("/profile", getProfile)
	api.PUT("/profile", putProfile)

	admin := api.Group("")
	admin.Use(adminOnlyMiddleware())

	admin.GET("/config", getConfig)
	admin.PUT("/config", putConfig)
	admin.POST("/config/proxy/test", testConfigProxy)
	admin.POST("/notification/test", testNotification)
	admin.POST("/emby/shadow/sync", triggerEmbyShadowSync)
	admin.GET("/dashboard/overview", getDashboardOverview)

	registerTaskRoutes(admin.Group("/tasks"))

	upload := admin.Group("/upload")
	upload.POST("/records/:id/retry", retryUploadRecord)
	upload.GET("/records", getUploadRecords)
	upload.DELETE("/records", clearUploadRecords)

	organizer := admin.Group("/organizer")
	organizer.GET("/records", getOrganizerRecords)
	organizer.GET("/tmdb/search", searchOrganizerTMDB)
	organizer.POST("/records/:id/reorganize", reorganizeOrganizerRecord)
	organizer.GET("/share-transfer", receiveShareTransferAuthed)
	organizer.POST("/share-transfer", receiveShareTransferAuthed)

	admin.GET("/logs", getLogs)
	admin.GET("/logs/categories", getLogCategories)
	admin.POST("/logs/clear", clearLogs)

	admin.GET("/accounts", getAccounts)
	admin.PUT("/users/emby/:user_id/disabled", setEmbyUserDisabled)
	admin.DELETE("/users/emby/:user_id", deleteEmbyUserLocal)
	admin.PUT("/users/emby/:user_id/expiry", setEmbyUserExpiry)
	admin.PUT("/users/emby/:user_id/ip-threshold", setEmbyUserIPThreshold)
	admin.POST("/users/emby/batch-expiry", batchAddEmbyUserExpiry)
	admin.POST("/users/emby/batch-clear-expiry", batchClearEmbyUserExpiry)
	admin.POST("/users/emby/batch-never-expire", batchSetEmbyUserNeverExpire)
	admin.GET("/users/emby/groups", listEmbyUserGroups)
	admin.POST("/users/emby/groups", createEmbyUserGroup)
	admin.DELETE("/users/emby/groups/:group_id", deleteEmbyUserGroup)
	admin.POST("/users/emby/groups/:group_id/members", addEmbyUserGroupMember)
	admin.DELETE("/users/emby/groups/:group_id/members/:user_id", removeEmbyUserGroupMember)
	admin.PUT("/users/emby/groups/:group_id/disabled", setEmbyUserGroupDisabled)

	admin.GET("/system/host", getSystemHost)
	admin.GET("/emby/monitor/status", getEmbyMonitorStatus)
	admin.GET("/emby/risk-events", listEmbyRiskEvents)
	admin.GET("/emby/playback-sessions", listEmbyPlaybackSessions)
	admin.GET("/emby/client-candidates", listEmbyClientCandidates)
	admin.POST("/emby/client-candidates/:id/ignore", ignoreEmbyClientCandidate)

	admin.POST("/115/signin", signIn115)
	admin.POST("/115/cookie/account/info", cookie115AccountInfo)
	admin.GET("/115/folders", list115Folders)

	storages := admin.Group("/storages")
	storages.GET("", listConfiguredStorages)
	storages.POST("/test", testConfiguredStorage)
	storages.GET("/folders", listStorageFolders)

	plugins := admin.Group("/plugins")
	plugins.GET("", listPluginsHandler)
	plugins.POST("/:id/instances", upsertPluginInstanceHandler)
	plugins.PUT("/:id/instances/:instance_id", upsertPluginInstanceHandler)
	plugins.DELETE("/:id/instances/:instance_id", deletePluginInstanceHandler)
	plugins.POST("/:id/instances/test", testPluginInstanceHandler)
	plugins.POST("/:id/auth/:flow/start", startPluginAuthFlowHandler)
	plugins.GET("/:id/auth/:flow/status", pollPluginAuthFlowHandler)
	plugins.POST("/:id/actions/:action", executePluginLevelActionHandler)
	plugins.POST("/:id/instances/:instance_id/actions/:action", executePluginActionHandler)

	files := admin.Group("/files")
	files.GET("/roots", getFileManagerRoots)
	files.GET("/:source/list", listManagedFiles)
	files.POST("/:source/mkdir", makeManagedDir)
	files.POST("/:source/rename", renameManagedFile)
	files.POST("/:source/move", moveManagedFiles)
	files.POST("/:source/copy", copyManagedFiles)
	files.POST("/bridge-copy", bridgeCopyManagedFiles)
	files.POST("/organize", organizeManagedFiles)
	files.POST("/115/rapid-transfer", rapidTransferManagedFiles)
	files.GET("/115/rapid-transfer/status", getRapidTransferTaskStatus)
	files.POST("/115/rapid-transfer/cancel", cancelRapidTransferTask)
	files.DELETE("/:source", deleteManagedFiles)

	admin.GET("/115/open/qrcode/token", open115QRCodeToken)
	admin.POST("/115/open/qrcode/status", open115QRCodeStatus)
	admin.POST("/115/open/qrcode/result", open115QRCodeResult)
	admin.POST("/115/open/account/info", open115AccountInfo)
	admin.GET("/115/open/authorize_url", open115AuthorizeURL)
	admin.GET("/115/open/callback", open115Callback)

	admin.GET("/debug/115", getDebug115)
	admin.POST("/debug/115", setDebug115)

	deletions := admin.Group("/deletions/pending")
	deletions.GET("", listPendingDeletions)
	deletions.POST("/:id/restore", restorePendingDeletion)
	deletions.POST("/:id/purge", purgePendingDeletion)
	deletions.POST("/purge-due", purgeDuePendingDeletionsHandler)

	admin.GET("/discover/search", discoverMediaHandler)
	subs := admin.Group("/subscriptions")
	subs.GET("/health", getSubscriptionHealthHandler)
	subs.POST("/prepare", prepareSubscriptionHandler)
	subs.GET("/smart-memory", getSmartMemoryHandler)
	subs.PATCH("/smart-memory", updateSmartMemoryHandler)
	subs.GET("/candidates", listSubscriptionCandidatesHandler)
	subs.POST("/candidates/evaluate", evaluateSubscriptionCandidateHandler)
	subs.GET("", listSubscriptionsHandler)
	subs.POST("", createSubscriptionHandler)
	subs.GET("/:id", getSubscriptionDetailHandler)
	subs.PUT("/:id", updateSubscriptionHandler)
	subs.POST("/:id/pause", pauseSubscriptionHandler)
	subs.POST("/:id/resume", resumeSubscriptionHandler)
	subs.DELETE("/:id", deleteSubscriptionHandler)
	subs.POST("/:id/episode-floor", applyEpisodeFloorHandler)
	subs.GET("/:id/activities", listSubscriptionActivitiesHandler)

	subRules := admin.Group("/subscription-rules")
	subRules.GET("", listSubscriptionRuleSetsHandler)
	subRules.POST("", saveSubscriptionRuleSetHandler)
	subRules.PUT("/:id", saveSubscriptionRuleSetHandler)
	subRules.DELETE("/:id", deleteSubscriptionRuleSetHandler)

	admin.GET("/openapi.json", serveOpenAPISpec)
	admin.POST("/mcp", handleMCPEndpoint)
	admin.POST("/shortcut/token/rotate", rotateShortcutToken)
	admin.DELETE("/shortcut/token", revokeShortcutToken)
}

func registerTaskRoutes(group *gin.RouterGroup) {
	group.GET("/:type", listTasks)
	group.GET("/:type/status", getTaskStatus)
	group.GET("/:type/check", checkTaskReady)
	group.GET("/:type/progress", getTaskProgress)
	group.POST("/:type/:index/run", runTask)
	group.POST("/:type/:index/cancel", cancelIndexedTask)
	group.POST("/:type/cancel", cancelTask)
	group.DELETE("/:type/:index", deleteTask)
}
