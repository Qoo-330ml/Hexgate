# 115 网盘低请求 / 批量接口参考文档

本文档记录 Hexgate 中已接入的 115 网盘高吞吐、批量与低请求接口。

> **核心开发规范**
> 1. **优先复用本文档接口**：凡涉及 115 网盘资源读取、扫描、检索、监控或批量操作，**优先从本文档选取现有接口**，避免重复造轮子或退化为逐目录/逐文件请求。
> 2. **请求数最小化原则**：在满足功能与所需字段（如是否需要 `sha1`、`pick_code`、完整路径）的前提下，**总请求数越少越好**。
> 3. **遵守预算与优先级约束**：单账号默认每日 API 预算为 `0`（不限额度，仍统计当日请求数并保留 405/429 风控冷却）；若在配置中显式设置大于 `0` 的 `daily_budget`，后台任务会在达到 `70%` 时自动熔断以把余量留给播放 302 取链（见 `drivers/115/internal/p115/budget.go`），默认限速 `APIQPS = 1`（见 `drivers/115/plugin.go`）。后台批量任务务必标记 `WithBackgroundPriority(ctx)`。

---

## 一、场景选型速查（按请求数从少到多）

| 业务场景 | 推荐首选方案 | 请求数复杂度 | 需避免的反模式 |
| --- | --- | --- | --- |
| 增量感知全盘新增/移动/删除/改名 | `GET /behavior/detail`（`Driver115.Changes` / `list_changes`） | 通常 **1 次/轮**（单页 500 条） | 定期全量扫盘对比 |
| 扫描子树全部文件（需完整路径 + Size/PickCode/SHA1） | `downfolders`（5000/页）+ `/files?show_dir=0&limit=1150`（`walkFlatTreeEntriesWithType` / `list_flat_files`） | **⌈目录数/5000⌉ + ⌈文件数/1150⌉** | `ListFilesRecursive` 按目录逐个 BFS（目录多时请求爆炸） |
| 仅扫描子树下的视频文件（如纯视频 STRM） | 同上，额外传入 `type=4`（`ExportStrmDirTreeEntriesWithType` / `ListFlatFilesWithPathsWithType`） | **服务端先过滤**，显著少于全量分页 | 拉回 NFO/图片/字幕后再本地过滤 |
| 仅需整棵目录树的纯路径文本（不需 ID/SHA1/PickCode） | `POST/GET /files/export_dir`（`Driver115.ExportDirTree`） | **固定极少次**（与文件总量无关） | 逐目录递归列出仅为了拿文件名路径 |
| 多级目录路径转 CID | `GET /files/getid`（`Driver115.GetDirByPath` / `get_dir_by_path`） | **≤ 1 次**（命中 `dirCache` 为 **0 次**） | 按 `/` 拆分路径逐层 `ListFiles` |
| 已知 PickCode 求数字 FileID | 本地解码 `pickCodeToID` / `pickCodeToIDString` | **0 次** | 调搜索或详情接口反查 |
| 按关键词/类型/后缀跨目录检索 | `GET /files/search`（`limit=1150`） | **1 次/1150 条** | 自己扫目录再本地匹配 |
| 查看目录内递归文件总数、目录总数与祖先路径链 | `GET /category/get`（`Driver115.Stat`） | **1 次** | 递归扫盘统计数量或逐级向上查父目录 |
| 预览/选集 115 分享链接内容 | `GET 115cdn.com/webapi/share/snap`（`limit=1000`） | **⌈条目数/1000⌉**（免转存） | 先全量转存再扫盘删不需要的文件 |
| 列出单个大目录（单层） | `GET /files?show_dir=1&limit=1150`（`ListWithLimit(..., 1150)`） | **⌈子项数/1150⌉** | 使用默认 `List()`（`limit=56` 翻页多 20 倍） |
| 查询全盘容量与登录设备 | `GET /files/index_info`（`Driver115.GetSpaceInfo`） | **1 次** | 多次分散查询 |
| 批量移动/复制/删除/重命名/转存/离线 | 对应批量接口一次传多 ID / 多 URL | **1 次/批** | 循环单条调用 |

---

## 二、高吞吐 / 批量读取接口明细

