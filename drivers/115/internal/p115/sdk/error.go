package sdk

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-resty/resty/v2"
	"github.com/pkg/errors"
)

var (
	ErrorNotSupportAlist = errors.New("not support alist due to privacy risk, please use openlist: https://github.com/OpenListTeam/OpenList")
)

// cookie err
var (
	ErrBadCookie = errors.New("bad cookie")
)

var (
	ErrNotLogin = errors.New("user not login")

	ErrOfflineNoTimes     = errors.New("offline download quota has been used up, you can purchase a VIP experience or upgrade to VIP service to get more quota")
	ErrOfflineInvalidLink = errors.New("invalid download link")
	ErrOfflineTaskExisted = errors.New("offline task existed")

	ErrOrderNotSupport = errors.New("file order not supported")

	ErrPasswordIncorrect    = errors.New("password incorrect")
	ErrLoginTwoStepVerify   = errors.New("requires two-step verification")
	ErrAccountNotBindMobile = errors.New("account not binds mobile")
	ErrCredentialInvalid    = errors.New("credential invalid")
	ErrSessionExited        = errors.New("session exited")

	ErrQRCodeExpired = errors.New("qrcode expired")

	// ErrUnexpected is the fall-back error whose code is not handled.
	ErrUnexpected = errors.New("unexpected error")

	ErrRiskBlocked   = errors.New("risk blocked")
	ErrRateLimited   = errors.New("rate limited")
	ErrExpiredCookie = errors.New("expired cookie")

	// ErrExist means an item which you want to create is already existed.
	ErrExist = errors.New("target already exists")
	// ErrNotExist means an item which you find is not existed.
	ErrNotExist = errors.New("target does not exist")

	ErrInvalidCursor = errors.New("invalid cursor")

	ErrUploadTooLarge = errors.New("upload reach the limit")

	ErrUploadFailed = errors.New("upload failed")

	ErrImportDirectory = errors.New("can not import directory")

	ErrDownloadEmpty = errors.New("can not get download URL")

	ErrDownloadDirectory = errors.New("can not download directory")

	ErrDownloadFileNotExistOrHasDeleted = errors.New("target file does not exist or has deleted")

	ErrDownloadFileTooBig = errors.New("target file is too big to download")

	ErrCyclicCopy = errors.New("cyclic copy")

	ErrCyclicMove = errors.New("cyclic move")

	ErrVideoNotReady = errors.New("video is not ready")

	ErrWrongParams = errors.New("wrong parameters")

	ErrRepeatLogin = errors.New("repeat login")

	ErrFailedToLogin = errors.New("failed to login")

	ErrDoesLoggedOut = errors.New("you have been kicked out by multi-device login management")

	ErrPickCodeNotExist = errors.New("pick_code does not exist")

	ErrSharedInvalid = errors.New("shared link invalid")

	ErrSharedNotFound = errors.New("shared link not found")

	ErrPickCodeIsEmpty = errors.New("empty pick_code")

	ErrUploadSH1Invalid = errors.New("userid/filesize/target/pick_code/ invalid")

	ErrUploadSigInvalid = errors.New("sig invalid")

	errMap = map[int]error{
		// Normal errors
		99:     ErrNotLogin,
		990001: ErrNotLogin,
		// Offline errors
		10010: ErrOfflineNoTimes,
		10004: ErrOfflineInvalidLink,
		10008: ErrOfflineTaskExisted,
		// Dir errors
		20004: ErrExist,
		// Label errors
		21003: ErrExist,
		// File errors
		20130827: ErrOrderNotSupport,
		50028:    ErrDownloadFileTooBig,
		70005:    ErrDownloadFileNotExistOrHasDeleted,
		231011:   ErrDownloadFileNotExistOrHasDeleted,
		91002:    ErrCyclicCopy,
		800006:   ErrCyclicMove,
		// Login errors
		40101009: ErrPasswordIncorrect,
		40101010: ErrLoginTwoStepVerify,
		40101017: ErrFailedToLogin,
		40100000: ErrWrongParams,
		40101030: ErrAccountNotBindMobile,
		40101032: ErrCredentialInvalid,
		40101033: ErrRepeatLogin,
		40101035: ErrDoesLoggedOut,
		40101037: ErrSessionExited,
		40101038: ErrRepeatLogin,
		// QRCode errors
		40199002: ErrQRCodeExpired,
		// Params errors
		1001:   ErrWrongParams,
		200900: ErrWrongParams,
		990002: ErrWrongParams,
		// share
		4100009: ErrSharedInvalid,
		4100026: ErrSharedNotFound,
		// pickCode
		50003: ErrPickCodeNotExist,
		50001: ErrPickCodeIsEmpty,
		// upload SH1
		402: ErrUploadSH1Invalid,
		400: ErrUploadSigInvalid,
	}
)

func GetErr(code int, respBody ...string) error {
	readableBody := ""
	if len(respBody) > 0 {
		bodyRaw := respBody[0]
		if unquoted, err := strconv.Unquote(strings.Replace(strconv.Quote(bodyRaw), `\\u`, `\u`, -1)); err == nil {
			readableBody = unquoted
		} else {
			readableBody = bodyRaw
		}
		if err := classifyResponseError(code, readableBody); err != nil {
			return err
		}
	}
	errWithMsg := ErrUnexpected
	if err, found := errMap[code]; found {
		errWithMsg = err
	}
	if len(respBody) > 0 {
		if summary := summarizeResponseBody(readableBody); summary != "" {
			return errors.Wrap(errWithMsg, summary)
		}
	}
	return errWithMsg
}

