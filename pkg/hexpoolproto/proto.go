package hexpoolproto

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	ProtocolVersion          = "v1"
	MaxRangeBytes      int64 = 262144 // 256 KiB hard upper bound for status=7 Range verification
	MaxBatchSize             = 200
	DefaultWSPingSec         = 25
	DefaultWebhookSkew       = 300 // 5 minutes replay window

	FFProbeSchemaVersion            = 1
	FFProbeMaxBatchLookup           = 100
	FFProbeMaxSubmitBatch           = 20
	FFProbeMaxStreams               = 128
	FFProbeMaxPayloadBytes          = 64 * 1024
	FFProbeMaxLookupBodyBytes int64 = 64 * 1024
	FFProbeMaxSubmitBodyBytes int64 = 1024 * 1024
	FFProbeSizeToleranceBytes int64 = 4096
	FFProbeMaxDurationTicks   int64 = 7 * 24 * 3600 * 10_000_000
)

// Error codes returned across HexPool protocol boundaries.
const (
	ErrCodeNoOnlineHolder    = "NO_ONLINE_HOLDER"
	ErrCodeChallengeTimeout  = "CHALLENGE_TIMEOUT"
	ErrCodeRateLimited       = "RATE_LIMITED"
	ErrCodeNotShared         = "NOT_SHARED"
	ErrCodeInvalidRange      = "INVALID_RANGE"
	ErrCodeHolderFileMissing = "HOLDER_FILE_MISSING"
	ErrCodeDeadlineExceeded  = "DEADLINE_EXCEEDED"
	ErrCodeAssistDisabled    = "ASSIST_DISABLED"
	ErrCodeDuplicateRequest  = "DUPLICATE_REQUEST"
	ErrCodeUploadRequired    = "UPLOAD_REQUIRED"
	ErrCodeInternal          = "INTERNAL_ERROR"
	ErrCodeNotFound          = "NOT_FOUND"
	ErrCodeInvalidSHA1       = "INVALID_SHA1"
	ErrCodeInvalidRequest    = "INVALID_REQUEST"
	ErrCodePayloadTooLarge   = "PAYLOAD_TOO_LARGE"
	ErrCodeUnsupportedSchema = "UNSUPPORTED_SCHEMA"
)

// FFprobe submit item arbitration statuses.
const (
	FFProbeStatusInserted  = "inserted"
	FFProbeStatusUpgraded  = "upgraded"
	FFProbeStatusConfirmed = "confirmed"
	FFProbeStatusSkipped   = "skipped"
	FFProbeStatusRejected  = "rejected"
)

// Node approval lifecycle statuses.
const (
	NodeStatusPending  = "pending"
	NodeStatusApproved = "approved"
	NodeStatusRejected = "rejected"
	NodeStatusRevoked  = "revoked"
)

// WebSocket message types.
const (
	WSTypePing          = "ping"
	WSTypePong          = "pong"
	WSTypeChallengeReq  = "challenge_req"
	WSTypeChallengeResp = "challenge_resp"
)

// Webhook HMAC headers.
const (
	HeaderTimestamp = "X-HexPool-Timestamp"
	HeaderSignature = "X-HexPool-Signature"
)

var (
	sha1HexPattern   = regexp.MustCompile(`^[0-9A-Fa-f]{40}$`)
	signCheckPattern = regexp.MustCompile(`^\d+-\d+$`)
)

// ValidateSHA1 normalizes and checks a 40-character hexadecimal SHA1 string.
func ValidateSHA1(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if !sha1HexPattern.MatchString(v) {
		return "", fmt.Errorf("invalid sha1: must be 40 hex chars")
	}
	return strings.ToUpper(v), nil
}

// ValidateSignCheck strictly validates a 115 status=7 sign_check range ("start-end").
// When fileSize > 0, it also enforces end < fileSize.
func ValidateSignCheck(signCheck string, fileSize int64) (int64, int64, error) {
	spec := strings.TrimSpace(signCheck)
	if !signCheckPattern.MatchString(spec) {
		return 0, 0, fmt.Errorf("invalid sign_check format: %q", signCheck)
	}
	parts := strings.SplitN(spec, "-", 2)
	start, err1 := strconv.ParseInt(parts[0], 10, 64)
	end, err2 := strconv.ParseInt(parts[1], 10, 64)
	if err1 != nil || err2 != nil || start < 0 || end < start {
		return 0, 0, fmt.Errorf("invalid sign_check bounds: %q", signCheck)
	}
	span := end - start + 1
	if span <= 0 || span > MaxRangeBytes {
		return 0, 0, fmt.Errorf("sign_check span %d exceeds limit %d", span, MaxRangeBytes)
	}
	if fileSize > 0 && end >= fileSize {
		return 0, 0, fmt.Errorf("sign_check end %d out of file size %d", end, fileSize)
	}
	return start, end, nil
}

