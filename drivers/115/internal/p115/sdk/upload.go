package sdk

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/drivers/115/internal/httpx"
	hash "github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/crypto"
	cipher "github.com/Qoo-330ml/Hexgate/drivers/115/internal/p115/crypto/ec115"
	"github.com/aliyun/aliyun-oss-go-sdk/oss"
	"github.com/pkg/errors"
)

// GetDigestResult get digest of file or stream
func (c *Pan115Client) GetDigestResult(r io.Reader) (*hash.DigestResult, error) {
	d := hash.DigestResult{}
	return &d, hash.Digest(r, &d)
}

// GetUploadEndpoint get upload endPoint
func (c *Pan115Client) GetUploadEndpoint(endpoint *UploadEndpointResp) error {
	req := c.NewRequest().
		ForceContentType("application/json;charset=UTF-8").
		SetResult(&endpoint)
	_, err := req.Get(ApiGetUploadEndpoint)
	if err != nil {
		return err
	}
	return nil
}

// GetUploadInfo get some info for upload
func (c *Pan115Client) GetUploadInfo() error {
	result := UploadInfoResp{}
	req := c.NewRequest().
		ForceContentType("application/json;charset=UTF-8").
		SetResult(&result)
	resp, err := req.Post(ApiUploadInfo)
	if err = CheckErr(err, &result, resp); err != nil {
		return err
	}
	c.Userkey = result.Userkey
	c.UserID = result.UserID
	c.UploadMetaInfo = &result.UploadMetaInfo
	return nil
}

// UploadAvailable check and prepare to upload
func (c *Pan115Client) UploadAvailable() (bool, error) {
	if c.UserID != 0 && len(c.Userkey) > 0 {
		return true, nil
	}
	if err := c.GetUploadInfo(); err != nil {
		return false, err
	}
	return true, nil
}

// UploadFastOrByOSS Upload By OSS when unable to rapid upload file
// Deprecated: As of v1.0.22, this function simply calls [RapidUploadOrByOSS].
func (c *Pan115Client) UploadFastOrByOSS(dirID, fileName string, fileSize int64, r io.ReadSeeker) error {
	return c.RapidUploadOrByOSS(dirID, fileName, fileSize, r)
}

// RapidUploadOrByOSS Upload By OSS when unable to rapid upload file
func (c *Pan115Client) RapidUploadOrByOSS(dirID, fileName string, fileSize int64, r io.ReadSeeker) error {
	var (
		err      error
		digest   *hash.DigestResult
		fastInfo *UploadInitResp
	)

	if ok, err := c.UploadAvailable(); err != nil || !ok {
		return err
	}
	if fileSize > c.UploadMetaInfo.SizeLimit {
		return ErrUploadTooLarge
	}
	if digest, err = c.GetDigestResult(r); err != nil {
		return err
	}
	// 闪传
	if fastInfo, err = c.RapidUpload(
		digest.Size, fileName, dirID, digest.PreID, digest.QuickID, r,
	); err != nil {
		return err
	}
	if ok, err := fastInfo.Ok(); err != nil {
		return err
	} else if ok {
		return nil
	}
	if _, err = r.Seek(0, io.SeekStart); err != nil {
		return err
	}
	// 闪传失败，普通上传
	return c.UploadByOSS(&fastInfo.UploadOSSParams, r, dirID)
}

// getOSSEndpoint get oss endpoint 利用阿里云内网上传文件，需要在阿里云服务器上运行本程序，同时也需要115在服务器的所在地域开通了阿里云OSS
func (c *Pan115Client) getOSSEndpoint(enableInternalUpload bool) string {
	if enableInternalUpload {
		uploadEndpoint := UploadEndpointResp{}
		if err := c.GetUploadEndpoint(&uploadEndpoint); err != nil {
			// TODO warn error log
			return OSSEndpoint
		}
		i := strings.Index(uploadEndpoint.Endpoint, ".aliyuncs.com")
		if i > -1 {
			endpoint := uploadEndpoint.Endpoint[:i] + "-internal" + uploadEndpoint.Endpoint[i:]
			return endpoint
		}
	}
	return OSSEndpoint
}

