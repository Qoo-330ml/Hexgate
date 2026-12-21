package hexlog

import (
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"
)

const (
	// SchemaVersion 标识 Hexgate 专属的「自然叙事 + 证据链」结构化日志元数据格式。
	SchemaVersion = "hexgate.log.v1"

	maxEmbeddedFiles = 50
)

// Sink 抽象日志落盘接口，匹配 *database.Store 与各模块轻量 logger 接口。
type Sink interface {
	LogSystem(level, category, message string, metadata ...any)
}

// Fact 是证据链中的单条键值对事实。
type Fact struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Mono  bool   `json:"mono,omitempty"`
}

// EvidenceGroup 将相关事实按主题分组（如「文件」「路径」「归属」「凭据」「统计」「诊断」）。
type EvidenceGroup struct {
	Title string `json:"title"`
	Items []Fact `json:"items"`
}

// PathFlow 描述一次操作的来源与去向路径。
type PathFlow struct {
	From  string `json:"from,omitempty"`
	To    string `json:"to,omitempty"`
	Label string `json:"label,omitempty"`
}

// Metric 是展示在日志行内或顶部的关键指标胶囊。
type Metric struct {
	Label string `json:"label"`
	Value string `json:"value"`
	Tone  string `json:"tone,omitempty"` // good | warn | bad | neutral
}