// ComputeWebhookSignature returns the HMAC-SHA256 hex digest of "<ts>\n<body>".
func ComputeWebhookSignature(secret string, ts int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(ts, 10)))
	mac.Write([]byte("\n"))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// VerifyWebhookSignature verifies the HMAC-SHA256 signature and timestamp skew window.
func VerifyWebhookSignature(secret, tsHeader, sigHeader string, body []byte, now time.Time) error {
	if strings.TrimSpace(secret) == "" {
		return fmt.Errorf("callback secret not configured")
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(tsHeader), 10, 64)
	if err != nil {
		return fmt.Errorf("invalid timestamp header")
	}
	skew := math.Abs(float64(now.Unix() - ts))
	if skew > DefaultWebhookSkew {
		return fmt.Errorf("timestamp outside allowed replay window")
	}
	expected := ComputeWebhookSignature(secret, ts, body)
	if !hmac.Equal([]byte(expected), []byte(strings.TrimSpace(sigHeader))) {
		return fmt.Errorf("invalid hmac signature")
	}
	return nil
}

// ---- Node Onboarding (Approval-Gated + Optional Invite Code) ----

type ApplyNodeRequest struct {
	NodeName       string `json:"node_name"`
	Note           string `json:"note,omitempty"`
	CallbackURL    string `json:"callback_url,omitempty"`
	CallbackSecret string `json:"callback_secret,omitempty"`
}

type ApplyNodeResponse struct {
	NodeID      string `json:"node_id"`
	Status      string `json:"status"`
	ApplySecret string `json:"apply_secret"`
	Message     string `json:"message,omitempty"`
}

type ApplyStatusRequest struct {
	NodeID      string `json:"node_id"`
	ApplySecret string `json:"apply_secret"`
}

type ApplyStatusResponse struct {
	NodeID    string `json:"node_id"`
	Status    string `json:"status"`
	NodeToken string `json:"node_token,omitempty"` // Returned once after admin approval
	Message   string `json:"message,omitempty"`
}

type RegisterNodeRequest struct {
	InviteCode     string `json:"invite_code"`
	NodeName       string `json:"node_name"`
	CallbackURL    string `json:"callback_url,omitempty"`
	CallbackSecret string `json:"callback_secret,omitempty"`
}

type RegisterNodeResponse struct {
	NodeID    string `json:"node_id"`
	NodeToken string `json:"node_token"`
	Status    string `json:"status"`
}

// ---- Resource Index Upsert / Delete / Browse ----

// ResourceMetadata contains only share-safe metadata (NEVER Cookie, PickCode, or real IP).
type ResourceMetadata struct {
	SHA1       string `json:"sha1"`
	FileSize   int64  `json:"file_size"`
	FileName   string `json:"file_name"`
	MediaType  string `json:"media_type,omitempty"` // "movie" | "tv" | ""
	TMDBID     int    `json:"tmdb_id,omitempty"`
	TMDBTitle  string `json:"tmdb_title,omitempty"`
	TMDBYear   int    `json:"tmdb_year,omitempty"`
	Season     int    `json:"season,omitempty"`
	Episode    int    `json:"episode,omitempty"`
	Quality    string `json:"quality,omitempty"`
	Source     string `json:"source,omitempty"`
	VideoCodec string `json:"video_codec,omitempty"`
}

type BatchUpsertRequest struct {
	Items []ResourceMetadata `json:"items"`
}

type BatchUpsertResponse struct {
	Upserted int `json:"upserted"`
	Skipped  int `json:"skipped"`
}

type BatchDeleteRequest struct {
	SHA1s []string `json:"sha1s"`
}

type BatchDeleteResponse struct {
	Deleted int `json:"deleted"`
}

// ResourceItem is returned by GET /hexpool/v1/resources.
// It deliberately omits holder PickCodes, IPs, or internal tokens.
type ResourceItem struct {
	SHA1               string `json:"sha1"`
	FileSize           int64  `json:"file_size"`
	FileName           string `json:"file_name"`
	MediaType          string `json:"media_type,omitempty"`
	TMDBID             int    `json:"tmdb_id,omitempty"`
	TMDBTitle          string `json:"tmdb_title,omitempty"`
	TMDBYear           int    `json:"tmdb_year,omitempty"`
	Season             int    `json:"season,omitempty"`
	Episode            int    `json:"episode,omitempty"`
	Quality            string `json:"quality,omitempty"`
	Source             string `json:"source,omitempty"`
	VideoCodec         string `json:"video_codec,omitempty"`
	OnlineHoldersCount int    `json:"online_holders_count"`
	TotalHoldersCount  int    `json:"total_holders_count"`
	UpdatedAt          int64  `json:"updated_at"`
}

type ResourceListResponse struct {
	Items    []ResourceItem `json:"items"`
	Total    int64          `json:"total"`
	Page     int            `json:"page"`
	PageSize int            `json:"page_size"`
}

// ---- Challenge Signaling (HTTP + WebSocket) ----

