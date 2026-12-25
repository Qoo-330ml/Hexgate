package matcher

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Qoo-330ml/Hexgate/internal/organizer"
)

const (
	shortAliasMaxLen        = 3
	movieYearTolerance      = 1
	tvPremiereYearTolerance = 1
	minAliasCoverage        = 0.60
	tmdbGenreAnimation      = 16
)

var (
	// Reject multi-year movie collections such as "The Fast And The Furious 2001-2023".
	movieYearRangeRE = regexp.MustCompile(`(?:\b|[^\d])((?:19|20)\d{2})\s*[-–—~～]\s*((?:19|20)\d{2})(?:\b|[^\d])`)
	// Token boundary marking where title segment ends in scene/PT naming.
	segmentBoundaryRE = regexp.MustCompile(`(?i)^(?:(?:19|20)\d{2}|(?:19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])期?|(?:19|20)\d{2}[.\-_](?:0[1-9]|1[0-2])[.\-_](?:0[1-9]|[12]\d|3[01])|s\d{1,3}(?:e\d{1,3})?|season\d{1,3}|ep?\d{1,3}|2160p|1080p|720p|480p|4k|uhd|web[\-_.]?dl|webrip|blu[\-_.]?ray|bdrip|remux|hdtv|x264|x265|h264|h265|hevc|avc|hdr10\+?|hdr|dv|dovi|complete|全\d{1,4}[集话話期]|全季.*|全集.*|合集|第\d{1,4}[集话話期](?:[上中下])?|第[一二三四五六七八九十两兩]{1,3}[期集话話])$`)
	// Episode range patterns like S01E01-E06, S01E01-06, E01-E05, EP01-12, 第1-8集.
	// Require tight hyphen/tilde (no space before bare digit) so "S01E01 - 12 Hours" isn't treated as a range.
	seRangeRE                = regexp.MustCompile(`(?i)s(\d{1,3})[\s._-]*e(\d{1,3})(?:\s*[-~至]\s*e(\d{1,3})|[-~至](\d{1,3}))(?:$|[\s._\-\])】])`)
	epRangeOnlyRE            = regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9])(?:e|ep)[\s._-]*(\d{1,3})(?:\s*[-~至]\s*(?:e|ep)(\d{1,3})|[-~至](\d{1,3}))(?:$|[^A-Za-z0-9])`)
	specialEp0RE             = regexp.MustCompile(`(?i)(?:s\d{1,3}[\s._-]*)?ep?0{2}\b`)
	cjkEpRangeRE             = regexp.MustCompile(`第\s*(\d{1,4})\s*[-~至]\s*(\d{1,4})\s*[集话話期]`)
	cjkTotalEpRE             = regexp.MustCompile(`全\s*(\d{1,4})\s*[集话話期]`)
	cjkUpToEpRE              = regexp.MustCompile(`(?:更至|更新至|至)\s*第?\s*(\d{1,4})\s*[集话話期]`)
	cjkNumSeasonRE           = regexp.MustCompile(`第\s*([一二三四五六七八九十两兩]{1,3})\s*季`)
	completePackRE           = regexp.MustCompile(`(?i)(?:\bcomplete\b|全集|全季|合集|整季)`)
	includesBonusPackRE      = regexp.MustCompile(`(?:含|附|带)\s*(?:未播|独家|精彩|完整)?\s*(?:加更|花絮|纯享|先导|特辑|衍生|番外|会员)(?:版|篇|集)?`)
	subtitleParenAliasRE     = regexp.MustCompile(`[（(]([^()（）]{2,40})[)）]`)
	nonVideoAudiobookRE      = regexp.MustCompile(`(?i)(?:\baudiobooks?\b|有声书|有声小说|广播剧|电子书|\bhdsab\b)`)
	explicitAnimationTagRE   = regexp.MustCompile(`(?i)(?:国漫|国创|日漫|番剧|新番|动画版|动漫版|剧场版动画|动画片|动画电影|动漫|\banime\b|\banimation\b)`)
	animationKeywordRE       = regexp.MustCompile(`动画`)
	animationFalsePositiveRE = regexp.MustCompile(`动画(?:特效|改编|化|师|制作组)`)
	explicitLiveActionTagRE  = regexp.MustCompile(`(?i)(?:真人版|真人剧|真人电影|\blive[\s-]?action\b|国产剧|国剧|陆剧|大陆剧|内地剧|古装剧|武侠剧|仙侠剧|都市剧|悬疑剧|韩剧|日剧|美剧|英剧|台剧|港剧|泰剧|电视剧|网剧|连续剧)`)
	ptGenreFieldRE           = regexp.MustCompile(`类型\s*[:：]\s*([^|｜\n\[\]()（）]+)`)
	ptGenreFieldStopRE       = regexp.MustCompile(`(?:主演|导演|编剧|演员|地区|国家|制片|语言|年份|上映|首播|集数)\s*[:：]`)
	heuristicSegmentReplacer = strings.NewReplacer(".", " ", "_", " ", "[", " ", "]", " ", "(", " ", ")", " ", "【", " ", "】", " ", "（", " ", "）", " ")
	cnSeasonDigits           = map[rune]int{
		'一': 1, '二': 2, '两': 2, '兩': 2, '三': 3, '四': 4,
		'五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
	}
	unicodeRomanSeasons = map[rune]int{
		'Ⅱ': 2, 'Ⅲ': 3, 'Ⅳ': 4, 'Ⅴ': 5, 'Ⅵ': 6,
	}
)

// Common traditional-to-simplified Chinese folding pairs for frequent film/TV title characters.
var tradToSimp = buildTradToSimp()

func buildTradToSimp() map[rune]rune {
	pairs := [][2]rune{
		{'國', '国'}, {'電', '电'}, {'劇', '剧'}, {'話', '话'}, {'愛', '爱'}, {'夢', '梦'},
		{'龍', '龙'}, {'風', '风'}, {'雲', '云'}, {'無', '无'}, {'雙', '双'}, {'與', '与'},
		{'為', '为'}, {'從', '从'}, {'來', '来'}, {'時', '时'}, {'間', '间'}, {'長', '长'},
		{'開', '开'}, {'關', '关'}, {'門', '门'}, {'問', '问'}, {'題', '题'}, {'號', '号'},
		{'場', '场'}, {'戰', '战'}, {'爭', '争'}, {'紀', '纪'}, {'記', '记'}, {'錄', '录'},
		{'傳', '传'}, {'說', '说'}, {'語', '语'}, {'華', '华'}, {'東', '东'}, {'樂', '乐'},
		{'廳', '厅'}, {'萬', '万'}, {'億', '亿'}, {'歲', '岁'}, {'體', '体'}, {'會', '会'},
		{'學', '学'}, {'機', '机'}, {'動', '动'}, {'畫', '画'}, {'聲', '声'}, {'視', '视'},
		{'頻', '频'}, {'網', '网'}, {'盤', '盘'}, {'藍', '蓝'}, {'條', '条'}, {'個', '个'},
		{'這', '这'}, {'裏', '里'}, {'後', '后'}, {'復', '复'}, {'歸', '归'}, {'殺', '杀'},
		{'獵', '猎'}, {'俠', '侠'}, {'盜', '盗'}, {'賊', '贼'}, {'獄', '狱'}, {'惡', '恶'},
		{'紅', '红'}, {'銀', '银'}, {'鐵', '铁'}, {'鋼', '钢'}, {'聖', '圣'}, {'靈', '灵'},
		{'劍', '剑'}, {'槍', '枪'}, {'車', '车'}, {'飛', '飞'}, {'馬', '马'}, {'鳥', '鸟'},
		{'魚', '鱼'}, {'貓', '猫'}, {'見', '见'}, {'聽', '听'}, {'頭', '头'}, {'顏', '颜'},
		{'點', '点'}, {'線', '线'}, {'邊', '边'}, {'過', '过'}, {'進', '进'}, {'遠', '远'},
		{'還', '还'}, {'選', '选'}, {'遺', '遗'}, {'醫', '医'}, {'釋', '释'}, {'鐘', '钟'},
		{'鏡', '镜'}, {'鎮', '镇'}, {'陽', '阳'}, {'陰', '阴'}, {'際', '际'}, {'離', '离'},
		{'難', '难'}, {'靜', '静'}, {'響', '响'}, {'頁', '页'}, {'頂', '顶'}, {'順', '顺'},
		{'須', '须'}, {'預', '预'}, {'領', '领'}, {'顯', '显'}, {'驚', '惊'}, {'麗', '丽'},
		{'黃', '黄'}, {'齊', '齐'}, {'齒', '齿'}, {'龜', '龟'}, {'實', '实'}, {'寶', '宝'},
		{'審', '审'}, {'寫', '写'}, {'寬', '宽'}, {'層', '层'}, {'屬', '属'}, {'島', '岛'},
		{'嶺', '岭'}, {'師', '师'}, {'帶', '带'}, {'帳', '帐'}, {'幣', '币'}, {'幫', '帮'},
		{'廣', '广'}, {'張', '张'}, {'強', '强'}, {'彈', '弹'}, {'當', '当'}, {'徵', '征'},
		{'徹', '彻'}, {'憶', '忆'}, {'應', '应'}, {'懷', '怀'}, {'懸', '悬'}, {'戀', '恋'},
		{'戲', '戏'}, {'戶', '户'}, {'拋', '抛'}, {'掃', '扫'}, {'掛', '挂'}, {'採', '采'},
		{'換', '换'}, {'據', '据'}, {'擔', '担'}, {'擊', '击'}, {'擠', '挤'}, {'擬', '拟'},
		{'擴', '扩'}, {'攝', '摄'}, {'擺', '摆'}, {'斷', '断'}, {'曉', '晓'}, {'暫', '暂'},
		{'書', '书'}, {'極', '极'}, {'構', '构'}, {'樣', '样'}, {'標', '标'}, {'樹', '树'},
		{'橋', '桥'}, {'檔', '档'}, {'檢', '检'}, {'權', '权'}, {'歡', '欢'}, {'歷', '历'},
		{'殘', '残'}, {'毀', '毁'}, {'畢', '毕'}, {'氣', '气'}, {'漢', '汉'}, {'決', '决'},
		{'沒', '没'}, {'濟', '济'}, {'濤', '涛'}, {'濱', '滨'}, {'濾', '滤'}, {'濫', '滥'},
		{'濕', '湿'}, {'澤', '泽'}, {'濃', '浓'}, {'濁', '浊'}, {'滅', '灭'}, {'燈', '灯'},
		{'災', '灾'}, {'煙', '烟'}, {'熱', '热'}, {'燒', '烧'}, {'營', '营'}, {'爺', '爷'},
		{'牽', '牵'}, {'獨', '独'}, {'獅', '狮'}, {'獎', '奖'}, {'獸', '兽'}, {'獻', '献'},
		{'現', '现'}, {'環', '环'}, {'璽', '玺'}, {'產', '产'}, {'畝', '亩'}, {'異', '异'},
		{'瘋', '疯'}, {'療', '疗'}, {'發', '发'}, {'皺', '皱'}, {'監', '监'}, {'盧', '卢'},
		{'眾', '众'}, {'睜', '睁'}, {'碼', '码'}, {'確', '确'}, {'種', '种'}, {'稱', '称'},
		{'積', '积'}, {'穩', '稳'}, {'窮', '穷'}, {'窺', '窥'}, {'競', '竞'}, {'筆', '笔'},
		{'築', '筑'}, {'節', '节'}, {'範', '范'}, {'簡', '简'}, {'簽', '签'}, {'籌', '筹'},
		{'籃', '篮'}, {'類', '类'}, {'約', '约'}, {'級', '级'}, {'純', '纯'}, {'紙', '纸'},
		{'紛', '纷'}, {'紡', '纺'}, {'細', '细'}, {'終', '终'}, {'組', '组'}, {'結', '结'},
		{'絕', '绝'}, {'絡', '络'}, {'給', '给'}, {'統', '统'}, {'絲', '丝'}, {'經', '经'},
		{'綜', '综'}, {'綠', '绿'}, {'維', '维'}, {'緊', '紧'}, {'緒', '绪'}, {'練', '练'},
		{'縣', '县'}, {'總', '总'}, {'績', '绩'}, {'織', '织'}, {'繞', '绕'}, {'繪', '绘'},
		{'繼', '继'}, {'續', '续'}, {'罰', '罚'}, {'羅', '罗'}, {'義', '义'}, {'習', '习'},
		{'聯', '联'}, {'聰', '聪'}, {'職', '职'}, {'肅', '肃'}, {'勝', '胜'}, {'脈', '脉'},
		{'腳', '脚'}, {'脫', '脱'}, {'腦', '脑'}, {'臉', '脸'}, {'臨', '临'}, {'舉', '举'},
		{'舊', '旧'}, {'艦', '舰'}, {'艱', '艰'}, {'藝', '艺'}, {'蘇', '苏'}, {'處', '处'},
		{'虛', '虚'}, {'衛', '卫'}, {'補', '补'}, {'裝', '装'}, {'製', '制'}, {'複', '复'},
		{'襲', '袭'}, {'規', '规'}, {'覺', '觉'}, {'覽', '览'}, {'觀', '观'}, {'觸', '触'},
		{'計', '计'}, {'訂', '订'}, {'訊', '讯'}, {'討', '讨'}, {'許', '许'}, {'設', '设'},
		{'訪', '访'}, {'評', '评'}, {'詞', '词'}, {'試', '试'}, {'詩', '诗'}, {'該', '该'},
		{'詳', '详'}, {'認', '认'}, {'誤', '误'}, {'課', '课'}, {'調', '调'}, {'談', '谈'},
		{'請', '请'}, {'論', '论'}, {'謎', '谜'}, {'謝', '谢'}, {'證', '证'}, {'識', '识'},
		{'譜', '谱'}, {'譯', '译'}, {'議', '议'}, {'護', '护'}, {'讀', '读'}, {'變', '变'},
		{'讓', '让'}, {'讚', '赞'}, {'負', '负'}, {'財', '财'}, {'責', '责'}, {'賢', '贤'},
		{'敗', '败'}, {'貨', '货'}, {'質', '质'}, {'貧', '贫'}, {'購', '购'}, {'貫', '贯'},
		{'貴', '贵'}, {'買', '买'}, {'費', '费'}, {'貼', '贴'}, {'貿', '贸'}, {'賀', '贺'},
		{'資', '资'}, {'賦', '赋'}, {'賭', '赌'}, {'賞', '赏'}, {'賠', '赔'}, {'賴', '赖'},
		{'賺', '赚'}, {'賽', '赛'}, {'贊', '赞'}, {'贈', '赠'}, {'贏', '赢'}, {'趕', '赶'},
		{'趙', '赵'}, {'躍', '跃'}, {'軍', '军'}, {'軌', '轨'}, {'軒', '轩'}, {'軟', '软'},
		{'較', '较'}, {'載', '载'}, {'輔', '辅'}, {'輕', '轻'}, {'輛', '辆'}, {'輝', '辉'},
		{'輩', '辈'}, {'輪', '轮'}, {'輸', '输'}, {'轉', '转'}, {'轟', '轰'}, {'辦', '办'},
		{'辭', '辞'}, {'農', '农'}, {'連', '连'}, {'運', '运'}, {'達', '达'}, {'違', '违'},
		{'遙', '遥'}, {'遜', '逊'}, {'適', '适'}, {'遲', '迟'}, {'邁', '迈'}, {'邏', '逻'},
		{'鄧', '邓'}, {'郵', '邮'}, {'鄉', '乡'}, {'鄭', '郑'}, {'鄰', '邻'}, {'醬', '酱'},
		{'針', '针'}, {'釣', '钓'}, {'鈴', '铃'}, {'銅', '铜'}, {'銘', '铭'}, {'銷', '销'},
		{'銳', '锐'}, {'錯', '错'}, {'錢', '钱'}, {'錦', '锦'}, {'錫', '锡'}, {'鍵', '键'},
		{'鍾', '钟'}, {'鑑', '鉴'}, {'閃', '闪'}, {'閉', '闭'}, {'悶', '闷'}, {'聞', '闻'},
		{'閣', '阁'}, {'閱', '阅'}, {'闆', '板'}, {'闊', '阔'}, {'闖', '闯'}, {'隊', '队'},
		{'階', '阶'}, {'陣', '阵'}, {'陸', '陆'}, {'陳', '陈'}, {'險', '险'}, {'隨', '随'},
		{'隱', '隐'}, {'隻', '只'}, {'雜', '杂'}, {'雞', '鸡'}, {'霧', '雾'}, {'項', '项'},
		{'頑', '顽'}, {'顧', '顾'}, {'頓', '顿'}, {'頗', '颇'}, {'額', '额'}, {'願', '愿'},
		{'顛', '颠'}, {'飄', '飘'}, {'飯', '饭'}, {'飲', '饮'}, {'飾', '饰'}, {'餅', '饼'},
		{'養', '养'}, {'館', '馆'}, {'馳', '驰'}, {'驅', '驱'}, {'駁', '驳'}, {'駐', '驻'},
		{'駕', '驾'}, {'駛', '驶'}, {'駝', '驼'}, {'駭', '骇'}, {'驗', '验'}, {'驟', '骤'},
		{'髮', '发'}, {'鬧', '闹'}, {'鬥', '斗'}, {'鬱', '郁'}, {'魯', '鲁'}, {'鮮', '鲜'},
		{'鯨', '鲸'}, {'鳳', '凤'}, {'鳴', '鸣'}, {'鴨', '鸭'}, {'鴻', '鸿'}, {'鵝', '鹅'},
		{'鶴', '鹤'}, {'鷹', '鹰'}, {'鹽', '盐'}, {'麥', '麦'}, {'麵', '面'}, {'麼', '么'},
		{'黨', '党'}, {'齋', '斋'}, {'齡', '龄'},
	}
	m := make(map[rune]rune, len(pairs))
	for _, p := range pairs {
		m[p[0]] = p[1]
	}
	return m
}

// NormalizeTitle folds Traditional->Simplified Chinese, lowercases ASCII, and strips punctuation/whitespace.
func NormalizeTitle(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		} else if r >= utf8.RuneSelf {
			r = unicode.ToLower(r)
			if simp, ok := tradToSimp[r]; ok {
				r = simp
			}
		}
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') ||
			(r >= utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul))) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// extractTitleSegments produces candidate title segments from both boundary heuristics and organizer.ParseMediaName.
func extractTitleSegments(title, subtitle string) []string {
	var p, ps organizer.ParsedName
	if title != "" {
		p = organizer.ParseMediaName(title)
	}
	hasPS := false
	if sanitized := sanitizeSubtitleForParse(subtitle); sanitized != "" {
		ps = organizer.ParseMediaName(sanitized)
		hasPS = true
	}
	return extractTitleSegmentsWithParsed(title, subtitle, p, ps, hasPS)
}

func extractTitleSegmentsWithParsed(title, subtitle string, p, ps organizer.ParsedName, hasPS bool) []string {
	var raw []string
	if title != "" {
		if t := strings.TrimSpace(p.Title); t != "" {
			raw = append(raw, t)
		}
		if alt := strings.TrimSpace(p.AlternateTitle); alt != "" {
			raw = append(raw, alt)
		}
		if seg := heuristicSegment(title); seg != "" {
			raw = append(raw, seg)
		}
	}
	if subtitle != "" {
		trimmedSub := strings.TrimSpace(subtitle)
		// PT Chinese subtitles often separate title from release notes by "/", "|", " - ", or "[".
		for idx, piece := range splitSubtitleHead(subtitle) {
			if seg := heuristicSegment(piece); seg != "" {
				raw = append(raw, seg)
			}
			var pieceParsed organizer.ParsedName
			if idx == 0 && hasPS && piece == trimmedSub {
				pieceParsed = ps
			} else {
				pieceParsed = organizer.ParseMediaName(sanitizeSubtitleForParse(piece))
			}
			if t := strings.TrimSpace(pieceParsed.Title); t != "" {
				raw = append(raw, t)
			}
		}
	}
	seen := make(map[string]bool, len(raw)*2)
	out := make([]string, 0, len(raw)*2)
	addSeg := func(s string) {
		s = strings.TrimSpace(s)
		norm := NormalizeTitle(s)
		if norm == "" || seen[norm] {
			return
		}
		seen[norm] = true
		out = append(out, s)
	}
	for _, s := range raw {
		addSeg(s)
		if cjkNumSeasonRE.MatchString(s) {
			addSeg(cjkNumSeasonRE.ReplaceAllString(s, " "))
		}
	}
	return out
}

func heuristicSegment(input string) string {
	s := strings.TrimSpace(input)
	if s == "" {
		return ""
	}
	// Strip leading bracket tags like [2026] or 【国剧】
	for strings.HasPrefix(s, "[") || strings.HasPrefix(s, "【") {
		var end int
		if strings.HasPrefix(s, "[") {
			end = strings.Index(s, "]")
		} else {
			end = strings.Index(s, "】")
			if end > 0 {
				end += len("】") - 1
			}
		}
		if end <= 0 {
			break
		}
		s = strings.TrimSpace(s[end+1:])
	}
	tokens := strings.Fields(heuristicSegmentReplacer.Replace(s))
	kept := make([]string, 0, len(tokens))
	for i, tok := range tokens {
		if i > 0 && segmentBoundaryRE.MatchString(tok) {
			break
		}
		if i == 0 && segmentBoundaryRE.MatchString(tok) && !isLikelyYearTitle(tokens) {
			break
		}
		kept = append(kept, tok)
	}
	return strings.TrimSpace(strings.Join(kept, " "))
}

func isLikelyYearTitle(tokens []string) bool {
	// e.g. "2012.2009.1080p..." -> first token is the title, second is release year.
	if len(tokens) >= 2 && isFourDigitYear(tokens[0]) && isFourDigitYear(tokens[1]) {
		return true
	}
	return false
}

func isFourDigitYear(s string) bool {
	if len(s) != 4 {
		return false
	}
	y, err := strconv.Atoi(s)
	return err == nil && y >= 1900 && y <= 2099
}

func splitSubtitleHead(sub string) []string {
	sub = strings.TrimSpace(sub)
	if sub == "" {
		return nil
	}
	seps := []string{"|", "/", "｜", " - "}
	parts := []string{sub}
	for _, sep := range seps {
		if idx := strings.Index(sub, sep); idx > 0 {
			parts = append(parts, strings.TrimSpace(sub[:idx]))
			rest := strings.TrimSpace(sub[idx+len(sep):])
			if rest != "" {
				parts = append(parts, rest)
			}
		}
	}
	for _, m := range subtitleParenAliasRE.FindAllStringSubmatch(sub, -1) {
		if len(m) > 1 {
			inner := strings.TrimSpace(m[1])
			if inner != "" {
				parts = append(parts, inner)
			}
		}
	}
	return parts
}

func hasMovieYearRange(text string) bool {
	m := movieYearRangeRE.FindStringSubmatch(text)
	if len(m) < 3 {
		return false
	}
	y1, _ := strconv.Atoi(m[1])
	y2, _ := strconv.Atoi(m[2])
	return y1 >= 1900 && y2 > y1
}

func extractCJKNumSeason(text string) int {
	m := cjkNumSeasonRE.FindStringSubmatch(text)
	if len(m) != 2 {
		return 0
	}
	return parseChineseSeasonNumber(m[1])
}

func parseChineseSeasonNumber(raw string) int {
	runes := []rune(strings.TrimSpace(raw))
	if len(runes) == 0 {
		return 0
	}
	if len(runes) == 1 {
		if runes[0] == '十' {
			return 10
		}
		return cnSeasonDigits[runes[0]]
	}
	if runes[0] == '十' && len(runes) == 2 {
		if d := cnSeasonDigits[runes[1]]; d > 0 {
			return 10 + d
		}
		return 0
	}
	if len(runes) == 2 && runes[1] == '十' {
		if d := cnSeasonDigits[runes[0]]; d > 0 {
			return d * 10
		}
		return 0
	}
	if len(runes) == 3 && runes[1] == '十' {
		hi := cnSeasonDigits[runes[0]]
		lo := cnSeasonDigits[runes[2]]
		if hi > 0 && lo > 0 {
			return hi*10 + lo
		}
	}
	return 0
}

func extractSeasonFromParentDirs(path string) (int, bool) {
	if !organizer.LooksLikeMediaPath(path) {
		return 0, false
	}
	norm := strings.ReplaceAll(path, "\\", "/")
	idx := strings.LastIndex(norm, "/")
	if idx <= 0 {
		return 0, false
	}
	parts := strings.Split(norm[:idx], "/")
	for i := len(parts) - 1; i >= 0; i-- {
		seg := strings.TrimSpace(parts[i])
		if seg == "" {
			continue
		}
		pd := organizer.ParseMediaName(seg)
		if pd.SeasonExplicit && pd.Season >= 0 {
			return pd.Season, true
		}
		if s := extractCJKNumSeason(seg); s > 0 {
			return s, true
		}
	}
	return 0, false
}

func extractUnicodeRomanSeason(text string) int {
	for _, r := range text {
		if s, ok := unicodeRomanSeasons[r]; ok {
			return s
		}
	}
	return 0
}

// extractEpisodesFromText parses single episode, episode ranges, and season-pack indicators.
func extractEpisodesFromText(title, subtitle string, seasonHint, episodeHint int) (season int, episodes []int, isPack bool, maxEpHint int) {
	p := organizer.ParseMediaName(title)
	var ps organizer.ParsedName
	hasPS := false
	if sanitized := sanitizeSubtitleForParse(subtitle); sanitized != "" {
		ps = organizer.ParseMediaName(sanitized)
		hasPS = true
	}
	season, _, episodes, isPack, maxEpHint = extractEpisodesFromParsed(title, subtitle, p, ps, hasPS, seasonHint, episodeHint)
	return season, episodes, isPack, maxEpHint
}

func extractEpisodesFromParsed(title, subtitle string, p, ps organizer.ParsedName, hasPS bool, seasonHint, episodeHint int) (season int, seasonExplicit bool, episodes []int, isPack bool, maxEpHint int) {
	combined := strings.TrimSpace(title + " " + subtitle)
	if p.SeasonExplicit {
		season = p.Season
		seasonExplicit = true
	}
	if !seasonExplicit {
		if s, ok := extractSeasonFromParentDirs(title); ok {
			season = s
			seasonExplicit = true
		}
	}
	if !seasonExplicit {
		if s := extractCJKNumSeason(title); s > 0 {
			season = s
			seasonExplicit = true
		}
	}
	if !seasonExplicit && subtitle != "" {
		if hasPS && ps.SeasonExplicit {
			season = ps.Season
			seasonExplicit = true
		}
		if !seasonExplicit {
			if s := extractCJKNumSeason(subtitle); s > 0 {
				season = s
				seasonExplicit = true
			}
		}
	}

	epSet := map[int]bool{}
	addRange := func(a, b int) {
		if a <= 0 || b < a || b-a > 500 {
			return
		}
		for e := a; e <= b; e++ {
			epSet[e] = true
		}
		if b > maxEpHint {
			maxEpHint = b
		}
	}

	// 若主标题已明确解析为单集分段（例如 S09E01-1 / S09E01-2），不要把 -1/-2 误当成连集范围 E01-E02
	isSingleEpPart := p.EpisodePart == "part" && p.EpisodePartNum > 0 && p.Episode > 0

	if !isSingleEpPart {
		if idx := seRangeRE.FindStringSubmatchIndex(combined); len(idx) >= 10 {
			tail := strings.ToLower(combined[idx[1]:])
			if !strings.HasPrefix(tail, "bit") && !strings.HasPrefix(tail, ".1") && !strings.HasPrefix(tail, ".0") {
				s, _ := strconv.Atoi(combined[idx[2]:idx[3]])
				a, _ := strconv.Atoi(combined[idx[4]:idx[5]])
				bStr := ""
				if idx[6] >= 0 && idx[7] >= 0 {
					bStr = combined[idx[6]:idx[7]]
				} else if idx[8] >= 0 && idx[9] >= 0 {
					bStr = combined[idx[8]:idx[9]]
				}
				b, _ := strconv.Atoi(bStr)
				if s >= 0 && !seasonExplicit {
					season = s
					seasonExplicit = true
				}
				if b > a && b-a <= 200 {
					addRange(a, b)
				}
			}
		} else if idx := epRangeOnlyRE.FindStringSubmatchIndex(combined); len(idx) >= 8 {
			tail := strings.ToLower(combined[idx[1]:])
			if !strings.HasPrefix(tail, "bit") && !strings.HasPrefix(tail, ".1") && !strings.HasPrefix(tail, ".0") {
				a, _ := strconv.Atoi(combined[idx[2]:idx[3]])
				bStr := ""
				if idx[4] >= 0 && idx[5] >= 0 {
					bStr = combined[idx[4]:idx[5]]
				} else if idx[6] >= 0 && idx[7] >= 0 {
					bStr = combined[idx[6]:idx[7]]
				}
				b, _ := strconv.Atoi(bStr)
				if b > a && b-a <= 200 {
					addRange(a, b)
				}
			}
		}
	}
	if m := cjkEpRangeRE.FindStringSubmatch(combined); len(m) == 3 {
		a, _ := strconv.Atoi(m[1])
		b, _ := strconv.Atoi(m[2])
		addRange(a, b)
	}
	if m := cjkTotalEpRE.FindStringSubmatch(combined); len(m) == 2 {
		n, _ := strconv.Atoi(m[1])
		if n > maxEpHint {
			maxEpHint = n
		}
		isPack = true
	}
	if m := cjkUpToEpRE.FindStringSubmatch(combined); len(m) == 2 {
		n, _ := strconv.Atoi(m[1])
		if n > maxEpHint {
			maxEpHint = n
		}
	}

	if len(epSet) == 0 {
		ep := p.Episode
		if ep == 0 && hasPS {
			ep = ps.Episode
		}
		if ep == 0 && episodeHint > 0 {
			ep = episodeHint
		}
		if ep > 0 {
			epSet[ep] = true
			if ep > maxEpHint {
				maxEpHint = ep
			}
		}
	}

	if len(epSet) > 0 && !seasonExplicit {
		if s := extractUnicodeRomanSeason(combined); s > 0 {
			season = s
			seasonExplicit = true
		}
	}
	if !seasonExplicit && seasonHint > 0 {
		season = seasonHint
	}

	if len(epSet) > 0 {
		episodes = make([]int, 0, len(epSet))
		for e := range epSet {
			episodes = append(episodes, e)
		}
		sort.Ints(episodes)
	}
	isSpecialZero := len(episodes) == 0 && specialEp0RE.MatchString(combined)
	if isSpecialZero {
		episodes = []int{0}
	}
	if len(episodes) == 0 && !isSpecialZero && (season > 0 || completePackRE.MatchString(combined)) {
		isPack = true
	}
	if len(episodes) > 1 {
		isPack = true
	}
	return season, seasonExplicit, episodes, isPack, maxEpHint
}

type seasonCombo struct {
	season int
	norm   string
}

type aliasSeasonMatch struct {
	raw    string
	season int
}

// PreparedMediaIdentity caches pre-normalized aliases and season-name combos so matching
// hundreds of candidates against the same MediaIdentity avoids redundant normalization work.
type PreparedMediaIdentity struct {
	Media        MediaIdentity
	aliases      []normAlias
	seasonCombos map[string]aliasSeasonMatch
}

// PrepareMediaIdentity precomputes normalized aliases, rune counts, and alias+season combos.
func PrepareMediaIdentity(media MediaIdentity) PreparedMediaIdentity {
	aliases := collectNormalizedAliases(media)
	var combos []seasonCombo
	for sn, sname := range media.SeasonNames {
		ns := NormalizeTitle(sname)
		if ns == "" {
			continue
		}
		if strings.HasPrefix(ns, "season") || strings.HasPrefix(ns, "第") {
			continue
		}
		combos = append(combos, seasonCombo{season: sn, norm: ns})
	}
	var comboMap map[string]aliasSeasonMatch
	if len(combos) > 0 && len(aliases) > 0 {
		// Sort combos deterministically by season number so map population is stable.
		sort.Slice(combos, func(i, j int) bool { return combos[i].season < combos[j].season })
		comboMap = make(map[string]aliasSeasonMatch, len(aliases)*len(combos))
		for _, al := range aliases {
			for _, sc := range combos {
				key := al.norm + sc.norm
				if _, exists := comboMap[key]; !exists {
					comboMap[key] = aliasSeasonMatch{raw: al.raw, season: sc.season}
				}
			}
		}
	}
	return PreparedMediaIdentity{
		Media:        media,
		aliases:      aliases,
		seasonCombos: comboMap,
	}
}

// MatchIdentity performs pure Level 1 identity matching (conservative: prefer miss over silent mismatch).
func MatchIdentity(media MediaIdentity, cand CandidateInput, parsed ParsedCandidate) IdentityMatch {
	return MatchPreparedIdentity(PrepareMediaIdentity(media), cand, parsed)
}

// MatchPreparedIdentity performs Level 1 identity matching using precomputed normalized aliases.
func MatchPreparedIdentity(pm PreparedMediaIdentity, cand CandidateInput, parsed ParsedCandidate) IdentityMatch {
	media := pm.Media
	// 1. Category & non-video coarse reject (never exclude documentary/anime because movies/TV often live there).
	cat := strings.ToLower(strings.TrimSpace(cand.Category))
	switch cat {
	case "music", "audio", "audiobook", "ebook", "book", "software", "game", "ost", "有声书", "有声小说", "电子书", "音乐":
		return IdentityMatch{RejectReason: "category_mismatch:non_video"}
	}
	if media.Kind == "movie" && cat == "tv" {
		return IdentityMatch{RejectReason: "category_mismatch:tv"}
	}
	if media.Kind == "tv" && cat == "movie" {
		return IdentityMatch{RejectReason: "category_mismatch:movie"}
	}
	if parsed.Resolution == "" && parsed.SourceTier == "" && parsed.VideoCodec == "" &&
		nonVideoAudiobookRE.MatchString(cand.Title+" "+cand.Subtitle) {
		return IdentityMatch{RejectReason: "non_video_audiobook"}
	}

	// 2. Movie multi-year anthology/collection guard (e.g., "Fast & Furious 2001-2023").
	if media.Kind == "movie" && parsed.YearRange {
		return IdentityMatch{RejectReason: "movie_year_range_collection"}
	}

	// 2b. Variety extra standalone release guard (e.g., 加更版/纯享版/VIP/Plus single release must not fulfill a main episode).
	if media.Kind == "tv" && parsed.IsVarietyExtra && !parsed.IsSeasonPack {
		label := strings.TrimSpace(parsed.VariantLabel)
		if label == "" {
			label = "extra"
		}
		return IdentityMatch{RejectReason: "variety_extra_variant:" + label}
	}

	// 3. External ID check: exact match wins; mismatch flags id_conflict without hard veto.
	idConflict := false
	if media.TMDBID > 0 && cand.TMDBID > 0 {
		if media.TMDBID == cand.TMDBID {
			// Guard against cross-kind TMDB ID collision (TMDB movie and TV IDs are separate namespaces).
			if media.Kind == "movie" && cat != "movie" && (parsed.Season > 0 || len(parsed.Episodes) > 0 || parsed.IsSeasonPack) {
				return IdentityMatch{RejectReason: "tmdb_cross_kind_tv_signal_on_movie"}
			}
			return finalizeUnitMatch(media, parsed, IdentityMatch{
				Matched:      true,
				ByExternalID: true,
				Confidence:   1.0,
				Coverage:     1.0,
				MatchedBy:    "tmdb_id",
			})
		}
		idConflict = true
	}
	if media.IMDbID != "" && cand.IMDbID != "" {
		if strings.EqualFold(strings.TrimSpace(media.IMDbID), strings.TrimSpace(cand.IMDbID)) {
			return finalizeUnitMatch(media, parsed, IdentityMatch{
				Matched:      true,
				ByExternalID: true,
				Confidence:   0.98,
				Coverage:     1.0,
				MatchedBy:    "imdb_id",
			})
		}
		idConflict = true
	}
	if media.DoubanID != "" && cand.DoubanID != "" {
		if strings.TrimSpace(media.DoubanID) == strings.TrimSpace(cand.DoubanID) {
			return finalizeUnitMatch(media, parsed, IdentityMatch{
				Matched:      true,
				ByExternalID: true,
				Confidence:   0.95,
				Coverage:     1.0,
				MatchedBy:    "douban_id",
			})
		}
		idConflict = true
	}

	// 4. Use precomputed normalized aliases from prepared media identity.
	aliases := pm.aliases
	if len(aliases) == 0 || len(parsed.TitleSegments) == 0 {
		return IdentityMatch{RejectReason: "no_aliases_or_segments"}
	}

	bestCov := 0.0
	bestAlias := ""
	bestBy := ""
	bestSeasonFromCombo := 0
	shortAliasRejected := false

	for _, rawSeg := range parsed.TitleSegments {
		segNorm := NormalizeTitle(rawSeg)
		if segNorm == "" {
			continue
		}
		// 4a. Season-name combo equation: O(1) lookup against precomputed alias+seasonName keys.
		if len(pm.seasonCombos) > 0 {
			if hit, ok := pm.seasonCombos[segNorm]; ok {
				bestCov = 1.0
				bestAlias = hit.raw
				bestBy = "alias_season_name"
				bestSeasonFromCombo = hit.season
				break
			}
		}

		segRunes := utf8.RuneCountInString(segNorm)

		for _, al := range aliases {
			alRunes := al.runes
			if alRunes == 0 {
				continue
			}

			// 4b. Coverage check: alias must be contained in segment (or vice versa for exact prefix)
			// and cover >= 60% of the longer side.
			if !strings.Contains(segNorm, al.norm) && !strings.Contains(al.norm, segNorm) {
				continue
			}

			// Short alias guard (<= 3 runes like "Up", "Her", "24", "色戒", "三体", "庆余年"):
			// require exact segment equality; for TV multi-season or undated releases allow year == 0 or year >= media.Year.
			if alRunes <= shortAliasMaxLen {
				yearOK := media.Year > 0 && parsed.Year == media.Year
				if !yearOK && media.Kind == "tv" && (parsed.Season > 0 || len(parsed.Episodes) > 0 || parsed.IsSeasonPack) {
					if parsed.Year == 0 || (media.Year > 0 && parsed.Year >= media.Year) {
						yearOK = true
					}
				}
				if segNorm != al.norm || !yearOK {
					shortAliasRejected = true
					continue
				}
			}

			cov := float64(minInt(alRunes, segRunes)) / float64(maxInt(alRunes, segRunes))
			if cov >= minAliasCoverage && cov > bestCov {
				bestCov = cov
				bestAlias = al.raw
				bestBy = "alias_coverage"
			}
		}
	}

	if bestCov < minAliasCoverage {
		if shortAliasRejected {
			return IdentityMatch{RejectReason: "short_alias_requires_exact_year"}
		}
		return IdentityMatch{RejectReason: "alias_coverage_below_threshold"}
	}

	// 5. Year constraints.
	// Movies require ±1 year; TV shows can release later seasons after premiere year,
	// but a release can never predate the show's premiere year by more than 1 year
	// (e.g., a 2021 live-action drama must never match a 2026 anime remake).
	if media.Year > 0 && parsed.Year > 0 {
		if media.Kind == "movie" {
			diff := media.Year - parsed.Year
			if diff < 0 {
				diff = -diff
			}
			if diff > movieYearTolerance {
				return IdentityMatch{RejectReason: fmt.Sprintf("movie_year_mismatch:%d!=%d", parsed.Year, media.Year)}
			}
		} else if media.Kind == "tv" && parsed.Year < media.Year-tvPremiereYearTolerance {
			return IdentityMatch{RejectReason: fmt.Sprintf("tv_year_before_premiere:%d<%d", parsed.Year, media.Year)}
		}
	}

	// 6. Animation vs. live-action disambiguation (only when TMDB GenreIDs are populated).
	if len(media.GenreIDs) > 0 {
		isAnim := hasGenreID(media.GenreIDs, tmdbGenreAnimation)
		candAnim := hasAnimationSignal(cat, cand.Title, cand.Subtitle)
		if !isAnim && candAnim && !mediaMentionsAnimation(media) {
			return IdentityMatch{RejectReason: "animation_signal_on_live_action"}
		}
		if isAnim && !candAnim && hasExplicitLiveActionSignal(cand.Title, cand.Subtitle) && !mediaMentionsLiveAction(media) {
			return IdentityMatch{RejectReason: "live_action_signal_on_animation"}
		}
	}

	conf := 0.70 + 0.25*bestCov
	if idConflict {
		conf *= 0.6
	}
	res := IdentityMatch{
		Matched:      true,
		IDConflict:   idConflict,
		Confidence:   conf,
		Coverage:     bestCov,
		MatchedAlias: bestAlias,
		MatchedBy:    bestBy,
	}
	if bestSeasonFromCombo > 0 && !parsed.SeasonExplicit && parsed.Season == 0 {
		parsed.Season = bestSeasonFromCombo
	}
	return finalizeUnitMatch(media, parsed, res)
}

func finalizeUnitMatch(media MediaIdentity, parsed ParsedCandidate, m IdentityMatch) IdentityMatch {
	if media.Kind == "movie" {
		// Reject obvious multi-episode TV releases for a movie unless matched by exact TMDB ID.
		if !m.ByExternalID && (parsed.Season > 0 || len(parsed.Episodes) > 0) {
			return IdentityMatch{RejectReason: "tv_unit_on_movie"}
		}
		m.Season = 0
		m.Episodes = []int{0}
		m.IsSeasonPack = false
		return m
	}

	season := parsed.Season
	if !parsed.SeasonExplicit && season == 0 {
		season = 1
	}
	m.Season = season
	m.Episodes = parsed.Episodes
	m.IsSeasonPack = parsed.IsSeasonPack || len(parsed.Episodes) == 0
	return m
}

type normAlias struct {
	raw   string
	norm  string
	runes int
}

func collectNormalizedAliases(media MediaIdentity) []normAlias {
	inputs := make([]string, 0, len(media.Aliases)+2)
	if media.Title != "" {
		inputs = append(inputs, media.Title)
	}
	if media.OriginalTitle != "" {
		inputs = append(inputs, media.OriginalTitle)
	}
	inputs = append(inputs, media.Aliases...)
	seen := make(map[string]bool, len(inputs))
	out := make([]normAlias, 0, len(inputs))
	for _, raw := range inputs {
		norm := NormalizeTitle(raw)
		if norm == "" || seen[norm] {
			continue
		}
		seen[norm] = true
		out = append(out, normAlias{raw: raw, norm: norm, runes: utf8.RuneCountInString(norm)})
	}
	return out
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func hasGenreID(ids []int, target int) bool {
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}

func hasAnimationSignal(cat, title, subtitle string) bool {
	switch strings.ToLower(strings.TrimSpace(cat)) {
	case "anime", "animation", "动漫", "动画", "国漫":
		return true
	}
	combined := strings.TrimSpace(title + " " + subtitle)
	if combined == "" {
		return false
	}
	if explicitAnimationTagRE.MatchString(combined) {
		return true
	}
	// Strip known live-action phrases like "动画特效"/"动画改编" before checking bare "动画".
	cleaned := animationFalsePositiveRE.ReplaceAllString(combined, " ")
	return animationKeywordRE.MatchString(cleaned)
}

func hasExplicitLiveActionSignal(title, subtitle string) bool {
	combined := strings.TrimSpace(title + " " + subtitle)
	if combined == "" {
		return false
	}
	if explicitLiveActionTagRE.MatchString(combined) {
		return true
	}
	// PT subtitles frequently include explicit genre metadata like "类型:剧情/武侠/古装 主演:...".
	// If an explicit genre list is present and omits animation, treat it as a live-action signal.
	for _, m := range ptGenreFieldRE.FindAllStringSubmatch(combined, -1) {
		if len(m) < 2 {
			continue
		}
		segment := strings.TrimSpace(m[1])
		if loc := ptGenreFieldStopRE.FindStringIndex(segment); loc != nil {
			segment = strings.TrimSpace(segment[:loc[0]])
		}
		if utf8.RuneCountInString(segment) < 2 {
			continue
		}
		if !hasAnimationSignal("", segment, "") {
			return true
		}
	}
	return false
}

func mediaMentionsAnimation(media MediaIdentity) bool {
	if hasAnimationSignal("", media.Title, media.OriginalTitle) {
		return true
	}
	for _, al := range media.Aliases {
		if hasAnimationSignal("", al, "") {
			return true
		}
	}
	return false
}

func mediaMentionsLiveAction(media MediaIdentity) bool {
	if explicitLiveActionTagRE.MatchString(media.Title + " " + media.OriginalTitle) {
		return true
	}
	for _, al := range media.Aliases {
		if explicitLiveActionTagRE.MatchString(al) {
			return true
		}
	}
	return false
}