// FileDetail 记录单条文件的完整证据信息。
type FileDetail struct {
	Name      string `json:"name,omitempty"`
	From      string `json:"from,omitempty"`
	To        string `json:"to,omitempty"`
	Size      string `json:"size,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	FileID    string `json:"file_id,omitempty"`
	PickCode  string `json:"pickcode,omitempty"`
	Sha1      string `json:"sha1,omitempty"`
	Status    string `json:"status,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// Payload 是落入 system_logs.metadata 的 Hexgate 标准结构化证据载荷。
type Payload struct {
	Schema     string          `json:"schema"`
	Action     string          `json:"action,omitempty"`
	Duration   string          `json:"duration,omitempty"`
	Flow       *PathFlow       `json:"flow,omitempty"`
	Metrics    []Metric        `json:"metrics,omitempty"`
	Evidence   []EvidenceGroup `json:"evidence,omitempty"`
	Files      []FileDetail    `json:"files,omitempty"`
	TotalFiles int             `json:"total_files,omitempty"`
	// 兼容 STRM 通知所需字段，以及供通知引擎直接消费的强类型数据。
	Written   any            `json:"written,omitempty"`
	MediaType string         `json:"media_type,omitempty"`
	Data      map[string]any `json:"data,omitempty"`
}

// Event 是构建一条 Hexgate 叙事日志的流式构建器。
type Event struct {
	level    string
	category string
	message  string
	payload  Payload
}

// New 创建一条新的 Hexgate 日志事件。
func New(level, category, action string) *Event {
	return &Event{
		level:    strings.TrimSpace(level),
		category: strings.TrimSpace(category),
		payload: Payload{
			Schema: SchemaVersion,
			Action: strings.TrimSpace(action),
		},
	}
}

// F 构造普通文本事实；空值在入组时会自动忽略。
func F(label, value string) Fact {
	return Fact{
		Label: strings.TrimSpace(label),
		Value: strings.TrimSpace(value),
	}
}

// Mono 构造等宽展示的标识类事实（路径、ID、PickCode、IP、哈希等）。
func Mono(label, value string) Fact {
	return Fact{
		Label: strings.TrimSpace(label),
		Value: strings.TrimSpace(value),
		Mono:  true,
	}
}

// Narrative 设置自然中文叙事正文。
func (e *Event) Narrative(format string, args ...any) *Event {
	if len(args) == 0 {
		e.message = strings.TrimSpace(format)
	} else {
		e.message = strings.TrimSpace(fmt.Sprintf(format, args...))
	}
	return e
}

// Flow 记录路径或资源的流向（来源 ➔ 目标）。
func (e *Event) Flow(from, to string) *Event {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if from == "" && to == "" {
		return e
	}
	e.payload.Flow = &PathFlow{From: from, To: to}
	return e
}

// FlowLabeled 记录带自定义标签的流向。
func (e *Event) FlowLabeled(label, from, to string) *Event {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if from == "" && to == "" {
		return e
	}
	e.payload.Flow = &PathFlow{
		Label: strings.TrimSpace(label),
		From:  from,
		To:    to,
	}
	return e
}

// Duration 记录操作耗时，并自动附带到指标栏。
func (e *Event) Duration(d time.Duration) *Event {
	if d <= 0 {
		return e
	}
	formatted := FormatDuration(d)
	e.payload.Duration = formatted
	return e
}

// DurationText 直接设置格式化后的耗时字符串。
func (e *Event) DurationText(text string) *Event {
	text = strings.TrimSpace(text)
	if text == "" {
		return e
	}
	e.payload.Duration = text
	return e
}

// Metric 添加关键指标（空值自动忽略）。
func (e *Event) Metric(label, value string, tone ...string) *Event {
	label = strings.TrimSpace(label)
	value = strings.TrimSpace(value)
	if label == "" || value == "" {
		return e
	}
	m := Metric{Label: label, Value: value}
	if len(tone) > 0 {
		m.Tone = strings.TrimSpace(tone[0])
	}
	e.payload.Metrics = append(e.payload.Metrics, m)
	return e
}

// Group 添加一组证据事实；所有空值会自动过滤，若整组为空则不写入。
func (e *Event) Group(title string, facts ...Fact) *Event {
	title = strings.TrimSpace(title)
	if title == "" {
		title = "详情"
	}
	items := make([]Fact, 0, len(facts))
	for _, f := range facts {
		lbl := strings.TrimSpace(f.Label)
		val := strings.TrimSpace(f.Value)
		if lbl == "" || val == "" {
			continue
		}
		items = append(items, Fact{
			Label: lbl,
			Value: val,
			Mono:  f.Mono,
		})
	}
	if len(items) == 0 {
		return e
	}
	for i := range e.payload.Evidence {
		if e.payload.Evidence[i].Title == title {
			e.payload.Evidence[i].Items = append(e.payload.Evidence[i].Items, items...)
			return e
		}
	}
	e.payload.Evidence = append(e.payload.Evidence, EvidenceGroup{
		Title: title,
		Items: items,
	})
	return e
}

// Error 将错误信息归入「诊断」证据组。
func (e *Event) Error(err error) *Event {
	if err == nil {
		return e
	}
	return e.Group("诊断", Mono("错误详情", err.Error()))
}

// Files 附加文件级明细列表（超过上限时截断并保留 total_files）。
func (e *Event) Files(details ...FileDetail) *Event {
	if len(details) == 0 {
		return e
	}
	cleaned := make([]FileDetail, 0, len(details))
	for _, d := range details {
		if d.Size == "" && d.SizeBytes > 0 {
			d.Size = FormatBytes(d.SizeBytes)
		}
		if d.Name == "" && d.To != "" {
			d.Name = path.Base(strings.ReplaceAll(d.To, "\\", "/"))
		} else if d.Name == "" && d.From != "" {
			d.Name = path.Base(strings.ReplaceAll(d.From, "\\", "/"))
		}
		if d.Name == "" && d.From == "" && d.To == "" && d.FileID == "" {
			continue
		}
		cleaned = append(cleaned, d)
	}
	if len(cleaned) == 0 {
		return e
	}
	e.payload.TotalFiles = len(cleaned)
	if len(cleaned) > maxEmbeddedFiles {
		cleaned = cleaned[:maxEmbeddedFiles]
	}
	e.payload.Files = cleaned
	return e
}

// WithWritten 附加 STRM 写入清单与媒体类型（供通知汇总使用）。
func (e *Event) WithWritten(written any, mediaType string) *Event {
	if written != nil {
		e.payload.Written = written
	}
	if mt := strings.TrimSpace(mediaType); mt != "" {
		e.payload.MediaType = mt
	}
	return e
}

// DataString 从 Payload.Data 中提取字符串值。
func (p *Payload) DataString(key string) string {
	if p == nil || p.Data == nil {
		return ""
	}
	v, ok := p.Data[key]
	if !ok || v == nil {
		return ""
	}
	switch s := v.(type) {
	case string:
		return strings.TrimSpace(s)
	case fmt.Stringer:
		return strings.TrimSpace(s.String())
	default:
		return strings.TrimSpace(fmt.Sprintf("%v", v))
	}
}

// DataInt 从 Payload.Data 中提取整数值。
func (p *Payload) DataInt(key string) int {
	if p == nil || p.Data == nil {
		return 0
	}
	v, ok := p.Data[key]
	if !ok || v == nil {
		return 0
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return 0
	}
}

// DataBool 从 Payload.Data 中提取布尔值。
func (p *Payload) DataBool(key string) bool {
	if p == nil || p.Data == nil {
		return false
	}
	v, ok := p.Data[key]
	if !ok || v == nil {
		return false
	}
	b, _ := v.(bool)
	return b
}

// Data 写入强类型附加字段（供通知引擎或下游程序直接读取）。
func (e *Event) Data(key string, val any) *Event {
	key = strings.TrimSpace(key)
	if key == "" || val == nil {
		return e
	}
	if e.payload.Data == nil {
		e.payload.Data = make(map[string]any, 8)
	}
	e.payload.Data[key] = val
	return e
}

// Level 返回当前事件的日志级别。
func (e *Event) Level() string {
	return e.level
}

// Message 返回当前的叙事正文。
func (e *Event) Message() string {
	return e.message
}

// Payload 返回结构化证据载荷（若无任何有效附加字段则返回 nil）。
func (e *Event) Payload() *Payload {
	if e.payload.Action == "" &&
		e.payload.Duration == "" &&
		e.payload.Flow == nil &&
		len(e.payload.Metrics) == 0 &&
		len(e.payload.Evidence) == 0 &&
		len(e.payload.Files) == 0 &&
		e.payload.Written == nil &&
		e.payload.MediaType == "" &&
		len(e.payload.Data) == 0 {
		return nil
	}
	p := e.payload
	return &p
}

// Emit 写入日志存储。
func (e *Event) Emit(sink Sink) {
	if sink == nil || strings.TrimSpace(e.message) == "" {
		return
	}
	if p := e.Payload(); p != nil {
		sink.LogSystem(e.level, e.category, e.message, p)
		return
	}
	sink.LogSystem(e.level, e.category, e.message)
}

// ParsePayload 从任意 metadata（结构体、map、JSON 字符串）解析 Hexgate Payload。
func ParsePayload(raw any) (*Payload, bool) {
	if raw == nil {
		return nil, false
	}
	switch v := raw.(type) {
	case *Payload:
		if v == nil || v.Schema != SchemaVersion {
			return nil, false
		}
		return v, true
	case Payload:
		if v.Schema != SchemaVersion {
			return nil, false
		}
		return &v, true
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
			return nil, false
		}
		var p Payload
		if err := json.Unmarshal([]byte(trimmed), &p); err != nil {
			return nil, false
		}
		if p.Schema != SchemaVersion {
			return nil, false
		}
		return &p, true
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, false
		}
		var p Payload
		if err := json.Unmarshal(b, &p); err != nil {
			return nil, false
		}
		if p.Schema != SchemaVersion {
			return nil, false
		}
		return &p, true
	}
}

