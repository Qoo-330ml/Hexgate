package migrations

import (
	"github.com/Qoo-330ml/Hexgate/internal/database/migration"
)

func All() []migration.Migration {
	// 迁移版本号与历史保持一致；订阅/站点/下载器等已下线的功能不对应任何迁移。
	var all []migration.Migration
	all = append(all, v1InitialSchema()...)
	all = append(all, v2AddFileExtraIndexes()...)
	all = append(all, v3AddUploadRecordUploadType()...)
	all = append(all, v4AddApiRequestLogs()...)
	all = append(all, v5AddRemoteFolderCache()...)
	all = append(all, v6AddShareTransferSnapshots()...)
	all = append(all, v7AddOrganizerRecords()...)
	all = append(all, v8AddEmbyUserAccounts()...)
	all = append(all, v9AddIPLocationCache()...)
	all = append(all, v17RepairOrganizerRecordsSchema()...)
	all = append(all, v24AddEmbyShadowEpisodes()...)
	all = append(all, v26AddEmbyUserGroupsInvites()...)
	all = append(all, v29AddRemoteFileCache()...)
	all = append(all, v30RepairRemoteFileCacheSchema()...)
	all = append(all, v42AddEmbyUserExpiry()...)
	all = append(all, v43AddViewerBilling()...)
	all = append(all, v44AddEmbyInviteAccountExpiry()...)
	all = append(all, v45AddEmbyUserIPThreshold()...)
	all = append(all, v46AddEmbyRiskEvents()...)
	all = append(all, v48AddEconomy()...)
	all = append(all, v49AddEmbyClientCandidateIgnores()...)
	all = append(all, v50AddEmbyUserInviteQuota()...)
	all = append(all, v51AddEmbyUserProfiles()...)
	all = append(all, v52RemoveAffCodes()...)
	all = append(all, v56AddMediaPipelineJobs()...)
	all = append(all, v57AddOrganizerRemoteIdentity()...)
	all = append(all, v58AddSystemLogsQueryIndexes()...)
	all = append(all, v59RepairV48DataLoss()...)
	all = append(all, v60AddMovieClawEnhancements()...)
	return all
}