type ChallengeRequest struct {
	RequestID    string `json:"request_id"`
	SHA1         string `json:"sha1"`
	SignCheck    string `json:"sign_check"`
	DeadlineUnix int64  `json:"deadline_unix,omitempty"`
}

type ChallengeResponse struct {
	RequestID       string `json:"request_id,omitempty"`
	OK              bool   `json:"ok"`
	SignVal         string `json:"sign_val,omitempty"`
	HolderNodeAlias string `json:"holder_node_alias,omitempty"`
	ErrorCode       string `json:"error_code,omitempty"`
	ErrorMsg        string `json:"error_msg,omitempty"`
}

type WSMessage struct {
	Type         string `json:"type"`
	TS           int64  `json:"ts,omitempty"`
	RequestID    string `json:"request_id,omitempty"`
	SHA1         string `json:"sha1,omitempty"`
	SignCheck    string `json:"sign_check,omitempty"`
	DeadlineUnix int64  `json:"deadline_unix,omitempty"`
	OK           bool   `json:"ok,omitempty"`
	SignVal      string `json:"sign_val,omitempty"`
	ErrorCode    string `json:"error_code,omitempty"`
	ErrorMsg     string `json:"error_msg,omitempty"`
}

// ---- Shared FFprobe Metadata Cache (/hexpool/v1/ffprobe/*) ----

// FFProbeStream mirrors Lux's MediaProbeRpcStream (camelCase JSON).
// Details is always serialized as a JSON object ({}), never null.
type FFProbeStream struct {
	StreamIndex int            `json:"streamIndex"`
	StreamType  string         `json:"streamType"`
	Codec       *string        `json:"codec"`
	Language    *string        `json:"language"`
	Title       *string        `json:"title"`
	IsDefault   bool           `json:"isDefault"`
	IsForced    bool           `json:"isForced"`
	Details     map[string]any `json:"details"`
}

// FFProbeMedia mirrors Lux's MediaProbeRpcResult (camelCase JSON).
// ThumbnailJpegBase64 is only declared to detect and reject non-empty submissions;
// sanitized records always keep it nil/omitted.
type FFProbeMedia struct {
	Container           *string         `json:"container"`
	SourceSize          *int64          `json:"sourceSize"`
	DurationTicks       *int64          `json:"durationTicks"`
	Bitrate             *int64          `json:"bitrate"`
	Streams             []FFProbeStream `json:"streams"`
	ThumbnailJpegBase64 *string         `json:"thumbnailJpegBase64,omitempty"`
}

type FFProbeStatsResponse struct {
	ProtocolVersion  string `json:"protocol_version"`
	SchemaVersion    int    `json:"schema_version"`
	TotalRecords     int64  `json:"total_records"`
	ConfirmedRecords int64  `json:"confirmed_records"`
	UpdatedAt        int64  `json:"updated_at"`
}

type FFProbeLookupResponse struct {
	Hit           bool          `json:"hit"`
	SHA1          string        `json:"sha1,omitempty"`
	FileSize      int64         `json:"file_size,omitempty"`
	SchemaVersion int           `json:"schema_version,omitempty"`
	QualityScore  int           `json:"quality_score,omitempty"`
	ConfirmCount  int           `json:"confirm_count,omitempty"`
	UpdatedAt     int64         `json:"updated_at,omitempty"`
	Media         *FFProbeMedia `json:"media,omitempty"`
	ErrorCode     string        `json:"error_code,omitempty"`
	Error         string        `json:"error,omitempty"`
}

type FFProbeBatchLookupItem struct {
	SHA1     string `json:"sha1"`
	FileSize int64  `json:"file_size,omitempty"`
}

type FFProbeBatchLookupRequest struct {
	Items []FFProbeBatchLookupItem `json:"items"`
}

type FFProbeBatchLookupEntry struct {
	FileSize     int64        `json:"file_size"`
	QualityScore int          `json:"quality_score"`
	ConfirmCount int          `json:"confirm_count"`
	UpdatedAt    int64        `json:"updated_at"`
	Media        FFProbeMedia `json:"media"`
}

type FFProbeBatchLookupResponse struct {
	SchemaVersion int                                `json:"schema_version"`
	Results       map[string]FFProbeBatchLookupEntry `json:"results"`
	Missed        []string                           `json:"missed"`
}

type FFProbeSubmitItem struct {
	SHA1     string       `json:"sha1"`
	FileSize int64        `json:"file_size"`
	Media    FFProbeMedia `json:"media"`
}

type FFProbeSubmitRequest struct {
	SchemaVersion int                 `json:"schema_version"`
	Items         []FFProbeSubmitItem `json:"items"`
}

type FFProbeSubmitDetail struct {
	SHA1   string `json:"sha1"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type FFProbeSubmitResponse struct {
	Inserted  int                   `json:"inserted"`
	Upgraded  int                   `json:"upgraded"`
	Confirmed int                   `json:"confirmed"`
	Skipped   int                   `json:"skipped"`
	Rejected  int                   `json:"rejected"`
	Details   []FFProbeSubmitDetail `json:"details"`
}
