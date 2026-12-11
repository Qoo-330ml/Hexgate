package server

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
	"github.com/Qoo-330ml/Hexgate/internal/notification"
	"github.com/Qoo-330ml/Hexgate/internal/strm"
)

func TestProjectIconURLUsesPublicHost(t *testing.T) {
	got := projectIconURL(&gcfg.Config{
		System: gcfg.SystemConfig{PublicHost: "https://hexgate.example.com/"},
	})
	want := "https://hexgate.example.com/icons.png"
	if got != want {
		t.Fatalf("projectIconURL() = %q, want %q", got, want)
	}
}

func TestProjectIconURLFallsBackToHostAndServerPort(t *testing.T) {
	oldPort := serverPort
	serverPort = 2084
	defer func() { serverPort = oldPort }()

	got := projectIconURL(&gcfg.Config{
		System: gcfg.SystemConfig{Host: "192.168.1.10"},
	})
	want := "http://192.168.1.10:2084/icons.png"
	if got != want {
		t.Fatalf("projectIconURL() = %q, want %q", got, want)
	}
}

func TestDefaultNotificationImageURLUsesPublicHost(t *testing.T) {
	got := defaultNotificationImageURL(&gcfg.Config{
		System: gcfg.SystemConfig{PublicHost: "https://hexgate.example.com/"},
	})
	want := "https://hexgate.example.com/notification-default.png"
	if got != want {
		t.Fatalf("defaultNotificationImageURL() = %q, want %q", got, want)
	}
}

func TestApplyDefaultNotificationImagePreservesProvidedImage(t *testing.T) {
	msg := notification.Message{Image: "https://example.com/poster.jpg"}
	applyDefaultNotificationImage(&gcfg.Config{
		System: gcfg.SystemConfig{PublicHost: "https://hexgate.example.com"},
	}, &msg)
	if msg.Image != "https://example.com/poster.jpg" {
		t.Fatalf("Image = %q, want provided image", msg.Image)
	}
}

func TestApplyDefaultNotificationImageUsesDefaultWhenEmpty(t *testing.T) {
	msg := notification.Message{}
	applyDefaultNotificationImage(&gcfg.Config{
		System: gcfg.SystemConfig{PublicHost: "https://hexgate.example.com"},
	}, &msg)
	want := "https://hexgate.example.com/notification-default.png"
	if msg.Image != want {
		t.Fatalf("Image = %q, want %q", msg.Image, want)
	}
}

func TestShouldNotifySystemLogSkipsConfigSave(t *testing.T) {
	if shouldNotifySystemLog("success", "config", "配置已保存") {
		t.Fatal("config save log should not send notification")
	}
}

func TestShouldNotifySystemLogSkipsDownloadCompleteOrganizerTrigger(t *testing.T) {
	if shouldNotifySystemLog("success", "organizer", "下载完成，已触发本地整理 [整理任务 #2]：Blossoms") {
		t.Fatal("download-complete organizer trigger should not send notification")
	}
}

func TestShouldNotifySystemLogKeepsOtherSuccessAndErrors(t *testing.T) {
	tests := []struct {
		level    string
		category string
		message  string
	}{
		{level: "success", category: "strm", message: "STRM 生成完成"},
		{level: "error", category: "config", message: "配置保存失败"},
	}
	for _, tt := range tests {
		if !shouldNotifySystemLog(tt.level, tt.category, tt.message) {
			t.Fatalf("shouldNotifySystemLog(%q, %q, %q) = false, want true", tt.level, tt.category, tt.message)
		}
	}
}

func TestShouldNotifySystemLogSkipsNonTerminalLevels(t *testing.T) {
	if shouldNotifySystemLog("info", "strm", "任务已启动") {
		t.Fatal("info log should not send notification")
	}
}

func TestNotificationEventForSystemLog(t *testing.T) {
	tests := []struct {
		category string
		message  string
		want     string
	}{
		{category: "strm", want: "strm"},
		{category: "organizer", want: "organizer"},
		{category: "upload", want: "upload"},
		{category: "115open", want: "account"},
		{category: "emby", want: "emby"},
		{category: "auth", message: "管理员 admin 登录成功", want: "account"},
		{category: "server", want: "system"},
	}
	for _, tt := range tests {
		if got := notificationEventForSystemLog(tt.category, tt.message); got != tt.want {
			t.Fatalf("notificationEventForSystemLog(%q, %q) = %q, want %q", tt.category, tt.message, got, tt.want)
		}
	}
}