### 1. 全量递归扫描主力

#### 1.1 目录树结构扁平拉取：`GET https://proapi.115.com/app/chrome/downfolders`
- **单次规模**：`per_page=5000`（按 `page=1,2...` 翻页，靠 `data.has_next_page` 结束）。
- **递归能力**：是，传入根目录 `pickcode` 即可递归拉出该目录下**全部子目录**。
- **返回核心字段**：`fid`（目录 ID）、`fn`（目录名）、`pid`（父目录 ID）。
- **Hexgate 封装**：`Driver115.downloadDirFolders` → `buildDirPathResolver`（本地 O(N) 还原任意 `cid` 的完整路径）。
- **代码位置**：`drivers/115/internal/p115/driver.go`（`downloadDirFolders`、`walkDownloadDirPages`、`buildDirPathResolver`）。

#### 1.2 子树文件扁平分页列表：`GET https://webapi.115.com/files`（`show_dir=0`）
- **单次规模**：`limit=1150`（`sdk.MaxDirPageLimit = 1150`）。
- **递归能力**：是，设置 `show_dir=0` 后直接扁平分页返回目标 `cid` 下的**所有层级子孙文件**。
- **服务端过滤**：支持传 `type` 参数（如 `type=4` 仅视频，对应 `1:目录 2:文档 3:图片 4:视频 5:音频 6:压缩包`），在 115 服务端分页前剔除无关文件，进一步降低请求数。
- **返回核心字段**：天然包含完整元数据——`fid`、`cid`（直属父目录 ID）、`n`（文件名）、`s`（大小）、`pc`（PickCode）、`sha`（SHA1）、创建/修改时间、缩略图。
- **最佳组合**：与 `downfolders` 组合（`walkFlatTreeEntriesWithType`），可在极少请求内同时拿到**完整路径 + 完整元数据**，无需任何逐文件补齐请求。
- **Hexgate 封装 / Action**：
  - SDK：`Pan115Client.ListFlatPage`、`Pan115Client.ListFlatPageWithType`（`drivers/115/internal/p115/sdk/dir.go`）
  - 驱动：`ExportStrmDirTreeEntriesWithType`、`ExportDirTreeEntries`、`ListFlatFilesWithPathsWithType`、`WalkDownloadDirEntries`、`ListFilesByDirPickCode`（`drivers/115/internal/p115/driver.go`）
  - 插件 Action：`list_flat_files`、`export_strm_dir_tree`、`walk_download_dir`（`drivers/115/actions.go`）

#### 1.3 子树文件下载器通道（备用）：`GET https://proapi.115.com/app/chrome/downfiles`
- **单次规模**：`per_page=5000`。
- **递归能力**：是，按根目录 `pickcode` 递归返回全部子孙文件。
- **返回核心字段与限制**：返回 `fid`、`pid`、`pc`、`fs`（大小）等，但部分场景下缺少 `fn`（文件名）或 `sha1`。当触发 `fillDownloadDirFileNames` 调用 `POST https://webapi.115.com/files/file` 补齐时会退化为 **O(N) 逐文件请求**。
- **使用原则**：**仅作 `show_dir=0` 扁平方案失败时的降级回退**，新代码不要将其作为首选。
- **代码位置**：`drivers/115/internal/p115/driver.go`（`downloadDirFiles`、`walkDownloadDirFiles`、`fillDownloadDirFileNames`）。

#### 1.4 服务端异步目录树导出：`POST / GET https://webapi.115.com/files/export_dir`
- **单次规模**：全量导出，请求数与文件总数无关（1 次 `POST` 触发 + 轮询 `GET ?export_id=...` + 1 次下载目录树文件 + 1 次删除临时文件）。
- **递归能力**：是，导出整棵子树。
- **返回核心字段与限制**：导出结果为纯文本目录树（UTF-16/UTF-8），**仅包含目录与文件的完整层级路径**，不含 `fid`、`pick_code`、`size`、`sha1`。
- **适用场景**：只需要路径存在性比对（如上传前批量检查云端是否已存在），或作为完整导出的最后兜底；若需要完整元数据，优先直接走 `downfolders + show_dir=0`。
- **Hexgate 封装**：`Driver115.ExportDirTree`、`httpExportDir`、`httpGetExportDirStatus`（`drivers/115/internal/p115/driver.go`）。