// ParseMediaResource 将内部资源标识（如 "tv:无职转生 (2021)"）转为可读中文类别与纯净标题。
func ParseMediaResource(raw string) (kindLabel string, title string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "媒体", ""
	}
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "tv:"):
		return "剧集", strings.TrimSpace(trimmed[3:])
	case strings.HasPrefix(lower, "movie:"):
		return "电影", strings.TrimSpace(trimmed[6:])
	case strings.HasPrefix(lower, "anime:"):
		return "番剧", strings.TrimSpace(trimmed[6:])
	default:
		return "媒体", trimmed
	}
}

// MediaTypeLabel 将 movie/tv 转成中文媒体类别。
func MediaTypeLabel(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "tv", "series", "show":
		return "剧集"
	case "movie", "film":
		return "电影"
	default:
		return "媒体"
	}
}

// FormatBytes 将字节数格式化为易读体积。
func FormatBytes(bytes int64) string {
	if bytes <= 0 {
		return ""
	}
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
		tb = 1024 * gb
	)
	switch {
	case bytes >= tb:
		return fmt.Sprintf("%.2f TB", float64(bytes)/float64(tb))
	case bytes >= gb:
		return fmt.Sprintf("%.2f GB", float64(bytes)/float64(gb))
	case bytes >= mb:
		return fmt.Sprintf("%.1f MB", float64(bytes)/float64(mb))
	case bytes >= kb:
		return fmt.Sprintf("%.1f KB", float64(bytes)/float64(kb))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

// FormatDuration 将耗时格式化为紧凑易读字符串。
func FormatDuration(d time.Duration) string {
	if d <= 0 {
		return ""
	}
	if d < time.Second {
		ms := d.Milliseconds()
		if ms < 1 {
			return "<1ms"
		}
		return fmt.Sprintf("%dms", ms)
	}
	if d < time.Minute {
		return fmt.Sprintf("%.1fs", d.Seconds())
	}
	mins := int(d / time.Minute)
	secs := int((d % time.Minute) / time.Second)
	if mins < 60 {
		if secs == 0 {
			return fmt.Sprintf("%dm", mins)
		}
		return fmt.Sprintf("%dm %ds", mins, secs)
	}
	hours := mins / 60
	remMins := mins % 60
	return fmt.Sprintf("%dh %dm %ds", hours, remMins, secs)
}

// CountPart 表示叙事摘要中的一个非零计数片段。
type CountPart struct {
	Label string
	Count int
	Unit  string
}

// SummarizeCounts 仅拼接计数大于 0 的片段，避免在主句中罗列大量“0 项”噪音。
func SummarizeCounts(parts ...CountPart) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p.Count <= 0 || strings.TrimSpace(p.Label) == "" {
			continue
		}
		if strings.TrimSpace(p.Unit) != "" {
			out = append(out, fmt.Sprintf("%s %d %s", p.Label, p.Count, p.Unit))
		} else {
			out = append(out, fmt.Sprintf("%s %d", p.Label, p.Count))
		}
	}
	return strings.Join(out, "、")
}

