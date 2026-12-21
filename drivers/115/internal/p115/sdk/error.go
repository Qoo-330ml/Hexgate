package sdk

import (
	"strconv"
	"strings"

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
		return errors.Wrap(errWithMsg, readableBody)
	}
	return errWithMsg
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