---

### 2. 增量感知与跨目录检索

#### 2.1 全账号操作动态增量流：`GET https://webapi.115.com/behavior/detail`
- **单次规模**：`limit=500`，单次增量拉取最多翻 10 页（最多 `5000` 条事件）；初始化游标仅需 `limit=1`（1 次请求）。
- **覆盖范围**：全账号实时变更流（新事件在前），覆盖上传（1/2）、转存（14）、复制文件（23）、移动（5/6）、删除（22）、新建/复制目录（17/18）、目录/文件重命名（20/24）。
- **返回核心字段**：`id`（事件游标）、`type`、`file_id`、`parent_id`、`file_name`、`pick_code`、`sha1`、`update_time`。
- **适用场景**：增量同步首选（STRM 增量更新、HexPool 增量发布），1 次请求即可获知全盘近期变动，避免高频全量扫盘。
- **Hexgate 封装 / Action**：
  - SDK：`Pan115Client.GetBehaviorDetail`（`drivers/115/internal/p115/sdk/behavior.go`）
  - 驱动：`Driver115.Changes`（`drivers/115/internal/p115/behavior.go`）
  - 插件 Action：`list_changes`（`drivers/115/actions.go`）

#### 2.2 递归条件搜索：`GET https://webapi.115.com/files/search`
- **单次规模**：驱动层调用统一使用 `limit=1150`（SDK 默认值仅 30，调用时务必显式传大 limit）。
- **过滤能力**：支持 `cid`（限定子树）、`search_value`（关键词）、`type`（文件类型）、`suffix`（扩展名）、`date`、`star`、`pick_code`、`source` 等服务端筛选。
- **返回核心字段**：完整 `FileInfo`（`fid`、`cid`、`n`、`s`、`sha`、`pc`、时间、缩略图等）。
- **注意事项**：搜索索引对刚上传的文件可能存在短暂延迟，或对复杂标点文件名分词不命中，精确校验单文件存在时需按需回退单次父目录列表。
- **Hexgate 封装**：`Pan115Client.Search`（`drivers/115/internal/p115/sdk/search.go`）、`Driver115.Search` / `Driver115.ListFilesSearch`（`drivers/115/internal/p115/driver.go`）。

---

### 3. 分享快照、单层列表与聚合统计

#### 3.1 分享链接目录快照：`GET https://115cdn.com/webapi/share/snap`
- **单次规模**：Hexgate 默认 `limit=1000`（单目录上限读至 `10000` 条）。
- **返回核心字段**：分享链接内单层目录的文件/文件夹列表（`fid`、`cid`、`fn`、`fs`、`sha` 等），无需转存即可获取清单供筛选。
- **Hexgate 封装 / Action**：`Pan115Client.GetShareSnap`（`drivers/115/internal/p115/sdk/share.go`）、`getShareSnapAllPages` / `share_list`（`drivers/115/actions.go`）。

#### 3.2 单层目录列表：`GET https://webapi.115.com/files`（`show_dir=1`）
- **单次规模**：**`List()` 默认仅 `56` 条/页（`sdk.FileListLimit = 56`）**，而 `ListWithLimit(dirID, 1150)` / `ListPage` 最高支持 **`1150` 条/页（`sdk.MaxDirPageLimit`）**。
- **使用原则**：预期目录项超过 56 个时，务必使用 `ListWithLimit(ctx, dirID, 1150)` 或 `ListPage` 并指定大 `limit`，减少翻页次数。
- **代码位置**：`drivers/115/internal/p115/sdk/dir.go`、`drivers/115/internal/p115/sdk/option.go`。

#### 3.3 目录统计与祖先路径聚合：`GET https://webapi.115.com/category/get`
- **单次规模**：1 次请求。
- **返回核心字段**：目标目录递归统计的 `file_count`（总文件数）、`folder_count`（总子目录数）、自身 `pick_code`/`sha1`，以及从根到当前目录的完整祖先链路 `paths`（`Parents`）。
- **Hexgate 封装**：`Pan115Client.Stat`（`drivers/115/internal/p115/sdk/op.go`）、`Driver115.Stat`（`drivers/115/internal/p115/driver.go`）。