// PathLeaf 返回路径最后一段名称，便于在自然叙事中简洁指代目标目录或文件名。
func PathLeaf(p string) string {
	clean := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"), "/")
	if clean == "" {
		return ""
	}
	base := path.Base(clean)
	if base == "." || base == "/" {
		return clean
	}
	return base
}

// MediaPathLabel 返回带媒体上下文的易读路径名。
// 当路径末级是纯季目录（如 Season 1、第1季、Specials）时，自动拼接上一级剧名，
// 避免日志只显示「Season 1」而看不出具体是哪部剧。
func MediaPathLabel(p string) string {
	clean := strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(p), "\\", "/"), "/")
	if clean == "" {
		return ""
	}
	leaf := PathLeaf(clean)
	if !isSeasonFolderLeaf(leaf) {
		return leaf
	}
	parent := PathLeaf(path.Dir(clean))
	if parent == "" || parent == "." || parent == "/" || isGenericMediaRootName(parent) {
		return leaf
	}
	return parent + " / " + leaf
}

func isSeasonFolderLeaf(name string) bool {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "" {
		return false
	}
	if s == "specials" || s == "special" || s == "特别篇" || s == "番外" || s == "番外篇" {
		return true
	}
	if strings.HasPrefix(s, "season") {
		rest := strings.TrimSpace(strings.TrimPrefix(s, "season"))
		return isAllDigits(rest)
	}
	if strings.HasPrefix(s, "s") && len(s) >= 2 && isAllDigits(s[1:]) {
		return true
	}
	if strings.HasPrefix(s, "第") && strings.HasSuffix(s, "季") {
		mid := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(s, "第"), "季"))
		return mid != ""
	}
	return false
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func isGenericMediaRootName(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "media", "strm", "video", "videos", "tv", "movie", "movies", "anime", "show", "shows", "concert", "每日更新":
		return true
	default:
		return false
	}
}

// CategoryLabel 返回分类的中文名称。
func CategoryLabel(category string) string {
	switch strings.ToLower(strings.TrimSpace(category)) {
	case "system":
		return "系统"
	case "115", "115open":
		return "115"
	case "playback", "playback_route":
		return "播放"
	case "strm":
		return "STRM"
	case "organizer":
		return "整理"
	case "subscription":
		return "订阅"
	case "emby":
		return "Emby"
	case "upload":
		return "上传"
	case "download":
		return "下载"
	case "file":
		return "文件"
	case "ban":
		return "风控"
	case "user", "auth", "profile":
		return "用户"
	case "wechatwork":
		return "企微"
	case "hexpool":
		return "HexPool"
	case "caddy":
		return "Caddy"
	case "cron":
		return "定时"
	case "proxy":
		return "代理"
	default:
		if strings.TrimSpace(category) == "" {
			return "系统"
		}
		return strings.TrimSpace(category)
	}
}

// NormalizeLevelLabel 返回标准大写级别标识。
func NormalizeLevelLabel(level string) string {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "warning", "warn":
		return "WARN"
	case "error", "err":
		return "ERROR"
	case "success", "ok":
		return "SUCCESS"
	case "debug":
		return "DEBUG"
	default:
		return "INFO"
	}
}