func TestNotificationEventAllowed(t *testing.T) {
	if !notificationEventAllowed([]string{"strm"}, "strm") {
		t.Fatal("selected event should be allowed")
	}
	if notificationEventAllowed([]string{"strm"}, "organizer") {
		t.Fatal("unselected event should be skipped")
	}
	if !notificationEventAllowed(nil, "organizer") {
		t.Fatal("nil event list keeps legacy allow-all behavior")
	}
	if notificationEventAllowed([]string{}, "organizer") {
		t.Fatal("explicit empty event list should skip all events")
	}
}

func TestNotificationEventForEmbyEvent(t *testing.T) {
	if got := notificationEventForEmbyEvent("playback.pause"); got != "playback" {
		t.Fatalf("notificationEventForEmbyEvent(playback.pause) = %q, want playback", got)
	}
	if got := notificationEventForEmbyEvent("library.new"); got != "emby" {
		t.Fatalf("notificationEventForEmbyEvent(library.new) = %q, want emby", got)
	}
}

func TestFormatSystemLogNotificationFormatsOrganizerCompletion(t *testing.T) {
	msg := formatSystemLogNotification("success", "organizer", "识别整理任务 #0 (识别整理) 完成 | 来源=未整理/测试 | 电影目标=video/每日更新/movie | 剧集目标=video/每日更新/tv | 共处理=111 | 重命名=115 | 移动=4 | 未处理=0 | 跳过=0 | 失败=0 | 耗时=1m28.222s")

	if msg.Title != "✅ 识别整理完成 · 识别整理" {
		t.Fatalf("title = %q", msg.Title)
	}
	want := "📂 来源：未整理/测试\n🎯 目标：电影 video/每日更新/movie / 剧集 video/每日更新/tv\n📊 处理：111 个 · 重命名 115 · 移动 4\n⚠️ 结果：未处理 0 · 跳过 0 · 失败 0\n⏱️ 耗时：1m28.222s"
	if msg.Content != want {
		t.Fatalf("content = %q, want %q", msg.Content, want)
	}
}

func TestFormatSystemLogNotificationFormatsLocalOrganizerCompletion(t *testing.T) {
	msg := formatSystemLogNotification("success", "organizer", "本地整理任务 #1 (整理任务 #2) 完成 | 来源=/media/downloads/video | 方式=硬链接 | 电影=0 | 剧集=65 | 成功=0 | 跳过=514 | 失败=0 | 耗时=25.043s")

	if msg.Title != "✅ 本地整理完成 · 整理任务 #2" {
		t.Fatalf("title = %q", msg.Title)
	}
	want := "📂 来源：/media/downloads/video\n🔧 方式：硬链接\n🎬 媒体：电影 0 · 剧集 65\n⚠️ 结果：成功 0 · 跳过 514 · 失败 0\n⏱️ 耗时：25.043s"
	if msg.Content != want {
		t.Fatalf("content = %q, want %q", msg.Content, want)
	}
}

func TestFormatSystemLogNotificationFormatsManualLocalOrganizerCompletion(t *testing.T) {
	msg := formatSystemLogNotification("success", "organizer", "手动本地整理任务 #1 (整理任务 #2) 完成 | 方式=复制 | 电影=1 | 剧集=0 | 成功=1 | 跳过=0 | 失败=0 | 耗时=2s")

	want := "🔧 方式：复制\n🎬 媒体：电影 1 · 剧集 0\n⚠️ 结果：成功 1 · 跳过 0 · 失败 0\n⏱️ 耗时：2s"
	if msg.Title != "✅ 本地整理完成 · 整理任务 #2" || msg.Content != want {
		t.Fatalf("message = %#v, want title %q and content %q", msg, "✅ 本地整理完成 · 整理任务 #2", want)
	}
}

