package organizer

import (
	"fmt"
	"strings"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func movieBaseName(match *TMDBMatch) string {
	name := safe115Name(match.Title)
	if match.Year > 0 {
		return fmt.Sprintf("%s (%d)", name, match.Year)
	}
	return name
}

func FormatMovieFileName(match *TMDBMatch, parsed ParsedName, ext string) string {
	return FormatMovieFileNameWithFields(match, parsed, ext, nil)
}

func FormatMovieFileNameWithFields(match *TMDBMatch, parsed ParsedName, ext string, fields []string) string {
	parts := []string{movieBaseName(match)}
	if parsed.MoviePart != "" {
		parts = append(parts, parsed.MoviePart)
	}
	parts = append(parts, mediaTagsForFields(parsed, fields)...)
	return joinNameParts(parts...) + ext
}

func FormatEpisodeFileName(match *TMDBMatch, parsed ParsedName, ext string) string {
	return FormatEpisodeFileNameWithFields(match, parsed, ext, nil)
}

func FormatEpisodeFileNameWithFields(match *TMDBMatch, parsed ParsedName, ext string, fields []string) string {
	episodeName := fmt.Sprintf("S%02dE%02d", parsed.Season, parsed.Episode)
	if parsed.EpisodeEnd > parsed.Episode {
		episodeName = fmt.Sprintf("S%02dE%02d-E%02d", parsed.Season, parsed.Episode, parsed.EpisodeEnd)
	}
	// 剧集文件名不包含年份
	name := safe115Name(match.Title)
	parts := []string{name, episodeName}
	if parsed.KeepEpisodePart && parsed.EpisodePartNum > 0 {
		parts = append(parts, fmt.Sprintf("part%d", parsed.EpisodePartNum))
	}
	return joinNameParts(append(parts, mediaTagsForFields(parsed, fields)...)...) + ext
}

func mediaTags(parsed ParsedName) []string {
	return mediaTagsForFields(parsed, []string{"quality", "source", "release_type", "hdr", "video_codec", "audio_codec", "audio_channels"})
}

func mediaTagsForFields(parsed ParsedName, fields []string) []string {
	var tags []string
	audioChannelsConsumed := false
	for i, field := range fields {
		switch field {
		case "quality":
			tags = appendIfNotEmpty(tags, parsed.Quality)
		case "source":
			tags = appendIfNotEmpty(tags, parsed.Source)
		case "release_type":
			tags = appendIfNotEmpty(tags, parsed.ReleaseType)
		case "hdr":
			tags = append(tags, parsed.HDRFormats...)
		case "video_codec":
			tags = appendIfNotEmpty(tags, parsed.VideoCodec)
		case "audio_codec":
			for _, codec := range parsed.AudioCodecs {
				formatted, consumed := formatAudioCodecTag(codec, parsed.AudioChannels, nextFieldIsAudioChannels(fields, i))
				tags = append(tags, formatted)
				audioChannelsConsumed = audioChannelsConsumed || consumed
			}
		case "audio_channels":
			if !audioChannelsConsumed {
				tags = appendIfNotEmpty(tags, parsed.AudioChannels)
			}
		case "audio_language":
			tags = append(tags, parsed.AudioLanguages...)
		case "subtitle":
			tags = append(tags, parsed.Subtitles...)
		case "release_group":
			tags = appendIfNotEmpty(tags, parsed.ReleaseGroup)
		case "color_depth":
			tags = appendIfNotEmpty(tags, parsed.ColorDepth)
		case "frame_rate":
			tags = appendIfNotEmpty(tags, parsed.FrameRate)
		case "custom":
			tags = append(tags, parsed.CustomAttrs...)
		}
	}
	return uniqueStrings(tags)
}

func nextFieldIsAudioChannels(fields []string, idx int) bool {
	return idx+1 < len(fields) && fields[idx+1] == "audio_channels"
}

func formatAudioCodecTag(codec, channels string, includeChannels bool) (string, bool) {
	if !includeChannels || channels == "" {
		return codec, false
	}
	switch codec {
	case "DDP", "DDP Atmos":
		return codec + " " + channels, true
	default:
		return codec, false
	}
}

func categoryDestPath(root string, match *TMDBMatch, policy gcfg.CategoryPolicy) string {
	category := matchCategory(match, policy)
	if category == "" {
		return root
	}
	return sourcePath(root, safe115Name(category))
}

func matchCategory(match *TMDBMatch, policy gcfg.CategoryPolicy) string {
	for _, rule := range policy {
		if strings.TrimSpace(rule.Name) == "" {
			continue
		}
		if categoryRuleMatches(match, rule) {
			return rule.Name
		}
	}
	return ""
}

func categoryRuleMatches(match *TMDBMatch, rule gcfg.CategoryRule) bool {
	hasCondition := false
	if strings.TrimSpace(rule.GenreIDs) != "" {
		hasCondition = true
		if match == nil {
			return false
		}
		if !intersectsStringSet(intsToStrings(match.GenreIDs), splitRuleValues(rule.GenreIDs)) {
			return false
		}
	}
	if strings.TrimSpace(rule.OriginalLanguage) != "" {
		hasCondition = true
		if match == nil {
			return false
		}
		if !containsStringFold(splitRuleValues(rule.OriginalLanguage), match.OriginalLanguage) {
			return false
		}
	}
	if strings.TrimSpace(rule.OriginCountry) != "" {
		hasCondition = true
		if match == nil {
			return false
		}
		if !intersectsStringSet(match.OriginCountry, splitRuleValues(rule.OriginCountry)) {
			return false
		}
	}
	return !hasCondition || match != nil
}

func splitRuleValues(raw string) []string {
	parts := strings.Split(raw, ",")
	values := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			values = append(values, part)
		}
	}
	return values
}

func intsToStrings(values []int) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value > 0 {
			out = append(out, fmt.Sprintf("%d", value))
		}
	}
	return out
}

func intersectsStringSet(left, right []string) bool {
	for _, l := range left {
		if containsStringFold(right, l) {
			return true
		}
	}
	return false
}

func containsStringFold(values []string, target string) bool {
	target = strings.TrimSpace(target)
	if target == "" {
		return false
	}
	for _, value := range values {
		if strings.EqualFold(strings.TrimSpace(value), target) {
			return true
		}
	}
	return false
}

func appendIfNotEmpty(values []string, value string) []string {
	if value == "" {
		return values
	}
	return append(values, value)
}

func joinNameParts(parts ...string) string {
	cleaned := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		cleaned = append(cleaned, part)
	}
	return strings.Join(cleaned, " - ")
}

func tooSmall(size, minMB int64) bool {
	if minMB <= 0 {
		return false
	}
	return size > 0 && size < minMB*1024*1024
}

func sourcePath(root, name string) string {
	return strings.TrimRight(root, "/") + "/" + name
}