// FormatNarrativeEntry 按 Hexgate「自然叙事 + 证据链」风格渲染单条导出/复制文本。
// 同时兼容新一代 hexgate.log.v1 元数据与旧版 " | " 拼接日志。
func FormatNarrativeEntry(ts time.Time, level, category, message, metadataJSON string) string {
	lvl := NormalizeLevelLabel(level)
	catLabel := CategoryLabel(category)
	timeText := ts.Local().Format("2006-01-02 15:04:05")

	var b strings.Builder
	fmt.Fprintf(&b, "◈ Hexgate · %s · %s [%s]\n", timeText, catLabel, lvl)

	payload, isHex := ParsePayload(metadataJSON)
	if isHex {
		b.WriteString(strings.TrimSpace(message))
		b.WriteByte('\n')

		if len(payload.Files) > 0 {
			var parts []string
			limit := len(payload.Files)
			if limit > 5 {
				limit = 5
			}
			for _, f := range payload.Files[:limit] {
				item := f.Name
				if item == "" {
					item = PathLeaf(f.To)
				}
				if item == "" {
					item = PathLeaf(f.From)
				}
				if f.Size != "" {
					item = fmt.Sprintf("%s（%s）", item, f.Size)
				}
				if f.Status != "" && f.Status != "ok" && f.Status != "success" {
					item = fmt.Sprintf("%s [%s]", item, f.Status)
				}
				parts = append(parts, item)
			}
			extra := ""
			total := payload.TotalFiles
			if total < len(payload.Files) {
				total = len(payload.Files)
			}
			if total > limit {
				extra = fmt.Sprintf(" 等共 %d 项", total)
			}
			fmt.Fprintf(&b, "  · 文件：%s%s\n", strings.Join(parts, "、"), extra)
		}

		if payload.Flow != nil && (payload.Flow.From != "" || payload.Flow.To != "") {
			label := payload.Flow.Label
			if label == "" {
				label = "路径"
			}
			switch {
			case payload.Flow.From != "" && payload.Flow.To != "":
				fmt.Fprintf(&b, "  · %s：%s ➔ %s\n", label, payload.Flow.From, payload.Flow.To)
			case payload.Flow.To != "":
				fmt.Fprintf(&b, "  · %s：%s\n", label, payload.Flow.To)
			default:
				fmt.Fprintf(&b, "  · %s：%s\n", label, payload.Flow.From)
			}
		}

		for _, g := range payload.Evidence {
			if len(g.Items) == 0 {
				continue
			}
			parts := make([]string, 0, len(g.Items))
			for _, item := range g.Items {
				parts = append(parts, fmt.Sprintf("%s %s", item.Label, item.Value))
			}
			fmt.Fprintf(&b, "  · %s：%s\n", g.Title, strings.Join(parts, " · "))
		}

		if len(payload.Metrics) > 0 {
			parts := make([]string, 0, len(payload.Metrics))
			for _, m := range payload.Metrics {
				parts = append(parts, fmt.Sprintf("%s %s", m.Label, m.Value))
			}
			fmt.Fprintf(&b, "  · 指标：%s\n", strings.Join(parts, " · "))
		}
		return strings.TrimRight(b.String(), "\n")
	}

	// 兼容历史旧日志：若存在 " | " 则拆成主句 + 明细行，避免呆板的一长串管道符。
	trimmedMsg := strings.TrimSpace(message)
	if strings.Contains(trimmedMsg, " | ") {
		segs := strings.Split(trimmedMsg, " | ")
		b.WriteString(strings.TrimSpace(segs[0]))
		b.WriteByte('\n')
		details := make([]string, 0, len(segs)-1)
		for _, seg := range segs[1:] {
			seg = strings.TrimSpace(seg)
			if seg == "" {
				continue
			}
			if idx := strings.IndexByte(seg, '='); idx > 0 {
				k := strings.TrimSpace(seg[:idx])
				v := strings.TrimSpace(seg[idx+1:])
				if k != "" && v != "" {
					details = append(details, fmt.Sprintf("%s %s", k, v))
					continue
				}
			}
			details = append(details, seg)
		}
		if len(details) > 0 {
			fmt.Fprintf(&b, "  · 明细：%s\n", strings.Join(details, " · "))
		}
	} else {
		b.WriteString(trimmedMsg)
		b.WriteByte('\n')
	}

	rawMeta := strings.TrimSpace(metadataJSON)
	if rawMeta != "" && rawMeta != "{}" && rawMeta != "null" {
		fmt.Fprintf(&b, "  · 附加：%s\n", rawMeta)
	}
	return strings.TrimRight(b.String(), "\n")
}
