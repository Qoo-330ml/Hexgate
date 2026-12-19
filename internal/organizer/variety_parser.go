package organizer

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
)

var (
	// 严格区分“第X季”与“第X期”：季永远是 Season，期按语境判别（无其他集号或已有季号时为综艺 Episode）。
	cjkStrictSeasonOnlyRe = regexp.MustCompile(`第\s*(\d{1,4})\s*季`)
	cjkStrictNumSeasonRe  = regexp.MustCompile(`第\s*([一二三四五六七八九十两兩]{1,3})\s*季`)
	cjkPeriodNumRe        = regexp.MustCompile(`第\s*(\d{1,4})\s*期`)
	cjkPeriodChineseRe    = regexp.MustCompile(`第\s*([一二三四五六七八九十两兩]{1,3})\s*期`)

	// 播出日期：YYYY-MM-DD / YYYY.MM.DD / YYYY_MM_DD、YYYY年MM月DD日、YYYYMMDD、YYMMDD（6位需有剧集线索；兼容末尾“期”及紧贴上/中/下）
	airDateSepRe = regexp.MustCompile(`(?:^|[\s._\-\[\(（【])((?:19|20)\d{2})[.\-_](0[1-9]|1[0-2])[.\-_](0[1-9]|[12]\d|3[01])期?(?:$|[\s._\-\]\)）】])`)
	airDateCJKRe = regexp.MustCompile(`((?:19|20)\d{2})\s*年\s*(\d{1,2})\s*月\s*(\d{1,2})\s*[日号]期?`)
	airDate8Re   = regexp.MustCompile(`(?:^|[\s._\-\[\(（【])((?:19|20)\d{2})(0[1-9]|1[0-2])(0[1-9]|[12]\d|3[01])期?`)
	airDate6Re   = regexp.MustCompile(`(?:^|[\s._\-\[\(（【])(\d{2})(0[1-9]|1[0-2])(0[1-9]|[12]\d|3[01])期?(?:$|[\s._\-\]\)）】])`)

	// 紧贴 SxxExx / EPxx 的分段后缀：E01a / E01b / E01-1 / E01_2 / EP03.1
	adjacentAlphaPartRe  = regexp.MustCompile(`^([a-fA-F])(?:$|[\s._\-\]\)）】])`)
	adjacentSubNumPartRe = regexp.MustCompile(`^([._-])([1-6])(?:$|[\s._\-\]\)）】])`)
	adjacentCJKPartRe    = regexp.MustCompile(`^(?:[\s._\-]*)?(?:[(（\[【]\s*)?(上|中|下|前[篇編部]|[后後][篇編部])(?:集|篇|編|部)?(?:\s*[)）\]】])?(?:$|[\s._\-\])）】:：+＋&/|])`)

	// 后置任意位置的显式 Part / Pt / P 分段标记
	anyPartTokenRe = regexp.MustCompile(`(?i)(?:^|[\s._\-\[(（【])(?:(part|pt)[\s._-]*(\d{1,2}|[ivxlcdm]+)|(p)([1-6]))(?:$|[\s._\-\])）】])`)

	// 括号内独立中文分段：(上) / （中） / [下] / 【上集】 / （前篇） / （後篇）
	bracketCJKPartRe = regexp.MustCompile(`[(（\[【]\s*(上|中|下|前[篇編部]|[后後][篇編部])(?:集|篇|編|部)?\s*[)）\]】]`)
	// 分隔符隔离的中文分段（只在集/期/日期/先导位置之后检索，防止误伤片名如“海上钢琴师”）
	isolatedCJKPartRe = regexp.MustCompile(`(?:^|[\s._\-\[(（【+＋&/|])(上|中|下|前[篇編部]|[后後][篇編部])(?:集|篇|編|部)?(?:$|[\s._\-\])）】:：+＋&/|])`)

	// 先导片关键词
	pilotKeywordRe = regexp.MustCompile(`(?i)(先导片|先导集|先导预告|超前企划|超前聚会|超前营业|发布会|看片会)|(?:^|[\s._\-\[\(（【])(pilot|prologue)(?:$|[\s._\-\]\)）】])`)

	// 中文衍生变体关键词（长词优先；“特辑”仅匹配明确衍生复合词，避免误杀日综每期主题如“漫才爱好者芸人特辑”）
	cjkVariantRe = regexp.MustCompile(`(?i)(会员加更|会员Plus|会员专享|SVIP尊享|VIP尊享|尊享加长版|未播花絮|未播片段|舞台纯享|单人CUT|彩蛋特辑|复盘特辑|幕后特辑|花絮特辑|番外特辑|未播特辑|会员特辑|衍生特辑|特别特辑|加更版|加更|会员版|尊享版|纯享版|纯享|陪看版|陪看|大神版|案件还原|番外篇|番外|未播|花絮|彩蛋|直拍|衍生)`)

	// 英文衍生变体关键词（要求分隔符边界，且仅用于剧集/综艺上下文）
	latinVariantRe = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])(extra|special|bonus|sp)[\s._-]*(\d{1,3}|[ivxlcdm]+)?(?:$|[\s._\-\]\)）】])|(?:^|[\s._\-\[\(（【])(plus|svip|vip|pure[\s._-]*cut|pure|stage[\s._-]*cut|focus[\s._-]*cam|fan[\s._-]*cam|solo[\s._-]*cam|vertical[\s._-]*cam|after[\s._-]*show|behind[\s._-]*the[\s._-]*scenes)(?:$|[\s._\-\]\)）】])`)

	// 无正片集号时的独立 OVA / OAD / SP01 特典标记（避免误伤 "[OVA] 剧名.S01E01" 或 "[SP] 神探夏洛克.S02E01"）
	ovaOadRe       = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])(?:(ova|oad)[\s._-]*(\d{1,2})?|(sp)[\s._-]*(\d{1,2}))(?:$|[\s._\-\]\)）】])`)
	standaloneSPRe = regexp.MustCompile(`(?i)[\s._\-\[\(（【](sp)(?:$|[\s._\-\]\)）】])`)

	// 番剧半集总集篇（如 " - 11.5 [1080P]" / "[12.5][WebRip]"）
	halfEpisodeMarkerRe = regexp.MustCompile(`(?i)(?:[\s._\-]+\-\s*|\[\s*|【\s*|[\s._\-](?:e|ep))(\d{1,3})\.5(?:v\d)?(?:\s*[\]】]|[\s._\-]+(?:[\[\(（【]|1080p|720p|2160p|4k|web|bd|hevc|x264|x265|baha))`)

	completeSeasonPackRe = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])complete(?:$|[\s._\-\]\)）】])`)

	// 真正的样片/片头/广告/BD菜单（永远直接跳过，不归入 extras；menu 限制 1-2 位菜单编号以免误杀电影《The Menu 2022》）
	hardSkipSampleRe = regexp.MustCompile(`(?i)(?:^|[\s._\-\[\(（【])(?:sample|trailer|teaser|preview|ncop\d*|nced\d*|pv\d*|cm\d*|bdmenu\d*|dvdmenu\d*|menu[\s._-]?\d{1,2})(?:$|[\s._\-\]\)）】])|(?:预告片|宣传片|样片)`)
)

// ContentKind constants for ParsedName.
const (
	ContentKindMain   = "main"
	ContentKindPilot  = "pilot"
	ContentKindExtra  = "extra"
	ContentKindSample = "sample"
)

func isValidCalendarDate(year, month, day int) bool {
	maxYear := time.Now().Year() + 2
	if year < 1990 || year > maxYear || month < 1 || month > 12 || day < 1 || day > 31 {
		return false
	}
	t := time.Date(year, time.Month(month), day, 0, 0, 0, 0, time.UTC)
	return t.Year() == year && int(t.Month()) == month && t.Day() == day
}

func isValidAirDateRightBoundary(rest string) bool {
	if rest == "" {
		return true
	}
	for _, r := range rest {
		switch r {
		case ' ', '\t', '.', '_', '-', ']', ')', '）', '】', '(', '（', '[', '【', '上', '中', '下', '+', '＋', '&', '/', '|':
			return true
		default:
			return false
		}
	}
	return true
}

// extractAirDate extracts an episode broadcast date (YYYY-MM-DD) from a filename.
func extractAirDate(base string, hasEpisodeHint bool) (string, int, []int) {
	if loc := airDateSepRe.FindStringSubmatchIndex(base); len(loc) >= 8 {
		y, _ := strconv.Atoi(base[loc[2]:loc[3]])
		m, _ := strconv.Atoi(base[loc[4]:loc[5]])
		d, _ := strconv.Atoi(base[loc[6]:loc[7]])
		if isValidCalendarDate(y, m, d) {
			return fmt.Sprintf("%04d-%02d-%02d", y, m, d), y, []int{loc[2], loc[1]}
		}
	}
	if loc := airDateCJKRe.FindStringSubmatchIndex(base); len(loc) >= 8 {
		y, _ := strconv.Atoi(base[loc[2]:loc[3]])
		m, _ := strconv.Atoi(base[loc[4]:loc[5]])
		d, _ := strconv.Atoi(base[loc[6]:loc[7]])
		if isValidCalendarDate(y, m, d) {
			return fmt.Sprintf("%04d-%02d-%02d", y, m, d), y, []int{loc[2], loc[1]}
		}
	}
	for _, loc := range airDate8Re.FindAllStringSubmatchIndex(base, -1) {
		if len(loc) < 8 || !isValidAirDateRightBoundary(base[loc[1]:]) {
			continue
		}
		y, _ := strconv.Atoi(base[loc[2]:loc[3]])
		m, _ := strconv.Atoi(base[loc[4]:loc[5]])
		d, _ := strconv.Atoi(base[loc[6]:loc[7]])
		if isValidCalendarDate(y, m, d) {
			return fmt.Sprintf("%04d-%02d-%02d", y, m, d), y, []int{loc[2], loc[1]}
		}
	}
	if hasEpisodeHint {
		if loc := airDate6Re.FindStringSubmatchIndex(base); len(loc) >= 8 {
			yy, _ := strconv.Atoi(base[loc[2]:loc[3]])
			m, _ := strconv.Atoi(base[loc[4]:loc[5]])
			d, _ := strconv.Atoi(base[loc[6]:loc[7]])
			y := 2000 + yy
			if isValidCalendarDate(y, m, d) {
				return fmt.Sprintf("%04d-%02d-%02d", y, m, d), y, []int{loc[2], loc[7]}
			}
		}
	}
	return "", 0, nil
}

// extractCJKPeriodNumber extracts "第03期" / "第三期" and returns its number and match index.
func extractCJKPeriodNumber(base string) (int, []int) {
	if loc := cjkPeriodNumRe.FindStringSubmatchIndex(base); len(loc) >= 4 {
		n, err := strconv.Atoi(base[loc[2]:loc[3]])
		if err == nil && n > 0 {
			return n, []int{loc[0], loc[1]}
		}
	}
	if loc := cjkPeriodChineseRe.FindStringSubmatchIndex(base); len(loc) >= 4 {
		if n := parseChineseNumeralSeason(base[loc[2]:loc[3]]); n > 0 {
			return n, []int{loc[0], loc[1]}
		}
	}
	return 0, nil
}

// findEpisodeAnchorEnd finds the byte index immediately following the primary episode/period/date marker.
func findEpisodeAnchorEnd(base string, airDateLoc []int) int {
	for _, re := range []*regexp.Regexp{seasonEpisodeRe, seasonEpisodeNoERe, seasonXEpisodeRe, explicitEpisodeRe, cjkEpisodeRangeRe, cjkEpisodeRe, cjkNumEpisodeRe} {
		if loc := re.FindStringIndex(base); len(loc) > 0 {
			end := loc[1]
			if re == seasonEpisodeRe || re == explicitEpisodeRe || re == seasonXEpisodeRe {
				pos := end
				if pos > 0 && pos <= len(base) {
					switch base[pos-1] {
					case '-', '~', '&', '+', 'x', 'X':
						pos--
					}
				}
				for pos < len(base) {
					sub := multiEpisodeTailRe.FindStringSubmatchIndex(base[pos:])
					if len(sub) < 4 {
						if re == seasonXEpisodeRe {
							sub = multiEpisodeXTailRe.FindStringSubmatchIndex(base[pos:])
						} else {
							sub = multiEpisodeBareTailRe.FindStringSubmatchIndex(base[pos:])
						}
					}
					if len(sub) < 4 {
						break
					}
					pos += sub[3]
					end = pos
				}
			}
			return end
		}
	}
	if _, loc := extractCJKPeriodNumber(base); len(loc) > 0 {
		return loc[1]
	}
	if len(airDateLoc) == 2 {
		return airDateLoc[1]
	}
	return -1
}

func cjkPartToNum(s string) int {
	switch strings.TrimSpace(s) {
	case "上", "前", "前篇", "前編", "前部":
		return 1
	case "中", "中篇", "中編", "中部":
		return 2
	case "下", "后", "後", "后篇", "後篇", "后編", "後編", "后部", "後部":
		return 3
	default:
		return 0
	}
}

func normalizeVariantLabel(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	lower := strings.ToLower(s)
	switch lower {
	case "加更版", "加更":
		return "加更"
	case "纯享版", "纯享":
		return "纯享"
	case "会员版", "尊享版", "会员专享", "svip尊享", "vip尊享", "尊享加长版":
		return "会员版"
	case "会员plus", "会员加更":
		return "会员Plus"
	case "陪看版", "陪看":
		return "陪看"
	case "番外篇", "番外":
		return "番外"
	case "未播花絮", "未播片段", "未播":
		return "未播"
	case "单人cut":
		return "单人CUT"
	case "plus":
		return "Plus"
	case "vip":
		return "VIP"
	case "svip":
		return "SVIP"
	case "pure", "pure cut", "pure.cut", "pure-cut", "pure_cut":
		return "纯享"
	case "stage cut", "stage.cut", "stage-cut", "stage_cut":
		return "舞台纯享"
	case "focus cam", "focus.cam", "focus-cam", "focus_cam",
		"fan cam", "fan.cam", "fan-cam", "fan_cam", "fancam",
		"solo cam", "solo.cam", "solo-cam", "solo_cam",
		"vertical cam", "vertical.cam", "vertical-cam", "vertical_cam":
		return "直拍"
	case "aftershow", "after show", "after.show", "after-show", "after_show":
		return "AfterShow"
	case "behindthescenes", "behind the scenes", "behind.the.scenes", "behind-the-scenes", "behind_the_scenes":
		return "花絮"
	case "pilot", "prologue":
		return "先导片"
	default:
		return s
	}
}

// extractVarietyMarkers enriches ParsedName with episode parts (上/中/下/a/b/c/-1/-2/Pt1/P1),
// pilot markers (E00/先导片/超前企划), and variety extras (加更/纯享/Plus/VIP/Extra/Special/Bonus).
func extractVarietyMarkers(base string, parsed *ParsedName, airDateLoc []int) {
	if hardSkipSampleRe.MatchString(base) {
		parsed.ContentKind = ContentKindSample
		parsed.EpisodePart = "sample"
		return
	}
	hasTVContext := parsed.Season > 0 || parsed.Episode > 0 || parsed.AirDate != "" || hasExplicitEpisodeMarker(base) || hasExplicitSeasonMarker(base)

	// 整季合集目录名（如 S09.2024.Complete.Plus.Extras）不是单集衍生文件，不标记为 extra
	if parsed.Episode == 0 && parsed.AirDate == "" && completeSeasonPackRe.MatchString(base) {
		if hasTVContext {
			parsed.ContentKind = ContentKindMain
		}
		return
	}

	// 1. 先检查传统紧跟 SxxExx 的 Part/Extra/Special/Bonus（确保完全兼容既有测试行为）
	if parsed.Season > 0 {
		suffix, part, num := extractEpisodeSuffix(base)
		if part != "" {
			parsed.EpisodeSuffix = suffix
			parsed.EpisodePart = part
			parsed.EpisodePartNum = num
			switch part {
			case "extra", "special", "bonus":
				parsed.ContentKind = ContentKindExtra
				parsed.VariantLabel = suffix
			case "part":
				parsed.ContentKind = ContentKindMain
			}
		}
	}

	// 2. 识别先导片 / E00
	pilotLoc := pilotKeywordRe.FindStringSubmatchIndex(base)
	if len(pilotLoc) >= 6 {
		label := ""
		if pilotLoc[2] >= 0 && pilotLoc[3] >= 0 {
			label = base[pilotLoc[2]:pilotLoc[3]]
		} else if pilotLoc[4] >= 0 && pilotLoc[5] >= 0 {
			label = base[pilotLoc[4]:pilotLoc[5]]
		}
		if parsed.ContentKind != ContentKindExtra {
			parsed.ContentKind = ContentKindPilot
			parsed.VariantLabel = normalizeVariantLabel(label)
		}
	} else if parsed.Episode == 0 && (parsed.SeasonExplicit || hasExplicitEpisodeMarker(base)) && parsed.Season > 0 && parsed.ContentKind == "" {
		// 显式 S01E00 未写中文“先导片”也视为先导集
		if hasExplicitEpisodeMarker(base) {
			parsed.ContentKind = ContentKindPilot
			if parsed.VariantLabel == "" {
				parsed.VariantLabel = "先导片"
			}
		}
	}

	// 3. 识别中文/英文衍生变体词（加更/纯享/会员版/Plus/VIP/花絮/彩蛋/未播/大神版 等）
	if parsed.ContentKind != ContentKindExtra {
		if m := cjkVariantRe.FindStringSubmatch(base); len(m) > 1 {
			parsed.ContentKind = ContentKindExtra
			parsed.EpisodePart = "extra"
			parsed.VariantLabel = normalizeVariantLabel(m[1])
		} else if parsed.Episode == 0 && !hasExplicitEpisodeMarker(base) && halfEpisodeMarkerRe.MatchString(base) {
			if m := halfEpisodeMarkerRe.FindStringSubmatch(base); len(m) > 1 {
				if ep, err := strconv.Atoi(m[1]); err == nil && ep > 0 && ep < 1000 {
					if parsed.Season <= 0 {
						parsed.Season = 1
					}
					parsed.Episode = ep
					parsed.ContentKind = ContentKindExtra
					parsed.EpisodePart = "special"
					parsed.VariantLabel = fmt.Sprintf("SP%d.5", ep)
				}
			}
		} else if parsed.Episode == 0 && !hasExplicitEpisodeMarker(base) && ovaOadRe.MatchString(base) {
			if m := ovaOadRe.FindStringSubmatch(base); len(m) > 4 {
				kind := strings.ToUpper(m[1])
				numStr := m[2]
				if kind == "" {
					kind = strings.ToUpper(m[3])
					numStr = m[4]
				}
				parsed.ContentKind = ContentKindExtra
				parsed.EpisodePart = "special"
				if numStr != "" {
					if n, err := strconv.Atoi(numStr); err == nil && n > 0 {
						parsed.EpisodePartNum = n
						parsed.EpisodeSuffix = fmt.Sprintf("%s%02d", kind, n)
						parsed.VariantLabel = parsed.EpisodeSuffix
					}
				}
				if parsed.VariantLabel == "" {
					parsed.VariantLabel = kind
				}
			}
		} else if parsed.Episode == 0 && !hasExplicitEpisodeMarker(base) && standaloneSPRe.MatchString(base) {
			if loc := standaloneSPRe.FindStringSubmatchIndex(base); len(loc) >= 4 {
				// 仅当 SP 出现在剧名之后（而非最开头的前置标签 [SP]）时判定为独立 SP 特典
				if strings.TrimSpace(removeDecorativeBrackets(base[:loc[0]])) != "" {
					parsed.ContentKind = ContentKindExtra
					parsed.EpisodePart = "special"
					parsed.VariantLabel = "SP"
				}
			}
		} else if hasTVContext {
			if loc := latinVariantRe.FindStringSubmatchIndex(base); len(loc) >= 8 {
				if loc[2] >= 0 && loc[3] >= 0 {
					kind := strings.ToLower(base[loc[2]:loc[3]])
					// S06E00.SP / Pilot.SP 已明确识别为先导片时，不因通用 SP 缩写降级成 extra，保留先导片以便对齐 TMDB Season 0
					if !(kind == "sp" && parsed.ContentKind == ContentKindPilot) {
						numStr := ""
						if loc[4] >= 0 && loc[5] >= 0 {
							numStr = base[loc[4]:loc[5]]
						}
						parsed.ContentKind = ContentKindExtra
						if kind == "sp" {
							parsed.EpisodePart = "special"
						} else {
							parsed.EpisodePart = kind
						}
						if numStr != "" {
							if n := parseEpisodePartNumber(numStr); n > 0 {
								parsed.EpisodePartNum = n
								if kind == "sp" {
									parsed.EpisodeSuffix = fmt.Sprintf("SP%02d", n)
								} else {
									parsed.EpisodeSuffix = normalizeEpisodeSuffix(kind, numStr)
								}
								parsed.VariantLabel = parsed.EpisodeSuffix
							}
						}
						if parsed.VariantLabel == "" {
							if kind == "sp" {
								parsed.VariantLabel = "SP"
							} else {
								parsed.VariantLabel = strings.ToUpper(kind[:1]) + kind[1:]
							}
						}
					}
				} else if loc[6] >= 0 && loc[7] >= 0 {
					raw := base[loc[6]:loc[7]]
					parsed.ContentKind = ContentKindExtra
					parsed.EpisodePart = "extra"
					parsed.VariantLabel = normalizeVariantLabel(raw)
				}
			}
		}
	}

	// 4. 识别正片分段（上/中/下、a/b/c、-1/-2、Part/Pt/P1）
	// 即便是 pilot 或 extra，也可能自身拆了上/下（如 先导片上 / 加更.Part2），记录 EpisodePartNum 以便防撞名。
	if parsed.EpisodePartNum == 0 || (parsed.EpisodePart != "part" && parsed.ContentKind != ContentKindExtra) {
		partNum := extractFlexiblePartNumber(base, airDateLoc, pilotLoc, hasTVContext)
		if partNum > 0 {
			parsed.EpisodePartNum = partNum
			if parsed.ContentKind != ContentKindExtra {
				parsed.EpisodePart = "part"
				parsed.EpisodeSuffix = fmt.Sprintf("Part%d", partNum)
				if parsed.ContentKind == "" {
					parsed.ContentKind = ContentKindMain
				}
			}
		}
	}

	if parsed.ContentKind == "" && hasTVContext {
		parsed.ContentKind = ContentKindMain
	}
}

// extractFlexiblePartNumber extracts part number from adjacent suffixes (E01a, E01-1, 第3期上),
// bracketed CJK parts ((上)/(下)), or trailing Part/Pt/P/上/中/下 tokens.
func extractFlexiblePartNumber(base string, airDateLoc []int, pilotLoc []int, hasTVContext bool) int {
	anchorEnd := findEpisodeAnchorEnd(base, airDateLoc)
	if anchorEnd > 0 && anchorEnd <= len(base) {
		tail := base[anchorEnd:]

		// A. 紧贴集号后的单字母：S05E01a / S04E02B / EP01c
		if m := adjacentAlphaPartRe.FindStringSubmatch(tail); len(m) > 1 {
			ch := unicode.ToLower(rune(m[1][0]))
			if ch >= 'a' && ch <= 'f' {
				return int(ch-'a') + 1
			}
		}

		// B. 紧贴集号后的子序号：S09E01-1 / S09E01_2 / S04.EP03.1
		if m := adjacentSubNumPartRe.FindStringSubmatch(tail); len(m) > 2 {
			sep := m[1]
			n, _ := strconv.Atoi(m[2])
			afterIdx := len(m[0])
			afterTail := ""
			if afterIdx <= len(tail) {
				afterTail = strings.ToLower(tail[afterIdx:])
			}
			// 排除类似 ".5.1" 声道或后接 "bit"/"fps"/"k"/"p"
			if !(sep == "." && (strings.HasPrefix(afterTail, "0") || strings.HasPrefix(afterTail, "1"))) &&
				!strings.HasPrefix(afterTail, "bit") &&
				!strings.HasPrefix(afterTail, "fps") {
				return n
			}
		}

		// C. 紧贴集/期号后的中文分段：第03期上 / 第2期（下） / E01上 / S09E02.上
		if m := adjacentCJKPartRe.FindStringSubmatch(tail); len(m) > 1 {
			if n := cjkPartToNum(m[1]); n > 0 {
				return n
			}
		}
	}

	// D. 紧贴先导词后的中文分段：先导片上 / 先导集.上
	if len(pilotLoc) >= 2 && pilotLoc[1] > 0 && pilotLoc[1] <= len(base) {
		if m := adjacentCJKPartRe.FindStringSubmatch(base[pilotLoc[1]:]); len(m) > 1 {
			if n := cjkPartToNum(m[1]); n > 0 {
				return n
			}
		}
	}

	// E. 括号独立包裹的中文分段：(上) / （下） / [中]
	if hasTVContext {
		if m := bracketCJKPartRe.FindStringSubmatch(base); len(m) > 1 {
			if n := cjkPartToNum(m[1]); n > 0 {
				return n
			}
		}
	}

	// F. 锚点之后任意位置的 Part / Pt / P1 或独立中文 上/中/下
	searchStart := anchorEnd
	if searchStart < 0 && len(pilotLoc) >= 2 {
		searchStart = pilotLoc[1]
	}
	if searchStart >= 0 && searchStart < len(base) {
		tail := base[searchStart:]
		if m := anyPartTokenRe.FindStringSubmatch(tail); len(m) > 4 {
			if m[1] != "" && m[2] != "" {
				if n := parseEpisodePartNumber(m[2]); n > 0 {
					return n
				}
			}
			if m[3] != "" && m[4] != "" {
				if n, err := strconv.Atoi(m[4]); err == nil && n > 0 {
					return n
				}
			}
		}
		if m := isolatedCJKPartRe.FindStringSubmatch(tail); len(m) > 1 {
			if n := cjkPartToNum(m[1]); n > 0 {
				return n
			}
		}
	}

	return 0
}

// isHardSampleOrTrailer returns true for genuine sample/NCOP/NCED/trailer files that should
// always be skipped rather than archived into extras/.
func isHardSampleOrTrailer(name string) bool {
	stem := strings.TrimSpace(strings.TrimSuffix(name, ".mkv"))
	if idx := strings.LastIndex(name, "."); idx > 0 {
		stem = strings.TrimSpace(name[:idx])
	}
	if stem == "" {
		return false
	}
	return hardSkipSampleRe.MatchString(stem)
}

// ShouldArchiveToExtras reports whether a non-main parsed item should be archived into
// <show>/extras/ (Scheme B) rather than skipped completely.
func ShouldArchiveToExtras(parsed ParsedName, fileName string) bool {
	if parsed.ContentKind == ContentKindSample || isHardSampleOrTrailer(fileName) {
		return false
	}
	if parsed.ArchiveToExtras {
		return true
	}
	if parsed.ContentKind == ContentKindExtra {
		return true
	}
	switch parsed.EpisodePart {
	case "extra", "special", "bonus":
		return true
	}
	return false
}

// FormatExtraFileNameWithFields formats a filename placed inside <show>/extras/.
func FormatExtraFileNameWithFields(match *TMDBMatch, parsed ParsedName, ext string, fields []string) string {
	name := safe115Name(match.Title)
	parts := []string{name}

	if parsed.Season > 0 && (parsed.Episode > 0 || parsed.ContentKind == ContentKindPilot) {
		parts = append(parts, fmt.Sprintf("S%02dE%02d", parsed.Season, parsed.Episode))
	} else if parsed.AirDate != "" {
		parts = append(parts, parsed.AirDate)
	}

	label := strings.TrimSpace(parsed.VariantLabel)
	if label == "" {
		if parsed.ContentKind == ContentKindPilot {
			label = "先导片"
		} else if parsed.EpisodeSuffix != "" {
			label = parsed.EpisodeSuffix
		} else {
			label = "Extra"
		}
	}
	parts = append(parts, safe115Name(label))

	// 若同一个衍生变体也拆成了上/下（例如加更上、加更下），保留 part 序号防止撞名；
	// 自身已带编号的 Extra01/Special01/Bonus01/OVA01/OAD01/SP02 不再重复拼 partN。
	lowerLabel := strings.ToLower(label)
	labelHasNumberedCode := strings.Contains(lowerLabel, "extra") ||
		strings.Contains(lowerLabel, "special") ||
		strings.Contains(lowerLabel, "bonus") ||
		strings.HasPrefix(lowerLabel, "ova") ||
		strings.HasPrefix(lowerLabel, "oad") ||
		strings.HasPrefix(lowerLabel, "sp")
	if parsed.EpisodePartNum > 0 && !labelHasNumberedCode {
		parts = append(parts, fmt.Sprintf("part%d", parsed.EpisodePartNum))
	}

	parts = append(parts, mediaTagsForFields(parsed, fields)...)
	return joinNameParts(parts...) + ext
}