func TestFormatSystemLogNotificationFormatsStrmCompletion(t *testing.T) {
	msg := formatSystemLogNotification("success", "strm", "STRM 生成任务 #0 (每日更新) 完成 | 来源=video/每日更新 | 输出=/strm/每日更新 | 媒体=3335 | 新增=3322 | 覆盖=0 | 跳过=13 | 失败=0 | 耗时=1m2.723s")

	if msg.Title != "✅ 媒体链接完成 · 每日更新" {
		t.Fatalf("title = %q", msg.Title)
	}
	want := "📂 来源：video/每日更新\n📦 输出：/strm/每日更新\n🎬 媒体：3335 个 · 新增 3322 · 覆盖 0\n⚠️ 结果：跳过 13 · 失败 0\n⏱️ 耗时：1m2.723s"
	if msg.Content != want {
		t.Fatalf("content = %q, want %q", msg.Content, want)
	}
}

func TestFormatSystemLogNotificationFormatsStrmMovieTree(t *testing.T) {
	meta := strmCompletionMetadata{
		MediaType: "movie",
		Written: []strm.WrittenStrm{
			{SourcePath: "/阿里云盘/电影/2024/沙丘2 (2024).mkv", StrmRelPath: "电影/2024/沙丘2 (2024).strm"},
			{SourcePath: "/阿里云盘/电影/2024/头脑特工队2 (2024).mp4", StrmRelPath: "电影/2024/头脑特工队2 (2024).strm"},
		},
	}
	msg := formatSystemLogNotificationWithMetadata("success", "strm", "STRM 生成任务 #0 (每日更新) 完成 | 来源=video/每日更新 | 输出=/strm/每日更新 | 媒体=2 | 新增=2 | 覆盖=0 | 跳过=0 | 失败=0 | 耗时=1s", meta)

	wantTree := "📁 电影\n└── 📁 2024\n    ├── 📄 头脑特工队2 (2024).strm\n    │   网盘路径：/阿里云盘/电影/2024/头脑特工队2 (2024).mp4\n    └── 📄 沙丘2 (2024).strm\n        网盘路径：/阿里云盘/电影/2024/沙丘2 (2024).mkv"
	if !strings.Contains(msg.Content, wantTree) {
		t.Fatalf("content = %q, want tree %q", msg.Content, wantTree)
	}
}

func TestFormatSystemLogNotificationUsesConfiguredStrmMediaType(t *testing.T) {
	meta := strmCompletionMetadata{
		MediaType: "tv",
		Written: []strm.WrittenStrm{
			{SourcePath: "/阿里云盘/追剧/庆余年/Season 01/S01E01.mkv", StrmRelPath: "追剧/庆余年/Season 01/S01E01.strm"},
			{SourcePath: "/阿里云盘/追剧/庆余年/Season 01/S01E02.mkv", StrmRelPath: "追剧/庆余年/Season 01/S01E02.strm"},
		},
	}
	msg := formatSystemLogNotificationWithMetadata("success", "strm", "STRM 生成任务 #0 (每日更新) 完成 | 来源=video/每日更新 | 输出=/strm/每日更新 | 媒体=2 | 新增=2 | 覆盖=0 | 跳过=0 | 失败=0 | 耗时=1s", meta)

	wantTree := "📁 追剧\n└── 📁 庆余年\n    └── 📁 Season 01\n        ├── 📄 S01E01.strm\n        └── 📄 S01E02.strm\n        网盘路径：/阿里云盘/追剧/庆余年/Season 01"
	if !strings.Contains(msg.Content, wantTree) {
		t.Fatalf("content = %q, want tree %q", msg.Content, wantTree)
	}
}

func TestFormatSystemLogNotificationFormatsLargeMovieSummary(t *testing.T) {
	meta := strmCompletionMetadata{
		MediaType: "movie",
		Written: []strm.WrittenStrm{
			{SourcePath: "/阿里云盘/电影/2024/年会不能停！(2024).mkv", StrmRelPath: "电影/2024/年会不能停！(2024).strm"},
			{SourcePath: "/阿里云盘/电影/2024/飞驰人生2 (2024).mkv", StrmRelPath: "电影/2024/飞驰人生2 (2024).strm"},
			{SourcePath: "/阿里云盘/电影/2024/热辣滚烫 (2024).mkv", StrmRelPath: "电影/2024/热辣滚烫 (2024).strm"},
			{SourcePath: "/阿里云盘/电影/2024/沙丘2 (2024).mkv", StrmRelPath: "电影/2024/沙丘2 (2024).strm"},
		},
	}
	msg := formatSystemLogNotificationWithMetadata("success", "strm", "STRM 生成任务 #0 (每日更新) 完成 | 来源=video/每日更新 | 输出=/strm/每日更新 | 媒体=4 | 新增=4 | 覆盖=0 | 跳过=0 | 失败=0 | 耗时=1s", meta)

	for _, want := range []string{"📁 电影", "年会不能停！(2024)", "飞驰人生2 (2024)", "热辣滚烫 (2024)", "沙丘2 (2024)"} {
		if !strings.Contains(msg.Content, want) {
			t.Fatalf("content = %q, missing %q", msg.Content, want)
		}
	}
	if strings.Contains(msg.Content, "网盘路径") {
		t.Fatalf("large movie summary should not include source paths: %q", msg.Content)
	}
}

