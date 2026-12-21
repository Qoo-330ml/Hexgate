package matcher

import (
	"encoding/json"
	"time"
)

const SnapshotVersion = 1

// MediaIdentity is the pure domain input built from MediaItem + MediaSeasons.
type MediaIdentity struct {
	Kind             string         `json:"kind"` // "movie" | "tv"
	TMDBID           int            `json:"tmdb_id"`
	IMDbID           string         `json:"imdb_id,omitempty"`
	DoubanID         string         `json:"douban_id,omitempty"`
	Title            string         `json:"title"`
	OriginalTitle    string         `json:"original_title,omitempty"`
	Year             int            `json:"year,omitempty"`
	OriginalLanguage string         `json:"original_language,omitempty"`
	OriginCountries  []string       `json:"origin_countries,omitempty"`
	GenreIDs         []int          `json:"genre_ids,omitempty"`
	Aliases          []string       `json:"aliases,omitempty"`
	SeasonNames      map[int]string `json:"season_names,omitempty"`
}

// CandidateInput is the pure domain input built from ResourceCandidate / SourceItem.
type CandidateInput struct {
	Fingerprint    string     `json:"fingerprint"`
	SourceKind     string     `json:"source_kind"` // "hexpool" | "cloud_share" | "torrent" | "magnet"
	Provider       string     `json:"provider"`
	Category       string     `json:"category,omitempty"`
	Title          string     `json:"title"`
	Subtitle       string     `json:"subtitle,omitempty"`
	IMDbID         string     `json:"imdb_id,omitempty"`
	DoubanID       string     `json:"douban_id,omitempty"`
	TMDBID         int        `json:"tmdb_id,omitempty"`
	SeasonHint     int        `json:"season_hint,omitempty"`
	EpisodeHint    int        `json:"episode_hint,omitempty"`
	SizeBytes      int64      `json:"size_bytes,omitempty"`
	Seeders        *int       `json:"seeders,omitempty"`
	DownloadFactor *float64   `json:"download_factor,omitempty"`
	HitAndRun      *bool      `json:"hit_and_run,omitempty"`
	PublishedAt    *time.Time `json:"published_at,omitempty"`
	ObservedAt     time.Time  `json:"observed_at,omitempty"`
	FilesHint      []string   `json:"files_hint,omitempty"`
}

// ParsedCandidate stores structured attributes extracted from candidate title + subtitle.
type ParsedCandidate struct {
	TitleSegments     []string `json:"title_segments"`
	Year              int      `json:"year,omitempty"`
	YearRange         bool     `json:"year_range,omitempty"`
	Season            int      `json:"season,omitempty"`
	SeasonExplicit    bool     `json:"season_explicit,omitempty"`
	Episodes          []int    `json:"episodes,omitempty"`
	IsSeasonPack      bool     `json:"is_season_pack,omitempty"`
	MaxEpisodeHint    int      `json:"max_episode_hint,omitempty"`
	Resolution        string   `json:"resolution,omitempty"`  // "2160p"|"1080p"|"720p"|"480p"|""
	SourceTier        string   `json:"source_tier,omitempty"` // "remux"|"blu-ray"|"web-dl"|"rip"|"tv"|""
	VideoCodec        string   `json:"video_codec,omitempty"` // "hevc"|"avc"|"av1"|""
	HDRFormats        []string `json:"hdr_formats,omitempty"` // canonical tags e.g. "DV","HDR10+","HDR10","HLG"
	IsDVP5            bool     `json:"is_dv_p5,omitempty"`
	SubtitleLanguages []string `json:"subtitle_languages,omitempty"` // BCP-47 e.g. "zh","en","ja"
	AudioLanguages    []string `json:"audio_languages,omitempty"`
	Platforms         []string `json:"platforms,omitempty"` // e.g. "nf","amzn","atvp","dsnp"
	ReleaseGroup      string   `json:"release_group,omitempty"`
	IsVarietyExtra    bool     `json:"is_variety_extra,omitempty"`
	VariantLabel      string   `json:"variant_label,omitempty"`
	EpisodePartNum    int      `json:"episode_part_num,omitempty"`
}

// IdentityMatch is the output of Level 1 identity matching.
type IdentityMatch struct {
	Matched      bool    `json:"matched"`
	ByExternalID bool    `json:"by_external_id,omitempty"`
	IDConflict   bool    `json:"id_conflict,omitempty"`
	Confidence   float64 `json:"confidence"`
	Season       int     `json:"season,omitempty"`
	Episodes     []int   `json:"episodes,omitempty"`
	IsSeasonPack bool    `json:"is_season_pack,omitempty"`
	Coverage     float64 `json:"coverage,omitempty"`
	MatchedAlias string  `json:"matched_alias,omitempty"`
	MatchedBy    string  `json:"matched_by,omitempty"`
	RejectReason string  `json:"reject_reason,omitempty"`
}

// RuleScope defines which MediaItems a RuleSet applies to (AND across dimensions, any_of inside each).
type RuleScope struct {
	Kinds           []string `json:"kinds,omitempty"`            // ["movie"] | ["tv"]
	OriginCountries []string `json:"origin_countries,omitempty"` // ["CN","JP","US",...]
	GenreIDs        []int    `json:"genre_ids,omitempty"`        // TMDB genre IDs e.g. 16 (Animation)
}