// GetOSSEndpoint get oss endpoint 利用阿里云内网上传文件，需要在阿里云服务器上运行本程序，同时也需要115在服务器的所在地域开通了阿里云OSS
func (c *Pan115Client) GetOSSEndpoint(enableInternalUpload bool) string {
	return c.getOSSEndpoint(enableInternalUpload)
}

var (
	// ossMultipartThreshold is the file size threshold above which uploadByOSS automatically
	// switches from single PutObject (OSS hard limit 5 GB) to sequential multipart upload.
	ossMultipartThreshold int64 = 4 * GB
	// ossMultipartDefaultPartSize is the target part size for multipart uploads (16 MB).
	ossMultipartDefaultPartSize int64 = 16 * MB
	// uploadCheckRetryDelays controls backoff between directory checks after a normal OSS upload.
	uploadCheckRetryDelays = []time.Duration{
		0,
		500 * time.Millisecond,
		1 * time.Second,
		1500 * time.Millisecond,
		2 * time.Second,
	}
	// callbackErrorCheckRetryDelays controls backoff when verifying cloud state after OSS 203 CallbackFailed.
	callbackErrorCheckRetryDelays = []time.Duration{
		2 * time.Second,
		2 * time.Second,
		3 * time.Second,
		4 * time.Second,
		5 * time.Second,
	}
)

// IsOSSCallbackFailedError reports whether err represents an Aliyun OSS HTTP 203 CallbackFailed error.
// HTTP 203 means the object body was uploaded to OSS successfully and only the callback response failed/timed out.
func IsOSSCallbackFailedError(err error) bool {
	if err == nil {
		return false
	}
	var svcErr oss.ServiceError
	if errors.As(err, &svcErr) {
		if svcErr.StatusCode == 203 || strings.EqualFold(strings.TrimSpace(svcErr.Code), "CallbackFailed") {
			return true
		}
	}
	var svcErrPtr *oss.ServiceError
	if errors.As(err, &svcErrPtr) && svcErrPtr != nil {
		if svcErrPtr.StatusCode == 203 || strings.EqualFold(strings.TrimSpace(svcErrPtr.Code), "CallbackFailed") {
			return true
		}
	}
	msg := err.Error()
	return strings.Contains(msg, "StatusCode=203") && strings.Contains(msg, "CallbackFailed")
}

func isOSSAuthExpiredError(err error) bool {
	if err == nil {
		return false
	}
	var svcErr oss.ServiceError
	if errors.As(err, &svcErr) {
		code := strings.ToLower(strings.TrimSpace(svcErr.Code))
		if code == "securitytokenexpired" || code == "invalidaccesskeyid" || svcErr.StatusCode == 403 {
			return true
		}
	}
	var svcErrPtr *oss.ServiceError
	if errors.As(err, &svcErrPtr) && svcErrPtr != nil {
		code := strings.ToLower(strings.TrimSpace(svcErrPtr.Code))
		if code == "securitytokenexpired" || code == "invalidaccesskeyid" || svcErrPtr.StatusCode == 403 {
			return true
		}
	}
	return false
}

// UploadByOSS use aliyun sdk to upload
func (c *Pan115Client) UploadByOSS(params *UploadOSSParams, r io.Reader, dirID string) error {
	_, err := c.UploadByOSSResult(params, r, dirID, "")
	return err
}

func (c *Pan115Client) listDirForUploadCheck(dirID string) (*[]File, error) {
	return c.List(dirID)
}

func (c *Pan115Client) UploadByOSSResult(params *UploadOSSParams, r io.Reader, dirID, fileName string) (*File, error) {
	return c.uploadByOSSResultWithFns(params, r, dirID, fileName, true, c.uploadByOSS, c.listDirForUploadCheck)
}