func TestFormatSystemLogNotificationFormatsStrmTVTree(t *testing.T) {
	meta := strmCompletionMetadata{
		MediaType: "tv",
		Written: []strm.WrittenStrm{
			{SourcePath: "/阿里云盘/剧集/庆余年/Season 01/S01E01.mkv", StrmRelPath: "剧集/庆余年/Season 01/S01E01.strm"},
			{SourcePath: "/阿里云盘/剧集/庆余年/Season 01/S01E02.mkv", StrmRelPath: "剧集/庆余年/Season 01/S01E02.strm"},
		},
	}
	msg := formatSystemLogNotificationWithMetadata("success", "strm", "STRM 生成任务 #0 (每日更新) 完成 | 来源=video/每日更新 | 输出=/strm/每日更新 | 媒体=2 | 新增=2 | 覆盖=0 | 跳过=0 | 失败=0 | 耗时=1s", meta)

	wantTree := "📁 剧集\n└── 📁 庆余年\n    └── 📁 Season 01\n        ├── 📄 S01E01.strm\n        └── 📄 S01E02.strm\n        网盘路径：/阿里云盘/剧集/庆余年/Season 01"
	if !strings.Contains(msg.Content, wantTree) {
		t.Fatalf("content = %q, want tree %q", msg.Content, wantTree)
	}
}

func TestFormatSystemLogNotificationCompactsLongTVSeason(t *testing.T) {
	var written []strm.WrittenStrm
	for i := 1; i <= 12; i++ {
		written = append(written, strm.WrittenStrm{
			SourcePath:  "/阿里云盘/剧集/庆余年/Season 01/S01E" + twoDigits(i) + ".mkv",
			StrmRelPath: "剧集/庆余年/Season 01/S01E" + twoDigits(i) + ".strm",
		})
	}
	meta := strmCompletionMetadata{MediaType: "tv", Written: written}
	msg := formatSystemLogNotificationWithMetadata("success", "strm", "STRM 生成任务 #0 (每日更新) 完成 | 来源=video/每日更新 | 输出=/strm/每日更新 | 媒体=12 | 新增=12 | 覆盖=0 | 跳过=0 | 失败=0 | 耗时=1s", meta)

	for _, want := range []string{"📄 S01E01.strm", "📄 S01E02.strm", "📄 S01E03.strm", "├── ...", "📄 S01E12.strm"} {
		if !strings.Contains(msg.Content, want) {
			t.Fatalf("content = %q, missing %q", msg.Content, want)
		}
	}
	if strings.Contains(msg.Content, "S01E08.strm") {
		t.Fatalf("long tv season should compact middle episodes: %q", msg.Content)
	}
}

func twoDigits(n int) string {
	return fmt.Sprintf("%02d", n)
}

func TestFormatSystemLogNotificationFormatsUploadCompletion(t *testing.T) {
	msg := formatSystemLogNotification("success", "upload", "上传任务 #0 (每日上传) 完成 | 本地=/downloads | 远程=/115/uploads | 总计=20 | 上传=18 | 跳过=2 | 失败=0 | 耗时=12.345s")

	if msg.Title != "✅ 上传完成 · 每日上传" {
		t.Fatalf("title = %q", msg.Title)
	}
	want := "📁 本地：/downloads\n☁️ 远程：/115/uploads\n📊 文件：总计 20 · 上传 18 · 跳过 2\n⚠️ 结果：失败 0\n⏱️ 耗时：12.345s"
	if msg.Content != want {
		t.Fatalf("content = %q, want %q", msg.Content, want)
	}
}

