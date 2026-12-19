package cookiesync

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin/ptcatalog"
)

// BrowserCookie represents a single browser cookie entry (Chrome/CookieCloud compatible).
type BrowserCookie struct {
	Name           string  `json:"name"`
	Value          string  `json:"value"`
	Domain         string  `json:"domain,omitempty"`
	Path           string  `json:"path,omitempty"`
	ExpirationDate float64 `json:"expirationDate,omitempty"`
	HTTPOnly       bool    `json:"httpOnly,omitempty"`
	Secure         bool    `json:"secure,omitempty"`
}

// CookieCloudData holds decrypted CookieCloud payload contents.
type CookieCloudData struct {
	CookieData map[string][]BrowserCookie `json:"cookie_data"`
	UpdateTime string                     `json:"update_time,omitempty"`
}

var (
	cookieCloudClientMu    sync.Mutex
	cookieCloudClients     = map[string]*http.Client{}
	cookieCloudClientOrder []string
)

const maxCookieCloudClientCache = 8

func getCookieCloudHTTPClient(proxyURL string) *http.Client {
	key := strings.TrimSpace(proxyURL)
	cookieCloudClientMu.Lock()
	defer cookieCloudClientMu.Unlock()
	if c, ok := cookieCloudClients[key]; ok {
		return c
	}
	if len(cookieCloudClientOrder) >= maxCookieCloudClientCache {
		oldest := cookieCloudClientOrder[0]
		cookieCloudClientOrder = cookieCloudClientOrder[1:]
		if oldClient, ok := cookieCloudClients[oldest]; ok {
			if tr, ok := oldClient.Transport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
			delete(cookieCloudClients, oldest)
		}
	}
	transport := &http.Transport{
		MaxIdleConns:        8,
		MaxIdleConnsPerHost: 4,
		IdleConnTimeout:     60 * time.Second,
	}
	if key != "" {
		if pu, pErr := url.Parse(key); pErr == nil && pu.Scheme != "" && pu.Host != "" {
			transport.Proxy = http.ProxyURL(pu)
		}
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   20 * time.Second,
	}
	cookieCloudClients[key] = client
	cookieCloudClientOrder = append(cookieCloudClientOrder, key)
	return client
}