// UploadByOSSWithoutCheckFallback skips directory listing on normal OSS success (0 extra List RPCs),
// but if OSS returns 203 CallbackFailed it verifies the target directory before failing.
func (c *Pan115Client) UploadByOSSWithoutCheckFallback(params *UploadOSSParams, r io.Reader, dirID, fileName string) (*File, error) {
	return c.uploadByOSSResultWithFns(params, r, dirID, fileName, false, c.uploadByOSS, c.listDirForUploadCheck)
}

func (c *Pan115Client) uploadByOSSResultWithFns(
	params *UploadOSSParams,
	r io.Reader,
	dirID, fileName string,
	checkOnSuccess bool,
	uploadFn func(*UploadOSSParams, io.Reader) error,
	listFn func(string) (*[]File, error),
) (*File, error) {
	uploadErr := uploadFn(params, r)
	if uploadErr != nil {
		if !IsOSSCallbackFailedError(uploadErr) || strings.TrimSpace(dirID) == "" {
			return nil, uploadErr
		}
		verified, verifyErr := checkUploadStatusWithFn(dirID, params.SHA1, fileName, params.FileSize, callbackErrorCheckRetryDelays, listFn)
		if verifyErr == nil && verified != nil {
			return verified, nil
		}
		return nil, uploadErr
	}
	if !checkOnSuccess {
		return nil, nil
	}
	return checkUploadStatusWithFn(dirID, params.SHA1, fileName, params.FileSize, uploadCheckRetryDelays, listFn)
}

func (c *Pan115Client) UploadByOSSWithoutCheck(params *UploadOSSParams, r io.Reader) error {
	return c.uploadByOSS(params, r)
}

func resolveOSSUploadSize(params *UploadOSSParams, r io.Reader) int64 {
	if params != nil && params.FileSize > 0 {
		return params.FileSize
	}
	if f, ok := r.(*os.File); ok {
		if info, err := f.Stat(); err == nil && info.Size() > 0 {
			return info.Size()
		}
	}
	if seeker, ok := r.(io.Seeker); ok {
		if cur, err := seeker.Seek(0, io.SeekCurrent); err == nil {
			if end, err := seeker.Seek(0, io.SeekEnd); err == nil {
				_, _ = seeker.Seek(cur, io.SeekStart)
				if end-cur > 0 {
					return end - cur
				}
			}
		}
	}
	return 0
}

func (c *Pan115Client) uploadByOSS(params *UploadOSSParams, r io.Reader) error {
	fileSize := resolveOSSUploadSize(params, r)
	if fileSize >= ossMultipartThreshold {
		return c.uploadByMultipartStream(params, fileSize, r)
	}
	ossToken, err := c.GetOSSToken()
	if err != nil {
		return err
	}
	ossClient, err := oss.New(c.getOSSEndpoint(c.UseInternalUpload), ossToken.AccessKeyID, ossToken.AccessKeySecret)
	if err != nil {
		return err
	}
	bucket, err := ossClient.Bucket(params.Bucket)
	if err != nil {
		return err
	}

	if err = bucket.PutObject(params.Object, r, OssOption(params, ossToken)...); err != nil {
		return err
	}
	return nil
}

func (c *Pan115Client) checkUploadStatus(dirID, sha1, fileName string) (*File, error) {
	return checkUploadStatusWithFn(dirID, sha1, fileName, 0, uploadCheckRetryDelays, c.listDirForUploadCheck)
}