func TestFormatSystemLogNotificationFormatsUploadFailure(t *testing.T) {
	msg := formatSystemLogNotification("error", "upload", "上传任务 #1 (失败上传) 完成但有失败 | 本地=/downloads | 远程=/115/uploads | 总计=3 | 上传=2 | 跳过=0 | 失败=1 | 耗时=5s | 失败文件=a.mkv(网络错误)")

	if msg.Title != "❌ 上传有失败 · 失败上传" {
		t.Fatalf("title = %q", msg.Title)
	}
	want := "📁 本地：/downloads\n☁️ 远程：/115/uploads\n📊 文件：总计 3 · 上传 2 · 跳过 0\n⚠️ 结果：失败 1\n⏱️ 耗时：5s\n❌ 失败文件：a.mkv(网络错误)"
	if msg.Content != want {
		t.Fatalf("content = %q, want %q", msg.Content, want)
	}
}

func TestFormatSystemLogNotificationFormatsShareTransferCompletion(t *testing.T) {
	msg := formatSystemLogNotification("success", "organizer", "分享转存完成 | 分享码=abc123 | 保存目录=未整理/测试 | 请求接收=2 | 实际接收=2 | 识别整理任务=0 | STRM任务=[0 1] | 自动整理=true | 自动STRM=false")

	if msg.Title != "✅ 分享转存完成" {
		t.Fatalf("title = %q", msg.Title)
	}
	want := "🔗 分享码：abc123\n📁 保存目录：未整理/测试\n📥 接收：请求 2 · 实际 2\n⚙️ 后续：整理任务 #0（自动） · STRM [0 1]（不自动）"
	if msg.Content != want {
		t.Fatalf("content = %q, want %q", msg.Content, want)
	}
}

func TestFormatSystemLogNotificationFormatsShareTransferAlreadyReceived(t *testing.T) {
	msg := formatSystemLogNotification("success", "organizer", "分享转存已存在 | 分享码=abc123 | 保存目录=未整理/测试 | 请求接收=2 | 实际接收=0 | 识别整理任务=0 | STRM任务=[] | 自动整理=false | 自动STRM=false")

	if msg.Title != "♻️ 分享转存已存在" {
		t.Fatalf("title = %q", msg.Title)
	}
}

func TestFormatSystemLogNotificationFormatsPostShareFailures(t *testing.T) {
	msg := formatSystemLogNotification("error", "organizer", "分享转存后识别整理失败: 任务不存在")
	if msg.Title != "❌ 分享后整理失败" || msg.Content != "⚠️ 错误：任务不存在" {
		t.Fatalf("organizer message = %#v", msg)
	}

	msg = formatSystemLogNotification("error", "strm", "分享转存后 STRM 生成失败: 没有匹配任务")
	if msg.Title != "❌ 分享后媒体链接失败" || msg.Content != "⚠️ 错误：没有匹配任务" {
		t.Fatalf("strm message = %#v", msg)
	}
}

func TestFormatSystemLogNotificationKeepsGenericMessage(t *testing.T) {
	msg := formatSystemLogNotification("success", "115", "签到成功")

	if msg.Title != "✅ 网盘签到" || msg.Content != "签到成功" {
		t.Fatalf("message = %#v", msg)
	}
}

func TestFormatSystemLogNotificationUsesChineseCategoryTitles(t *testing.T) {
	tests := []struct {
		category string
		want     string
	}{
		{category: "organizer", want: "✅ 整理"},
		{category: "unknown_category", want: "✅ 系统通知"},
	}
	for _, tt := range tests {
		t.Run(tt.category, func(t *testing.T) {
			msg := formatSystemLogNotification("success", tt.category, "操作完成")
			if msg.Title != tt.want || msg.Content != "操作完成" {
				t.Fatalf("message = %#v, want title %q", msg, tt.want)
			}
		})
	}
}