// FetchCookieCloud downloads and decrypts cookies from a CookieCloud server.
func FetchCookieCloud(ctx context.Context, serverURL, uuid, password, proxyURL string) (*CookieCloudData, error) {
	base := strings.TrimRight(strings.TrimSpace(serverURL), "/")
	uuid = strings.TrimSpace(uuid)
	password = strings.TrimSpace(password)
	if base == "" {
		return nil, fmt.Errorf("CookieCloud 服务器地址不能为空")
	}
	if uuid == "" {
		return nil, fmt.Errorf("CookieCloud UUID 不能为空")
	}
	if password == "" {
		return nil, fmt.Errorf("CookieCloud 端到端加密密码不能为空")
	}
	if _, err := url.ParseRequestURI(base); err != nil {
		return nil, fmt.Errorf("CookieCloud 服务器地址格式无效: %w", err)
	}

	endpoint := base + "/get/" + url.PathEscape(uuid)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("构造 CookieCloud 请求失败: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "Hexgate-CookieSync/1.0")

	client := getCookieCloudHTTPClient(proxyURL)

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("请求 CookieCloud 失败: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("读取 CookieCloud 响应失败: %w", err)
	}
	if resp.StatusCode >= 400 {
		msg := strings.TrimSpace(string(raw))
		if len(msg) > 160 {
			msg = msg[:160]
		}
		return nil, fmt.Errorf("CookieCloud 返回 HTTP %d: %s", resp.StatusCode, msg)
	}

	var envelope struct {
		Encrypted  string                     `json:"encrypted"`
		CookieData map[string][]BrowserCookie `json:"cookie_data"`
		UpdateTime string                     `json:"update_time"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, fmt.Errorf("解析 CookieCloud JSON 失败: %w", err)
	}
	if strings.TrimSpace(envelope.Encrypted) == "" {
		if len(envelope.CookieData) > 0 {
			return &CookieCloudData{
				CookieData: envelope.CookieData,
				UpdateTime: envelope.UpdateTime,
			}, nil
		}
		return nil, fmt.Errorf("CookieCloud 响应中缺少 encrypted 数据（请确认 UUID 是否正确且已上传）")
	}

	plain, err := DecryptCookieCloudPayload(uuid, password, envelope.Encrypted)
	if err != nil {
		return nil, err
	}

	var out CookieCloudData
	if err := json.Unmarshal(plain, &out); err != nil {
		return nil, fmt.Errorf("解析解密后的 Cookie 数据失败（请检查端到端加密密码是否正确）: %w", err)
	}
	if out.UpdateTime == "" {
		out.UpdateTime = envelope.UpdateTime
	}
	if out.CookieData == nil {
		out.CookieData = map[string][]BrowserCookie{}
	}
	return &out, nil
}

// deriveCookieCloudPassphrase computes CookieCloud's standard key: first 16 lowercase hex chars of MD5(uuid + "-" + password).
func deriveCookieCloudPassphrase(uuid, password string) []byte {
	sum := md5.Sum([]byte(uuid + "-" + password))
	hexStr := hex.EncodeToString(sum[:])
	return []byte(hexStr[:16])
}

// evpBytesToKeyMD5 derives a 32-byte AES-256 key and 16-byte IV matching OpenSSL / CryptoJS.AES.
func evpBytesToKeyMD5(passphrase, salt []byte) (key, iv []byte) {
	var derived []byte
	var prev []byte
	for len(derived) < 48 {
		h := md5.New()
		h.Write(prev)
		h.Write(passphrase)
		h.Write(salt)
		prev = h.Sum(nil)
		derived = append(derived, prev...)
	}
	return derived[:32], derived[32:48]
}

// DecryptCookieCloudPayload decrypts a CryptoJS OpenSSL-salted AES-256-CBC base64 payload.
func DecryptCookieCloudPayload(uuid, password, encryptedB64 string) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encryptedB64))
	if err != nil {
		return nil, fmt.Errorf("Base64 解码失败: %w", err)
	}
	if len(raw) < 16+aes.BlockSize || !bytes.Equal(raw[:8], []byte("Salted__")) {
		return nil, errors.New("加密数据格式无效（缺少 Salted__ 头）")
	}
	salt := raw[8:16]
	ciphertext := raw[16:]
	if len(ciphertext)%aes.BlockSize != 0 {
		return nil, errors.New("密文长度不是 AES 块大小的整数倍")
	}

	passphrase := deriveCookieCloudPassphrase(uuid, password)
	key, iv := evpBytesToKeyMD5(passphrase, salt)

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	plain := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plain, ciphertext)

	unpadded, err := pkcs7Unpad(plain, aes.BlockSize)
	if err != nil {
		return nil, fmt.Errorf("解密校验失败（密码或 UUID 可能不正确）: %w", err)
	}
	return unpadded, nil
}

// EncryptCookieCloudPayload encrypts plaintext in the exact CryptoJS OpenSSL-salted format (primarily for tests).
func EncryptCookieCloudPayload(uuid, password string, plaintext []byte) (string, error) {
	salt := make([]byte, 8)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	passphrase := deriveCookieCloudPassphrase(uuid, password)
	key, iv := evpBytesToKeyMD5(passphrase, salt)

	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	padded := pkcs7Pad(plaintext, aes.BlockSize)
	ct := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ct, padded)

	out := make([]byte, 0, 16+len(ct))
	out = append(out, []byte("Salted__")...)
	out = append(out, salt...)
	out = append(out, ct...)
	return base64.StdEncoding.EncodeToString(out), nil
}

func pkcs7Pad(src []byte, blockSize int) []byte {
	padLen := blockSize - (len(src) % blockSize)
	pad := bytes.Repeat([]byte{byte(padLen)}, padLen)
	return append(append([]byte(nil), src...), pad...)
}

func pkcs7Unpad(src []byte, blockSize int) ([]byte, error) {
	if len(src) == 0 || len(src)%blockSize != 0 {
		return nil, errors.New("invalid padded length")
	}
	padLen := int(src[len(src)-1])
	if padLen <= 0 || padLen > blockSize || padLen > len(src) {
		return nil, errors.New("invalid pkcs7 padding")
	}
	for i := len(src) - padLen; i < len(src); i++ {
		if int(src[i]) != padLen {
			return nil, errors.New("corrupted pkcs7 padding")
		}
	}
	return src[:len(src)-padLen], nil
}

// FormatCookieHeader builds a deterministic HTTP Cookie header from browser cookies,
// filtering expired entries and deduplicating by cookie name.
func FormatCookieHeader(cookies []BrowserCookie, now time.Time) string {
	if len(cookies) == 0 {
		return ""
	}
	nowSec := float64(now.Unix())
	byName := make(map[string]string, len(cookies))
	for _, ck := range cookies {
		name := strings.TrimSpace(ck.Name)
		val := strings.TrimSpace(ck.Value)
		if name == "" || val == "" {
			continue
		}
		if ck.ExpirationDate > 0 && ck.ExpirationDate < nowSec {
			continue
		}
		byName[name] = val
	}
	if len(byName) == 0 {
		return ""
	}
	names := make([]string, 0, len(byName))
	for name := range byName {
		names = append(names, name)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+byName[name])
	}
	return strings.Join(parts, "; ")
}

// ExtractCookiesForDomains collects all non-expired cookies from cookieData matching any host in targetDomains.
func ExtractCookiesForDomains(cookieData map[string][]BrowserCookie, targetDomains []string, now time.Time) (cookieHeader string, matchedDomain string, count int) {
	if len(cookieData) == 0 || len(targetDomains) == 0 {
		return "", "", 0
	}
	normTargets := make([]string, 0, len(targetDomains))
	for _, d := range targetDomains {
		if nh := ptcatalog.NormalizeHost(d); nh != "" {
			normTargets = append(normTargets, nh)
		}
	}
	if len(normTargets) == 0 {
		return "", "", 0
	}

	var matched []BrowserCookie
	keys := make([]string, 0, len(cookieData))
	for k := range cookieData {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	for _, bucketDomain := range keys {
		list := cookieData[bucketDomain]
		for _, ck := range list {
			dom := ck.Domain
			if strings.TrimSpace(dom) == "" {
				dom = bucketDomain
			}
			for _, siteHost := range normTargets {
				if ptcatalog.CookieDomainMatchesSite(siteHost, dom) {
					matched = append(matched, ck)
					if matchedDomain == "" {
						matchedDomain = siteHost
					}
					break
				}
			}
		}
	}

	header := FormatCookieHeader(matched, now)
	if header == "" {
		return "", "", 0
	}
	return header, matchedDomain, strings.Count(header, ";") + 1
}