const maxReadableErrorBodyRunes = 240

// summarizeResponseBody extracts a concise, human-readable error description
// from a 115 API response body, preventing echoed multi-line ed2k/magnet URLs
// or full HTML pages from bloating logs and failure reasons.
func summarizeResponseBody(body string) string {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return ""
	}

	if strings.HasPrefix(trimmed, "{") {
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err == nil && len(obj) > 0 {
			if msg := extractJSONErrorSummary(obj); msg != "" {
				return truncateErrorRunes(msg, maxReadableErrorBodyRunes)
			}
		}
	}

	lower := strings.ToLower(trimmed)
	if strings.Contains(lower, "<!doctype html") || strings.Contains(lower, "<html") || strings.Contains(lower, "<body") {
		if start := strings.Index(lower, "<title>"); start >= 0 {
			rest := trimmed[start+len("<title>"):]
			if end := strings.Index(strings.ToLower(rest), "</title>"); end >= 0 {
				title := collapseWhitespace(rest[:end])
				if title != "" {
					return truncateErrorRunes(title, maxReadableErrorBodyRunes)
				}
			}
		}
		return "HTML error response"
	}

	return truncateErrorRunes(collapseWhitespace(trimmed), maxReadableErrorBodyRunes)
}

func extractJSONErrorSummary(obj map[string]any) string {
	msg := firstNonEmptyStringField(obj, "error_msg", "error", "message", "msg")
	code := firstNonZeroIntField(obj, "errcode", "errno", "code")

	if msg == "" {
		if rawRes, ok := obj["result"].([]any); ok {
			for _, item := range rawRes {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if st, ok := m["state"].(bool); ok && st {
					continue
				}
				msg = firstNonEmptyStringField(m, "error_msg", "error", "message", "msg")
				if code == 0 {
					code = firstNonZeroIntField(m, "errcode", "errno", "code")
				}
				if msg != "" || code != 0 {
					break
				}
			}
		}
	}

	msg = collapseWhitespace(msg)
	if msg != "" && code != 0 && !strings.Contains(msg, strconv.Itoa(code)) {
		return fmt.Sprintf("errcode=%d: %s", code, msg)
	}
	if msg != "" {
		return msg
	}
	if code != 0 {
		return fmt.Sprintf("errcode=%d", code)
	}

	// Fallback: drop verbose/echoed payload fields before serializing.
	sanitized := make(map[string]any, len(obj))
	for k, v := range obj {
		switch strings.ToLower(k) {
		case "url", "urls", "result", "data", "html", "body", "info_hash":
			continue
		default:
			sanitized[k] = v
		}
	}
	if len(sanitized) == 0 {
		return ""
	}
	b, err := json.Marshal(sanitized)
	if err != nil {
		return ""
	}
	return string(b)
}

func firstNonEmptyStringField(obj map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := obj[k]; ok {
			if s, ok := v.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					return trimmed
				}
			}
		}
	}
	return ""
}

func firstNonZeroIntField(obj map[string]any, keys ...string) int {
	for _, k := range keys {
		v, ok := obj[k]
		if !ok || v == nil {
			continue
		}
		switch n := v.(type) {
		case float64:
			if int(n) != 0 {
				return int(n)
			}
		case int:
			if n != 0 {
				return n
			}
		case string:
			if parsed, err := strconv.Atoi(strings.TrimSpace(n)); err == nil && parsed != 0 {
				return parsed
			}
		}
	}
	return 0
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func truncateErrorRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes]) + "..."
}

func classifyResponseError(code int, body string) error {
	lower := strings.ToLower(body)
	switch {
	case strings.Contains(lower, "errors.aliyun.com") || strings.Contains(lower, "<title>405</title>") ||
		strings.Contains(body, "访问被阻断") || strings.Contains(body, "访问的URL可能对网站造成安全威胁"):
		return ErrRiskBlocked
	case code == 429 || strings.Contains(body, "请求过于频繁") || strings.Contains(body, "频率限制") ||
		strings.Contains(lower, "rate limit") || strings.Contains(lower, "too many requests"):
		return ErrRateLimited
	case code == 40101035:
		return ErrDoesLoggedOut
	case code == 10008 || strings.Contains(body, "任务已存在") || strings.Contains(body, "任务已经存在"):
		return ErrOfflineTaskExisted
	case code == 99 || code == 990001:
		return ErrNotLogin
	case code == 401 || code == 403 || strings.Contains(body, "登录已失效") || strings.Contains(lower, "not login") || strings.Contains(lower, "cookie"):
		return ErrExpiredCookie
	default:
		return nil
	}
}

type ResultWithErr interface {
	Err(respBody ...string) error
}

func CheckErr(err error, result ResultWithErr, restyResp *resty.Response) error {
	if err == nil {
		err = result.Err(restyResp.String())
	}
	if err != nil {
		return err
	}
	return nil
}