func TestFormatIntAddsThousandsSeparators(t *testing.T) {
	tests := []struct {
		input int
		want  string
	}{
		{0, "0"},
		{1, "1"},
		{999, "999"},
		{1000, "1,000"},
		{5311, "5,311"},
		{1234567, "1,234,567"},
		{100000000, "100,000,000"},
	}
	for _, tt := range tests {
		if got := formatInt(tt.input); got != tt.want {
			t.Fatalf("formatInt(%d) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestFormatEmbyShadowNotification(t *testing.T) {
	tests := []struct {
		name    string
		message string
		want    notification.Message
	}{
		{
			name:    "full sync with stale",
			message: "Emby 影子库全量同步完成 (定时)：读取 5311 集，入库 5200 集，清理 42 集",
			want:    notification.Message{Title: "📺 影子媒体库", Content: "扫描5,311集、新增5,200集、清理42集"},
		},
		{
			name:    "incremental sync with stale",
			message: "Emby 影子库增量同步完成 (定时)：读取 1500 集，入库 1200 集，清理 0 集",
			want:    notification.Message{Title: "📺 影子媒体库", Content: "扫描1,500集、新增1,200集、清理0集"},
		},
		{
			name:    "manual full sync",
			message: "Emby 影子库手动全量同步完成：读取 1500 集，入库 1200 集，清理 50 集",
			want:    notification.Message{Title: "📺 影子媒体库", Content: "扫描1,500集、新增1,200集、清理50集"},
		},
		{
			name:    "subscription sync without stale",
			message: "订阅 [权力的游戏] Emby 影子库同步完成 (查看入库状态)：读取 100 集，入库 80 集",
			want:    notification.Message{Title: "📺 影子媒体库", Content: "扫描100集、新增80集、清理0集"},
		},
		{
			name:    "subscription sync no reason",
			message: "订阅 [权力的游戏] Emby 影子库同步完成：读取 100 集，入库 80 集",
			want:    notification.Message{Title: "📺 影子媒体库", Content: "扫描100集、新增80集、清理0集"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg, ok := formatEmbyShadowNotification(tt.message)
			if !ok {
				t.Fatalf("formatEmbyShadowNotification(%q) returned false", tt.message)
			}
			if msg.Title != tt.want.Title || msg.Content != tt.want.Content {
				t.Fatalf("formatEmbyShadowNotification(%q) = {%q, %q}, want {%q, %q}",
					tt.message, msg.Title, msg.Content, tt.want.Title, tt.want.Content)
			}
		})
	}
}

func TestFormatEmbyShadowNotificationReturnsFalseForNonMatching(t *testing.T) {
	msg, ok := formatEmbyShadowNotification("Emby 同步失败：连接超时")
	if ok {
		t.Fatalf("expected false, got msg=%#v", msg)
	}
}

func TestFormatSystemLogNotificationEmbyShadowCallsCustomFormatter(t *testing.T) {
	msg := formatSystemLogNotification("success", "emby", "Emby 影子库全量同步完成 (定时)：读取 5311 集，入库 5200 集，清理 42 集")
	if msg.Title != "📺 影子媒体库" || msg.Content != "扫描5,311集、新增5,200集、清理42集" {
		t.Fatalf("message = %#v", msg)
	}
}

func TestFormatBanSuccessNotification(t *testing.T) {
	content := "用户：test\n原因：同一账号在不同 IP 同时播放\n结果：封禁成功"
	msg := formatSystemLogNotification("error", "ban", content)
	if msg.Title != "🚫 已封禁用户" || msg.Content != content {
		t.Fatalf("notification = %#v", msg)
	}
}

func TestShouldNotifySystemLogSkipsServerStartup(t *testing.T) {
	if shouldNotifySystemLog("success", "server", "管理服务器启动在 0.0.0.0:2084") {
		t.Fatal("server startup log should not send notification")
	}
}

func TestShouldNotifySystemLogSkipsUnchangedEmbyShadowSync(t *testing.T) {
	message := "Emby 影子库增量同步完成 (定时)：读取 75855 集，入库 0 集，清理 0 集"
	if shouldNotifySystemLog("success", "emby", message) {
		t.Fatal("unchanged Emby shadow sync should only remain in system logs")
	}
}

func TestShouldNotifySystemLogKeepsChangedEmbyShadowSync(t *testing.T) {
	message := "Emby 影子库增量同步完成 (定时)：读取 75855 集，入库 1 集，清理 0 集"
	if !shouldNotifySystemLog("success", "emby", message) {
		t.Fatal("changed Emby shadow sync should notify immediately")
	}
}

func TestShouldNotifySystemLogSkipsLicenseVerification(t *testing.T) {
	if shouldNotifySystemLog("success", "license", "云端激活码验证通过: Pro 会员") {
		t.Fatal("license verification log should not send notification")
	}
}

func TestShouldNotifySystemLogKeepsErrorLicense(t *testing.T) {
	if !shouldNotifySystemLog("error", "license", "云端激活码验证失败") {
		t.Fatal("error license log should still notify")
	}
}

func TestLevelEmoji(t *testing.T) {
	tests := []struct {
		level string
		want  string
	}{
		{"success", "✅"},
		{"error", "❌"},
		{"warn", "⚠️"},
		{"info", "ℹ️"},
		{"unknown", "ℹ️"},
	}
	for _, tt := range tests {
		if got := levelEmoji(tt.level); got != tt.want {
			t.Fatalf("levelEmoji(%q) = %q, want %q", tt.level, got, tt.want)
		}
	}
}

func TestHexlogStructuredNotificationCompatibility(t *testing.T) {
	// 1) Silent actions must stay suppressed even with natural Chinese narratives.
	cfgSaved := hexlog.New("success", "system", "config.saved").
		Narrative("系统配置已保存并热生效").
		Payload()
	if shouldNotifySystemLogWithMetadata("success", "system", "系统配置已保存并热生效", cfgSaved) {
		t.Fatal("config.saved should not trigger notification")
	}
	shadowZero := hexlog.New("success", "emby", "emby.shadow_sync").
		Narrative("Emby 影子库增量同步完成（定时）：扫描 5000 集，新增入库 0 集，清理过期 0 集").
		Data("total", 5000).Data("saved", 0).Data("stale", 0).
		Payload()
	if shouldNotifySystemLogWithMetadata("success", "emby", "Emby 影子库增量同步完成", shadowZero) {
		t.Fatal("unchanged emby.shadow_sync should not trigger notification")
	}

	// 2) Organizer complete formats rich notification from hexlog payload.
	orgPayload := hexlog.New("success", "organizer", "organizer.complete").
		Narrative("整理任务「每日整理」完成：共处理 3 项，重命名 3 项、归档移动 3 项，跳过 0、失败 0，耗时 1.2s").
		DurationText("1.2s").
		Data("task_name", "每日整理").
		Data("dry_run", false).
		Data("source", "video/未整理").
		Data("movie_dest", "video/电影").
		Data("tv_dest", "video/剧集").
		Data("processed", 3).
		Data("renamed", 3).
		Data("moved", 3).
		Data("unprocessed", 0).
		Data("skipped", 0).
		Data("failed", 0).
		Payload()
	orgMsg := formatSystemLogNotificationWithMetadata("success", "organizer", "整理任务「每日整理」完成", orgPayload)
	if orgMsg.Title != "✅ 识别整理完成 · 每日整理" {
		t.Fatalf("unexpected organizer notification title: %q", orgMsg.Title)
	}
	if !strings.Contains(orgMsg.Content, "video/未整理") || !strings.Contains(orgMsg.Content, "移动 3") {
		t.Fatalf("unexpected organizer notification content:\n%s", orgMsg.Content)
	}

	// 3) STRM complete includes written tree from hexlog payload.
	strmPayload := hexlog.New("success", "strm", "strm.complete").
		Narrative("STRM 增量任务「每日更新」完成").
		DurationText("850ms").
		WithWritten([]strm.WrittenStrm{
			{StrmRelPath: "日番/无职转生 (2021)/Season 3/无职转生 - S03E01.strm", SourcePath: "video/每日更新/tv/日番/无职转生 (2021)/Season 3/无职转生 - S03E01.mkv"},
		}, "tv").
		Data("task_name", "每日更新").
		Data("source", "video/每日更新").
		Data("output", "/strm/每日更新").
		Data("media", 1).Data("created", 1).Data("overwritten", 0).Data("skipped", 0).Data("failed", 0).
		Payload()
	strmMsg := formatSystemLogNotificationWithMetadata("success", "strm", "STRM 增量任务「每日更新」完成", strmPayload)
	if strmMsg.Title != "✅ 媒体链接完成 · 每日更新" {
		t.Fatalf("unexpected strm notification title: %q", strmMsg.Title)
	}
	if !strings.Contains(strmMsg.Content, "无职转生") {
		t.Fatalf("expected written tree in strm notification content:\n%s", strmMsg.Content)
	}
}
