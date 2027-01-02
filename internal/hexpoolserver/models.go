package hexpoolserver

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type GatewayNode struct {
	ID                 uint       `gorm:"primaryKey" json:"id"`
	NodeID             string     `gorm:"uniqueIndex:idx_gw_nodes_node_id;size:64" json:"node_id"`
	NodeName           string     `gorm:"size:128" json:"node_name"`
	Status             string     `gorm:"index:idx_gw_nodes_status;size:32" json:"status"` // pending|approved|rejected|revoked
	Note               string     `gorm:"size:512" json:"note"`
	ApplyIP            string     `gorm:"size:64" json:"apply_ip,omitempty"`
	NodeTokenHash      string     `gorm:"index:idx_gw_nodes_token_hash;size:64" json:"-"`
	ApplySecretHash    string     `gorm:"size:64" json:"-"`
	ClaimableNodeToken string     `gorm:"size:128" json:"-"` // Cleared immediately after one-time claim via apply-status
	CallbackURL        string     `gorm:"size:512" json:"callback_url,omitempty"`
	CallbackSecret     string     `gorm:"size:128" json:"-"`
	InvitedByCode      string     `gorm:"size:64" json:"invited_by_code,omitempty"`
	LastSeenAt         *time.Time `json:"last_seen_at,omitempty"`
	LastAssistAt       *time.Time `json:"last_assist_at,omitempty"`
	AssistSuccessCount int64      `json:"assist_success_count"`
	AssistFailCount    int64      `json:"assist_fail_count"`
	CreatedAt          time.Time  `gorm:"autoCreateTime" json:"created_at"`
	UpdatedAt          time.Time  `gorm:"autoUpdateTime" json:"updated_at"`
}

func (GatewayNode) TableName() string { return "hexpool_nodes" }