func checkUploadStatusWithFn(dirID, sha1, fileName string, expectedSize int64, delays []time.Duration, listFn func(string) (*[]File, error)) (*File, error) {
	if len(delays) == 0 {
		delays = uploadCheckRetryDelays
	}
	var lastErr error
	for _, delay := range delays {
		if delay > 0 {
			time.Sleep(delay)
		}
		files, err := listFn(dirID)
		if err != nil {
			lastErr = err
			continue
		}
		if matched := matchUploadedCloudFile(files, sha1, fileName, expectedSize); matched != nil {
			return matched, nil
		}
		lastErr = ErrUploadFailed
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, ErrUploadFailed
}

func matchUploadedCloudFile(files *[]File, sha1, fileName string, expectedSize int64) *File {
	if files == nil {
		return nil
	}
	sha1 = strings.TrimSpace(sha1)
	if sha1 != "" {
		for _, fileInfo := range *files {
			if strings.EqualFold(fileInfo.Sha1, sha1) {
				if expectedSize > 0 && fileInfo.Size > 0 && fileInfo.Size != expectedSize {
					continue
				}
				matched := fileInfo
				return &matched
			}
		}
	}
	if fileName != "" {
		for _, fileInfo := range *files {
			if fileInfo.Name != fileName {
				continue
			}
			// 若云端和本地都有 SHA1 且不匹配，绝不误认同名异内容文件。
			if sha1 != "" && strings.TrimSpace(fileInfo.Sha1) != "" && !strings.EqualFold(fileInfo.Sha1, sha1) {
				continue
			}
			if expectedSize > 0 && fileInfo.Size > 0 && fileInfo.Size != expectedSize {
				continue
			}
			matched := fileInfo
			return &matched
		}
	}
	return nil
}

// GetOSSToken get oss token for oss upload
func (c *Pan115Client) GetOSSToken() (*UploadOSSTokenResp, error) {
	result := UploadOSSTokenResp{}
	req := c.NewRequest().
		ForceContentType("application/json;charset=UTF-8").
		SetResult(&result)

	resp, err := req.Get(ApiUploadOSSToken)
	return &result, CheckErr(err, &result, resp)
}

// UploadSHA1 upload a sha1, alias of RapidUpload
// Deprecated: As of v1.0.22, this function simply calls [RapidUpload].
func (c *Pan115Client) UploadSHA1(fileSize int64, fileName, dirID, preID, fileID string, r io.ReadSeeker) (*UploadInitResp, error) {
	return c.RapidUpload(fileSize, fileName, dirID, preID, fileID, r)
}

// RapidUploadBySHA1 attempts a rapid upload with known whole-file SHA1.
// If 115 asks for a range signature, signVal must already contain that range SHA1.
func (c *Pan115Client) RapidUploadBySHA1(fileSize int64, fileName, dirID, sha1Value, signKey, signVal string) (*UploadInitResp, error) {
	return c.rapidUploadBySHA1(fileSize, fileName, dirID, sha1Value, signKey, signVal)
}

type RapidUploadRangeRequiredError struct {
	SignKey   string
	SignCheck string
}

func (e *RapidUploadRangeRequiredError) Error() string {
	return fmt.Sprintf("rapid upload requires range signature: %s", e.SignCheck)
}

// RapidUpload rapid upload
func (c *Pan115Client) RapidUpload(fileSize int64, fileName, dirID, preID, fileID string, r io.ReadSeeker) (*UploadInitResp, error) {
	return c.rapidUpload(fileSize, fileName, dirID, preID, fileID, r)
}

func (c *Pan115Client) rapidUploadBySHA1(fileSize int64, fileName, dirID, fileID, signKey, signVal string) (*UploadInitResp, error) {
	return c.rapidUpload(fileSize, fileName, dirID, "", fileID, nil, signKey, signVal)
}

func (c *Pan115Client) rapidUpload(fileSize int64, fileName, dirID, preID, fileID string, r io.ReadSeeker, initialSign ...string) (*UploadInitResp, error) {
	var (
		ecdhCipher   *cipher.EcdhCipher
		encrypted    []byte
		decrypted    []byte
		encodedToken string
		err          error
		target       = "U_1_" + dirID
		bodyBytes    []byte
		result       = UploadInitResp{}
		fileSizeStr  = strconv.FormatInt(fileSize, 10)
	)
	if ecdhCipher, err = cipher.NewEcdhCipher(); err != nil {
		return nil, err
	}

	if ok, err := c.UploadAvailable(); !ok || err != nil {
		return nil, err
	}

	userID := strconv.FormatInt(c.UserID, 10)
	curAppVer := GetAppVer()
	form := url.Values{}
	form.Set("appid", "0")
	form.Set("appversion", curAppVer)
	form.Set("userid", userID)
	form.Set("filename", fileName)
	form.Set("filesize", fileSizeStr)
	form.Set("fileid", fileID)
	form.Set("target", target)
	form.Set("sig", c.GenerateSignature(fileID, target))
	form.Set("topupload", "true")

	signKey, signVal := "", ""
	if len(initialSign) >= 2 {
		signKey, signVal = initialSign[0], initialSign[1]
	}
	const maxRapidAttempts = 5
	for attempt := 0; attempt < maxRapidAttempts; attempt++ {
		t := NowMilli()

		if encodedToken, err = ecdhCipher.EncodeToken(t.ToInt64()); err != nil {
			return nil, err
		}

		params := map[string]string{
			"k_ec": encodedToken,
		}

		form.Set("t", t.String())
		form.Set("token", c.GenerateToken(fileID, preID, t.String(), fileSizeStr, signKey, signVal))
		if signKey != "" && signVal != "" {
			form.Set("sign_key", signKey)
			form.Set("sign_val", signVal)
		}
		if encrypted, err = ecdhCipher.Encrypt([]byte(form.Encode())); err != nil {
			return nil, err
		}

		req := c.NewRequest().
			SetQueryParams(params).
			SetBody(encrypted).
			SetHeaderVerbatim("Content-Type", "application/x-www-form-urlencoded").
			SetDoNotParseResponse(true)
		resp, err := req.Post(ApiUploadInit)
		if err != nil {
			return nil, err
		}
		data := resp.RawBody()
		if data == nil {
			return nil, ErrUnexpected
		}
		bodyBytes, err = httpx.ReadAllLimited(data, httpx.MaxResponseBytes)
		_ = data.Close()
		if err != nil {
			return nil, err
		}
		if decrypted, err = ecdhCipher.Decrypt(bodyBytes); err != nil {
			return nil, err
		}
		result = UploadInitResp{}
		if err = CheckErr(json.Unmarshal(decrypted, &result), &result, resp); err != nil {
			return nil, err
		}
		result.SHA1 = fileID
		result.FileSize = fileSize
		if result.Status == 7 {
			if r == nil {
				return &result, &RapidUploadRangeRequiredError{SignKey: result.SignKey, SignCheck: result.SignCheck}
			}
			if attempt == maxRapidAttempts-1 {
				return nil, fmt.Errorf("rapid upload exceeded max signature challenge retries")
			}
			// Update signKey & signVal
			signKey = result.SignKey
			if signVal, err = c.UploadDigestRange(r, result.SignCheck); err != nil {
				return nil, fmt.Errorf("calculate upload sign range %q failed: %w", result.SignCheck, err)
			}
			continue
		}
		break
	}

	return &result, nil
}

const (
	md5Salt = "Qclm8MGWUv59TnrR0XPg"
)

var (
	appVerMu sync.RWMutex
	appVer   = "30.5.1"
)

func SetAppVer(ver string) {
	appVerMu.Lock()
	appVer = ver
	appVerMu.Unlock()
}

func GetAppVer() string {
	appVerMu.RLock()
	v := appVer
	appVerMu.RUnlock()
	return v
}

func (c *Pan115Client) UploadDigestRange(r io.ReadSeeker, rangeSpec string) (result string, err error) {
	var start, end int64
	if _, err = fmt.Sscanf(rangeSpec, "%d-%d", &start, &end); err != nil {
		return
	}
	if start < 0 || end < start {
		return "", fmt.Errorf("invalid range")
	}
	h := sha1.New()
	size, seekErr := r.Seek(0, io.SeekEnd)
	if seekErr != nil {
		return "", seekErr
	}
	if end >= size {
		return "", fmt.Errorf("range %d-%d exceeds file size %d", start, end, size)
	}
	if _, err = r.Seek(start, io.SeekStart); err != nil {
		return "", err
	}
	if _, err = io.CopyN(h, r, end-start+1); err == nil {
		result = strings.ToUpper(hex.EncodeToString(h.Sum(nil)))
	}
	if _, seekErr = r.Seek(0, io.SeekStart); seekErr != nil && err == nil {
		err = seekErr
	}

	return
}

func (c *Pan115Client) GenerateSignature(fileID, target string) string {
	sh1hash := sha1.Sum([]byte(strconv.FormatInt(c.UserID, 10) + fileID + target + "0"))
	sigStr := c.Userkey + hex.EncodeToString(sh1hash[:]) + "000000"
	sh1Sig := sha1.Sum([]byte(sigStr))
	return strings.ToUpper(hex.EncodeToString(sh1Sig[:]))
}

func (c *Pan115Client) GenerateToken(fileID, preID, timeStamp, fileSize, signKey, signVal string) string {
	userID := strconv.FormatInt(c.UserID, 10)
	userIDMd5 := md5.Sum([]byte(userID))
	tokenMd5 := md5.Sum([]byte(md5Salt + fileID + fileSize + signKey + signVal + userID + timeStamp + hex.EncodeToString(userIDMd5[:]) + GetAppVer()))
	return hex.EncodeToString(tokenMd5[:])
}

// UploadFastOrByMultipart upload by mutipart blocks when unable to rapid upload
// Deprecated: As of v1.0.22, this function simply calls [RapidUploadOrByMultipart].
func (c *Pan115Client) UploadFastOrByMultipart(dirID, fileName string, fileSize int64, r *os.File, opts ...UploadMultipartOption) error {
	return c.RapidUploadOrByMultipart(dirID, fileName, fileSize, r, opts...)
}

// RapidUploadOrByMultipart upload by mutipart blocks when unable to rapid upload
func (c *Pan115Client) RapidUploadOrByMultipart(dirID, fileName string, fileSize int64, r *os.File, opts ...UploadMultipartOption) error {
	var (
		err      error
		digest   *hash.DigestResult
		fastInfo *UploadInitResp
	)

	if ok, err := c.UploadAvailable(); err != nil || !ok {
		return err
	}
	if fileSize > c.UploadMetaInfo.SizeLimit {
		return ErrUploadTooLarge
	}
	if digest, err = c.GetDigestResult(r); err != nil {
		return err
	}
	// 闪传
	if fastInfo, err = c.RapidUpload(
		digest.Size, fileName, dirID, digest.PreID, digest.QuickID, r,
	); err != nil {
		return err
	}
	if ok, err := fastInfo.Ok(); err != nil {
		return err
	} else if ok {
		return nil
	}
	if _, err = r.Seek(0, io.SeekStart); err != nil {
		return err
	}

	// 闪传失败，上传
	if digest.Size <= KB { // 文件大小小于1KB，改用普通模式上传
		return c.UploadByOSS(&fastInfo.UploadOSSParams, r, dirID)
	}
	// 分片上传
	return c.UploadByMultipart(&fastInfo.UploadOSSParams, digest.Size, r, dirID, opts...)
}

// UploadByMultipart upload by mutipart blocks
func (c *Pan115Client) UploadByMultipart(params *UploadOSSParams, fileSize int64, f *os.File, dirID string, opts ...UploadMultipartOption) error {
	return c.uploadByMultipartStream(params, fileSize, f, opts...)
}

func (c *Pan115Client) uploadByMultipartStream(params *UploadOSSParams, fileSize int64, r io.Reader, opts ...UploadMultipartOption) error {
	options := DefaultUploadMultipartOptions()
	for _, opt := range opts {
		if opt != nil {
			opt(options)
		}
	}
	if options.Timeout <= 0 {
		options.Timeout = 24 * time.Hour
	}
	if options.TokenRefreshTime <= 0 {
		options.TokenRefreshTime = 50 * time.Minute
	}

	chunks, err := planMultipartChunks(fileSize, ossMultipartDefaultPartSize)
	if err != nil {
		return err
	}

	endpoint := c.getOSSEndpoint(c.UseInternalUpload)
	buildBucket := func(tok *UploadOSSTokenResp) (*oss.Bucket, error) {
		ossClient, err := oss.New(
			endpoint,
			tok.AccessKeyID,
			tok.AccessKeySecret,
			oss.EnableMD5(true),
			oss.EnableCRC(true),
		)
		if err != nil {
			return nil, err
		}
		return ossClient.Bucket(params.Bucket)
	}

	ossToken, err := c.GetOSSToken()
	if err != nil {
		return err
	}
	tokenFetchedAt := time.Now()
	bucket, err := buildBucket(ossToken)
	if err != nil {
		return err
	}

	imur, err := bucket.InitiateMultipartUpload(params.Object,
		oss.SetHeader(OssSecurityTokenHeaderName, ossToken.SecurityToken),
		oss.UserAgentHeader(OSSUserAgent),
		oss.EnableSha1(),
		oss.Sequential(), // oss 启用 Sequential 必须按顺序上传，确保 115 校验完整 SHA1
	)
	if err != nil {
		return err
	}

	startTime := time.Now()
	parts := make([]oss.UploadPart, 0, len(chunks))
	readerAt, hasReaderAt := r.(io.ReaderAt)
	readSeeker, hasReadSeeker := r.(io.ReadSeeker)
	var streamBuf []byte

	refreshTokenAndBucket := func() error {
		nextTok, tokErr := c.GetOSSToken()
		if tokErr != nil {
			return errors.Wrap(tokErr, "刷新 OSS token 失败")
		}
		nextBucket, bErr := buildBucket(nextTok)
		if bErr != nil {
			return bErr
		}
		ossToken = nextTok
		bucket = nextBucket
		tokenFetchedAt = time.Now()
		return nil
	}

	abortUpload := func() {
		_ = bucket.AbortMultipartUpload(imur, OssPartOption(ossToken)...)
	}

	for _, chunk := range chunks {
		if time.Since(startTime) > options.Timeout {
			abortUpload()
			return fmt.Errorf("multipart upload timed out after %s", options.Timeout)
		}
		if time.Since(tokenFetchedAt) >= options.TokenRefreshTime {
			if err := refreshTokenAndBucket(); err != nil {
				abortUpload()
				return err
			}
		}

		// 若既不支持 ReaderAt 也不支持 ReadSeeker，先一次性读入缓冲以支持重试。
		var fixedChunkData []byte
		if !hasReaderAt && !hasReadSeeker {
			if int64(cap(streamBuf)) < chunk.Size {
				streamBuf = make([]byte, chunk.Size)
			}
			fixedChunkData = streamBuf[:chunk.Size]
			if _, err := io.ReadFull(r, fixedChunkData); err != nil {
				abortUpload()
				return errors.Wrapf(err, "读取分片 %d 数据失败", chunk.Number)
			}
		}

		var (
			part    oss.UploadPart
			partErr error
		)
		for retry := 0; retry < 3; retry++ {
			if retry > 0 {
				time.Sleep(time.Duration(retry) * time.Second)
			}
			var partReader io.Reader
			switch {
			case hasReaderAt:
				partReader = io.NewSectionReader(readerAt, chunk.Offset, chunk.Size)
			case hasReadSeeker:
				if _, seekErr := readSeeker.Seek(chunk.Offset, io.SeekStart); seekErr != nil {
					partErr = seekErr
					continue
				}
				partReader = io.LimitReader(readSeeker, chunk.Size)
			default:
				partReader = bytes.NewReader(fixedChunkData)
			}

			part, partErr = bucket.UploadPart(
				imur,
				partReader,
				chunk.Size,
				chunk.Number,
				OssPartOption(ossToken)...,
			)
			if partErr == nil {
				break
			}
			if isOSSAuthExpiredError(partErr) {
				if refErr := refreshTokenAndBucket(); refErr != nil {
					partErr = refErr
					break
				}
			}
		}
		if partErr != nil {
			abortUpload()
			return errors.Wrapf(partErr, "上传第 %d/%d 个分片失败", chunk.Number, len(chunks))
		}
		parts = append(parts, part)
	}

	if time.Since(tokenFetchedAt) >= options.TokenRefreshTime {
		if err := refreshTokenAndBucket(); err != nil {
			abortUpload()
			return err
		}
	}

	var bodyBytes []byte
	if _, err := bucket.CompleteMultipartUpload(imur, parts,
		append(
			OssOption(params, ossToken),
			oss.CallbackResult(&bodyBytes),
		)...); err != nil {
		return err
	}

	if len(bytes.TrimSpace(bodyBytes)) == 0 {
		return nil
	}
	var uploadResult UploadResult
	if err = json.Unmarshal(bodyBytes, &uploadResult); err != nil {
		return err
	}
	return uploadResult.Err(string(bodyBytes))
}

func planMultipartChunks(fileSize, targetPartSize int64) ([]oss.FileChunk, error) {
	if fileSize <= 0 {
		return nil, fmt.Errorf("invalid multipart file size: %d", fileSize)
	}
	const (
		minPartSize int64 = 100 * KB
		maxPartSize int64 = 4 * GB
		maxParts    int64 = 10000
	)
	partSize := targetPartSize
	if partSize < minPartSize {
		partSize = minPartSize
	}
	if partSize > maxPartSize {
		partSize = maxPartSize
	}
	numParts := (fileSize + partSize - 1) / partSize
	if numParts > maxParts {
		partSize = (fileSize + maxParts - 1) / maxParts
		if rem := partSize % MB; rem != 0 {
			partSize += MB - rem
		}
		if partSize > maxPartSize {
			return nil, fmt.Errorf("file size %d exceeds OSS multipart limit", fileSize)
		}
		numParts = (fileSize + partSize - 1) / partSize
	}
	chunks := make([]oss.FileChunk, 0, numParts)
	for offset, num := int64(0), 1; offset < fileSize; offset, num = offset+partSize, num+1 {
		sz := partSize
		if remaining := fileSize - offset; remaining < sz {
			sz = remaining
		}
		chunks = append(chunks, oss.FileChunk{
			Number: num,
			Offset: offset,
			Size:   sz,
		})
	}
	return chunks, nil
}

// SplitFile computes OSS multipart chunks for a file of fileSize bytes.
func SplitFile(_ string, fileSize int64) ([]oss.FileChunk, error) {
	return planMultipartChunks(fileSize, ossMultipartDefaultPartSize)
}

// OssPartOption returns OSS options valid for UploadPart and AbortMultipartUpload (without Callback headers).
func OssPartOption(ossToken *UploadOSSTokenResp) []oss.Option {
	return []oss.Option{
		oss.SetHeader(OssSecurityTokenHeaderName, ossToken.SecurityToken),
		oss.UserAgentHeader(OSSUserAgent),
	}
}

// OssOption get options
func OssOption(params *UploadOSSParams, ossToken *UploadOSSTokenResp) []oss.Option {
	options := []oss.Option{
		oss.SetHeader(OssSecurityTokenHeaderName, ossToken.SecurityToken),
		oss.Callback(base64.StdEncoding.EncodeToString([]byte(params.Callback.Callback))),
		oss.CallbackVar(base64.StdEncoding.EncodeToString([]byte(params.Callback.CallbackVar))),
		oss.UserAgentHeader(OSSUserAgent),
	}
	return options
}