// RuleSetSpec defines filtering and ranking criteria for Level 2 evaluation.
type RuleSetSpec struct {
	Resolutions       []string `json:"resolutions,omitempty"`        // ordered preference, e.g. ["2160p","1080p"]
	SourceTiers       []string `json:"source_tiers,omitempty"`       // ordered preference, e.g. ["web-dl","blu-ray","remux"]
	VideoCodecs       []string `json:"video_codecs,omitempty"`       // ["hevc","avc","av1"]
	HDRAllowed        []string `json:"hdr_allowed,omitempty"`        // whitelist & ordered preference e.g. ["HDR10","DV","SDR"]
	ExcludeDVP5       bool     `json:"exclude_dv_p5,omitempty"`      // exclude Dolby Vision Profile 5 (no HDR10 fallback)
	SubtitleLanguages []string `json:"subtitle_languages,omitempty"` // e.g. ["zh"]
	AudioLanguages    []string `json:"audio_languages,omitempty"`
	IncludeGroups     []string `json:"include_groups,omitempty"`
	ExcludeGroups     []string `json:"exclude_groups,omitempty"`
	ExcludeKeywords   []string `json:"exclude_keywords,omitempty"`
	MinSeeders        int      `json:"min_seeders,omitempty"`
	MinSizeGB         float64  `json:"min_size_gb,omitempty"`
	MaxSizeGB         float64  `json:"max_size_gb,omitempty"`
	FreeOnly          bool     `json:"free_only,omitempty"`
	ExcludeHR         bool     `json:"exclude_hr,omitempty"`
	DeliveryOrder     []string `json:"delivery_order,omitempty"`
}

// RuleSetCandidate wraps a persisted rule set for scope selection.
type RuleSetCandidate struct {
	ID            uint
	Name          string
	IsDefault     bool
	Priority      int
	Scope         RuleScope
	Spec          RuleSetSpec
	UpgradeLadder []string
}

// RuleVerdict is the output of Level 2 rule evaluation.
type RuleVerdict struct {
	Accepted     bool    `json:"accepted"`
	RejectReason string  `json:"reject_reason,omitempty"`
	Score        float64 `json:"score"`
	QualityScore float64 `json:"quality_score"`
	SourceBonus  float64 `json:"source_bonus"`
}

// QualitySnapshot is persisted with full keys (never omitempty) so "{}" remains an unambiguous sentinel.
type QualitySnapshot struct {
	Version           int      `json:"v"`
	Resolution        string   `json:"resolution"`
	SourceTier        string   `json:"source_tier"`
	HDR               []string `json:"hdr"`
	VideoCodec        string   `json:"video_codec"`
	ReleaseGroup      string   `json:"release_group"`
	Platforms         []string `json:"platforms"`
	SubtitleLanguages []string `json:"subtitle_languages"`
	AudioLanguages    []string `json:"audio_languages"`
}

func (q QualitySnapshot) MarshalFullJSON() (string, error) {
	q.Version = SnapshotVersion
	if q.HDR == nil {
		q.HDR = []string{}
	}
	if q.Platforms == nil {
		q.Platforms = []string{}
	}
	if q.SubtitleLanguages == nil {
		q.SubtitleLanguages = []string{}
	}
	if q.AudioLanguages == nil {
		q.AudioLanguages = []string{}
	}
	b, err := json.Marshal(q)
	return string(b), err
}

// SmartPolicy configures the intelligent selection & waiting engine.
type SmartPolicy struct {
	TargetResolution   string   `json:"target_resolution"` // "2160p"|"1080p"
	TargetSource       string   `json:"target_source"`     // "remux"|"blu-ray"|"web-dl"
	StrictResolution   bool     `json:"strict_resolution"`
	AllowUpgrade       bool     `json:"allow_upgrade"`
	WatchableLanguages []string `json:"watchable_languages"` // default ["zh"]
	MovieWaitHours     int      `json:"movie_wait_hours"`    // default 12 (0 = immediate)
	EpisodeWaitHours   int      `json:"episode_wait_hours"`  // default 4 (0 = immediate)
	ExcludeDVP5        bool     `json:"exclude_dv_p5"`
}

func DefaultSmartPolicy() SmartPolicy {
	return SmartPolicy{
		TargetResolution:   "2160p",
		TargetSource:       "web-dl",
		StrictResolution:   false,
		AllowUpgrade:       true,
		WatchableLanguages: []string{"zh"},
		MovieWaitHours:     12,
		EpisodeWaitHours:   4,
		ExcludeDVP5:        true,
	}
}

// ReleaseFact represents a single historical episode arrival used by PredictRelease.
type ReleaseFact struct {
	Episode     int
	SeriesKey   string
	Quality     [2]int // [resolutionRank, sourceRank]
	PublishedAt time.Time
	ObservedAt  time.Time
}

// ReleasePrediction is the statistical arrival window predicted from earlier episodes of the same show.
type ReleasePrediction struct {
	Start         time.Time `json:"start"`
	End           time.Time `json:"end"`
	Episodes      []int     `json:"episodes"`
	LagSeconds    float64   `json:"lag_seconds"`
	SeriesKey     string    `json:"series"`
	Purpose       string    `json:"purpose"` // "target_quality" | "following"
	MatureSamples int       `json:"mature_samples"`
	OnTimeSamples int       `json:"on_time_samples"`
}