type GatewayInviteCode struct {
	ID        uint       `gorm:"primaryKey" json:"id"`
	Code      string     `gorm:"uniqueIndex:idx_gw_invites_code;size:64" json:"code"`
	Note      string     `gorm:"size:256" json:"note"`
	MaxUses   int        `json:"max_uses"`
	UsedCount int        `json:"used_count"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	Revoked   bool       `json:"revoked"`
	CreatedAt time.Time  `gorm:"autoCreateTime" json:"created_at"`
}

func (GatewayInviteCode) TableName() string { return "hexpool_invite_codes" }

type GatewayResource struct {
	ID         uint      `gorm:"primaryKey" json:"id"`
	SHA1       string    `gorm:"uniqueIndex:idx_gw_resources_sha1;size:40" json:"sha1"`
	FileSize   int64     `json:"file_size"`
	FileName   string    `gorm:"index:idx_gw_resources_name;size:512" json:"file_name"`
	MediaType  string    `gorm:"index:idx_gw_resources_media_type;index:idx_gw_resources_type_tmdb;size:16" json:"media_type"`
	TMDBID     int       `gorm:"index:idx_gw_resources_tmdb_id;index:idx_gw_resources_type_tmdb" json:"tmdb_id"`
	TMDBTitle  string    `gorm:"index:idx_gw_resources_tmdb_title;size:512" json:"tmdb_title"`
	TMDBYear   int       `json:"tmdb_year"`
	Season     int       `json:"season"`
	Episode    int       `json:"episode"`
	Quality    string    `gorm:"size:64" json:"quality"`
	Source     string    `gorm:"size:64" json:"source"`
	VideoCodec string    `gorm:"size:64" json:"video_codec"`
	CreatedAt  time.Time `gorm:"autoCreateTime" json:"created_at"`
	UpdatedAt  time.Time `gorm:"autoUpdateTime;index:idx_gw_resources_updated" json:"updated_at"`
}

func (GatewayResource) TableName() string { return "hexpool_resources" }

type GatewayResourceHolder struct {
	ID             uint       `gorm:"primaryKey" json:"id"`
	SHA1           string     `gorm:"uniqueIndex:idx_gw_holders_sha1_node;index:idx_gw_holders_sha1;size:40" json:"sha1"`
	NodeID         string     `gorm:"uniqueIndex:idx_gw_holders_sha1_node;index:idx_gw_holders_node;size:64" json:"node_id"`
	UploadedAt     time.Time  `json:"uploaded_at"`
	LastVerifiedAt *time.Time `json:"last_verified_at,omitempty"`
	LastAssistAt   *time.Time `json:"last_assist_at,omitempty"`
	FailCount      int        `json:"fail_count"`
	UpdatedAt      time.Time  `gorm:"autoUpdateTime" json:"updated_at"`
}

func (GatewayResourceHolder) TableName() string { return "hexpool_resource_holders" }

type GatewayChallengeAudit struct {
	ID              uint      `gorm:"primaryKey" json:"id"`
	RequestID       string    `gorm:"uniqueIndex:idx_gw_audit_req_id;size:128" json:"request_id"`
	RequesterNodeID string    `gorm:"index:idx_gw_audit_requester;size:64" json:"requester_node_id"`
	HolderNodeID    string    `gorm:"index:idx_gw_audit_holder;size:64" json:"holder_node_id"`
	SHA1            string    `gorm:"index:idx_gw_audit_sha1;size:40" json:"sha1"`
	FileName        string    `gorm:"size:512" json:"file_name,omitempty"`
	TMDBTitle       string    `gorm:"size:512" json:"tmdb_title,omitempty"`
	Status          string    `gorm:"size:32" json:"status"` // ok | failed
	ErrorCode       string    `gorm:"size:64" json:"error_code"`
	LatencyMs       int64     `json:"latency_ms"`
	CreatedAt       time.Time `gorm:"autoCreateTime;index:idx_gw_audit_created" json:"created_at"`
}

func (GatewayChallengeAudit) TableName() string { return "hexpool_challenge_audits" }

type GatewayAdminAccount struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	Username     string    `gorm:"uniqueIndex:idx_gw_admin_username;size:64" json:"username"`
	PasswordSalt string    `gorm:"size:64" json:"-"`
	PasswordHash string    `gorm:"size:128" json:"-"`
	UpdatedAt    time.Time `gorm:"autoUpdateTime" json:"updated_at"`
}

func (GatewayAdminAccount) TableName() string { return "hexpool_admin_accounts" }

type GatewayAdminSession struct {
	ID        uint      `gorm:"primaryKey" json:"id"`
	TokenHash string    `gorm:"uniqueIndex:idx_gw_admin_sess_hash;size:64" json:"-"`
	Username  string    `gorm:"index:idx_gw_admin_sess_user;size:64" json:"username"`
	ExpiresAt time.Time `gorm:"index:idx_gw_admin_sess_exp" json:"expires_at"`
	CreatedAt time.Time `gorm:"autoCreateTime" json:"created_at"`
}

func (GatewayAdminSession) TableName() string { return "hexpool_admin_sessions" }

type GatewaySetting struct {
	Key       string    `gorm:"primaryKey;size:64" json:"key"`
	Value     string    `gorm:"size:1024" json:"value"`
	UpdatedAt time.Time `gorm:"autoUpdateTime" json:"updated_at"`
}

func (GatewaySetting) TableName() string { return "hexpool_settings" }

type GatewayTMDBCache struct {
	ID            uint      `gorm:"primaryKey" json:"id"`
	MediaType     string    `gorm:"uniqueIndex:idx_gw_tmdb_type_id;size:16" json:"media_type"` // movie | tv
	TMDBID        int       `gorm:"uniqueIndex:idx_gw_tmdb_type_id" json:"tmdb_id"`
	Title         string    `gorm:"size:512" json:"title"`
	OriginalTitle string    `gorm:"size:512" json:"original_title"`
	Year          int       `json:"year"`
	PosterPath    string    `gorm:"size:512" json:"poster_path"`
	BackdropPath  string    `gorm:"size:512" json:"backdrop_path"`
	Overview      string    `gorm:"type:text" json:"overview"`
	VoteAverage   float64   `json:"vote_average"`
	Status        string    `gorm:"index:idx_gw_tmdb_status;size:24" json:"status"` // ok | not_found | error
	LastError     string    `gorm:"size:256" json:"last_error,omitempty"`
	FetchedAt     time.Time `gorm:"index:idx_gw_tmdb_fetched" json:"fetched_at"`
	UpdatedAt     time.Time `gorm:"autoUpdateTime" json:"updated_at"`
}

func (GatewayTMDBCache) TableName() string { return "hexpool_tmdb_cache" }

type GatewayTMDBSearchCache struct {
	ID           uint      `gorm:"primaryKey" json:"id"`
	MediaType    string    `gorm:"uniqueIndex:idx_gw_tmdb_search_key;size:16" json:"media_type"` // movie | tv
	NormTitle    string    `gorm:"uniqueIndex:idx_gw_tmdb_search_key;size:512" json:"norm_title"`
	RawTitle     string    `gorm:"size:512" json:"raw_title"`
	TMDBYear     int       `gorm:"uniqueIndex:idx_gw_tmdb_search_key" json:"tmdb_year"`
	TMDBID       int       `gorm:"index:idx_gw_tmdb_search_id" json:"tmdb_id"`
	MatchedTitle string    `gorm:"size:512" json:"matched_title"`
	Status       string    `gorm:"index:idx_gw_tmdb_search_status;size:24" json:"status"` // matched | not_found | error
	LastError    string    `gorm:"size:256" json:"last_error,omitempty"`
	FetchedAt    time.Time `gorm:"index:idx_gw_tmdb_search_fetched" json:"fetched_at"`
	UpdatedAt    time.Time `gorm:"autoUpdateTime" json:"updated_at"`
}

func (GatewayTMDBSearchCache) TableName() string { return "hexpool_tmdb_search_cache" }

// GatewayFFProbeCache stores anonymized, content-addressed FFprobe media metadata
// keyed solely by 40-char uppercase SHA-1. It is intentionally decoupled from
// hexpool_resources and never stores PickCodes, file paths, URLs, or user PII.
type GatewayFFProbeCache struct {
	SHA1           string `gorm:"primaryKey;size:40" json:"sha1"`
	FileSize       int64  `gorm:"not null" json:"file_size"`
	SchemaVersion  int    `gorm:"not null;default:1" json:"schema_version"`
	PayloadGzip    []byte `gorm:"not null" json:"-"`
	PayloadHash    string `gorm:"not null;size:64" json:"payload_hash"`
	QualityScore   int    `gorm:"not null;default:0" json:"quality_score"`
	ConfirmCount   int    `gorm:"not null;default:1" json:"confirm_count"`
	ConfirmedNodes string `gorm:"not null;default:'';size:256" json:"-"`
	LastNodeID     string `gorm:"not null;size:64" json:"-"`
	CreatedAt      int64  `gorm:"not null" json:"created_at"`
	UpdatedAt      int64  `gorm:"not null;index:idx_gw_ffprobe_updated_at" json:"updated_at"`
}

func (GatewayFFProbeCache) TableName() string { return "hexpool_ffprobe_cache" }

func openGatewayDB(dbPath string) (*gorm.DB, error) {
	dbPath = strings.TrimSpace(dbPath)
	if dbPath == "" {
		return nil, fmt.Errorf("gateway db path is empty")
	}
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, fmt.Errorf("create gateway db dir: %w", err)
		}
	}
	db, err := gorm.Open(sqlite.Open(dbPath), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, fmt.Errorf("open gateway sqlite: %w", err)
	}
	sqlDB, err := db.DB()
	if err == nil {
		sqlDB.SetMaxOpenConns(1)
		sqlDB.SetMaxIdleConns(1)
	}
	_ = db.Exec("PRAGMA journal_mode=WAL; PRAGMA synchronous=NORMAL; PRAGMA busy_timeout=5000;").Error
	if err := db.AutoMigrate(
		&GatewayNode{},
		&GatewayInviteCode{},
		&GatewayResource{},
		&GatewayResourceHolder{},
		&GatewayChallengeAudit{},
		&GatewayAdminAccount{},
		&GatewayAdminSession{},
		&GatewaySetting{},
		&GatewayTMDBCache{},
		&GatewayTMDBSearchCache{},
		&GatewayFFProbeCache{},
	); err != nil {
		return nil, fmt.Errorf("migrate gateway db: %w", err)
	}
	_ = db.Exec("CREATE INDEX IF NOT EXISTS idx_gw_resources_title_year_tmdb ON hexpool_resources(tmdb_title, tmdb_year, tmdb_id);").Error
	return db, nil
}