#### 3.4 路径直转目录 ID：`GET https://webapi.115.com/files/getid`
- **单次规模**：1 次请求解析任意深度的目录路径（如 `/媒体库/电影/2025`）为 `cid`，并写入内存缓存 `dirCache`（后续命中为 0 请求）。
- **Hexgate 封装 / Action**：`Pan115Client.DirName2CID`（`drivers/115/internal/p115/sdk/dir.go`）、`Driver115.GetDirByPath`（`drivers/115/internal/p115/driver.go`）、`get_dir_by_path`（`drivers/115/actions.go`）。

#### 3.5 全盘容量与登录设备汇总：`GET https://webapi.115.com/files/index_info`
- **单次规模**：1 次请求同时返回总空间、已用空间、剩余空间及登录设备列表。
- **Hexgate 封装**：`Pan115Client.GetInfo`（`drivers/115/internal/p115/sdk/info.go`）、`Driver115.GetSpaceInfo`（`drivers/115/internal/p115/driver.go`）。

#### 3.6 离线任务与回收站分页列表
- **离线任务**：`POST https://lixian.115.com/lixian/?ct=lixian&ac=task_lists`（`ListOfflineTask` / `offline_list`，`drivers/115/internal/p115/sdk/offline.go`）。
- **回收站**：`GET https://webapi.115.com/rb`（`ListRecycleBin`，按 `offset`/`limit` 批量拉取，`drivers/115/internal/p115/sdk/recylcle.go`）。

---

## 三、批量写操作与零请求本地能力

### 1. 批量写操作（避免循环单条调用）
以下接口均原生支持单次请求传入多个目标 ID / URL，批量变更时应合并为单次或分批提交：

| 操作 | 115 端点 | 封装方法 | 代码位置 |
| --- | --- | --- | --- |
| 批量删除 | `POST https://webapi.115.com/rb/delete` | `Delete(ctx, fileIDs...)` | `sdk/op.go` |
| 批量移动 | `POST https://webapi.115.com/files/move` | `Move(ctx, dstDirID, fileIDs...)` | `sdk/op.go` |
| 批量复制 | `POST https://webapi.115.com/files/copy` | `Copy(ctx, dstDirID, fileIDs...)` | `sdk/op.go` |
| 批量重命名 | `POST https://webapi.115.com/files/batch_rename` | `BatchRename(ctx, map[id]newName)` | `sdk/op.go` |
| 批量分享转存 | `POST https://webapi.115.com/share/receive` | `ShareReceive(ctx, ..., fileIDs...)` | `sdk/share.go` |
| 批量添加离线 | `POST https://lixian.115.com/lixianssp/?ac=add_task_urls` | `AddOfflineTaskURIs(uris, saveDirID)` | `sdk/offline.go` |
| 批量删除离线 | `POST https://lixian.115.com/lixian/?ct=lixian&ac=task_del` | `DeleteOfflineTasks(hashes, deleteFiles)` | `sdk/offline.go` |
| 批量还原/清理回收站 | `POST /rb/revert` · `POST /rb/clean` | `RevertRecycleBin` / `CleanRecycleBin` | `sdk/recylcle.go` |

### 2. 零请求本地转换与内存缓存
- **`pickCodeToID` / `pickCodeToIDString`**（`drivers/115/internal/p115/driver.go`）：可在本地直接把 115 `pick_code` 解码为数字 `file_id`，无需发起任何网络请求。
- **`dirCache` / `dirPickCodeCache`**（`Driver115` 内部）：缓存 `路径 -> cid` 与 `dirID -> pickCode`，避免重复调用 `files/getid` 和 `files/get_info`。

---

## 四、关于 115 开放平台（`p115open`）的现状说明

`drivers/115/internal/p115open/driver.go` 中虽已预定义 `/open/ufile/files`、`/open/ufile/search` 等端点常量，但当前 `instance115Open`（`drivers/115/instance.go`）实际仅实现了 `GET https://proapi.115.com/open/user/info`（用户信息与容量查询）。涉及目录浏览、扁平扫描、增量动态与检索的能力均走 Cookie 驱动（`p115`）。
