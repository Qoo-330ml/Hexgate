package server

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/hexlog"
)

type wechatWorkEncryptedMessage struct {
	Encrypt string `xml:"Encrypt"`
}

const wechatWorkPKCS7BlockSize = 32

func receiveWeChatWorkCallback(c *gin.Context) {
	cfg, app, ok := wechatWorkCallbackConfig(c)
	if !ok {
		return
	}
	if !validExternalAPIKey(cfg, c.Query("key")) {
		c.String(http.StatusUnauthorized, "invalid api key")
		return
	}

	msgSignature := strings.TrimSpace(c.Query("msg_signature"))
	timestamp := strings.TrimSpace(c.Query("timestamp"))
	nonce := strings.TrimSpace(c.Query("nonce"))
	if c.Request.Method == http.MethodGet {
		echostr := strings.TrimSpace(c.Query("echostr"))
		plain, err := decryptWeChatWorkCallback(app, msgSignature, timestamp, nonce, echostr)
		if err != nil {
			c.String(http.StatusBadRequest, err.Error())
			return
		}
		c.String(http.StatusOK, plain)
		return
	}

	const maxWeChatWorkCallbackBodyBytes = 2 << 20
	body, err := io.ReadAll(io.LimitReader(c.Request.Body, maxWeChatWorkCallbackBodyBytes+1))
	if err != nil {
		c.String(http.StatusBadRequest, "read body failed")
		return
	}
	if len(body) > maxWeChatWorkCallbackBodyBytes {
		c.String(http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	var encrypted wechatWorkEncryptedMessage
	if err := xml.Unmarshal(body, &encrypted); err != nil || strings.TrimSpace(encrypted.Encrypt) == "" {
		c.String(http.StatusBadRequest, "invalid encrypted message")
		return
	}
	plain, err := decryptWeChatWorkCallback(app, msgSignature, timestamp, nonce, encrypted.Encrypt)
	if err != nil {
		c.String(http.StatusBadRequest, err.Error())
		return
	}
	if store != nil {
		appName := notificationName(app.Name, c.Param("index"))
		hexlog.New("info", "wechatwork", "wecom.callback_received").
			Narrative("已接收企业微信应用「%s」回调消息（%d 字节）", appName, len(plain)).
			Group("企业微信", hexlog.F("应用", appName), hexlog.F("报文大小", fmt.Sprintf("%d B", len(plain)))).
			Emit(store)
	}
	c.String(http.StatusOK, "success")
	go handleWeChatWorkInteraction(cfg, app, plain)
}

func wechatWorkCallbackConfig(c *gin.Context) (*gcfg.Config, gcfg.WeChatWorkAppNotificationConfig, bool) {
	cfg, err := gcfg.Load(configPath)
	if err != nil {
		c.String(http.StatusInternalServerError, "load config failed")
		return nil, gcfg.WeChatWorkAppNotificationConfig{}, false
	}
	index, err := strconv.Atoi(strings.TrimSpace(c.Param("index")))
	if err != nil || index < 0 || index >= len(cfg.Notification.WeChatWorkApps) {
		c.String(http.StatusNotFound, "wechat work app not found")
		return nil, gcfg.WeChatWorkAppNotificationConfig{}, false
	}
	app := cfg.Notification.WeChatWorkApps[index]
	if strings.TrimSpace(app.Token) == "" || strings.TrimSpace(app.EncodingAESKey) == "" {
		c.String(http.StatusBadRequest, "Token or EncodingAESKey not configured")
		return nil, gcfg.WeChatWorkAppNotificationConfig{}, false
	}
	return cfg, app, true
}

func validExternalAPIKey(cfg *gcfg.Config, key string) bool {
	expected := strings.TrimSpace(cfg.System.WebhookAPIKey)
	key = strings.TrimSpace(key)
	return expected != "" && subtle.ConstantTimeCompare([]byte(key), []byte(expected)) == 1
}

func decryptWeChatWorkCallback(app gcfg.WeChatWorkAppNotificationConfig, msgSignature, timestamp, nonce, encrypted string) (string, error) {
	token := strings.TrimSpace(app.Token)
	encrypted = strings.TrimSpace(encrypted)
	if !validWeChatWorkSignature(token, timestamp, nonce, encrypted, msgSignature) {
		return "", fmt.Errorf("invalid msg_signature")
	}
	key, err := wechatWorkAESKey(app.EncodingAESKey)
	if err != nil {
		return "", err
	}
	raw, err := base64.StdEncoding.DecodeString(encrypted)
	if err != nil {
		return "", fmt.Errorf("decode encrypted message failed")
	}
	if len(raw) == 0 || len(raw)%aes.BlockSize != 0 {
		return "", fmt.Errorf("invalid encrypted message size")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	plainPadded := make([]byte, len(raw))
	cipher.NewCBCDecrypter(block, key[:aes.BlockSize]).CryptBlocks(plainPadded, raw)
	plain, err := pkcs7Unpad(plainPadded, wechatWorkPKCS7BlockSize)
	if err != nil {
		return "", err
	}
	if len(plain) < 20 {
		return "", fmt.Errorf("invalid decrypted message")
	}
	msgLen := int(binary.BigEndian.Uint32(plain[16:20]))
	if msgLen < 0 || 20+msgLen > len(plain) {
		return "", fmt.Errorf("invalid decrypted message length")
	}
	return string(plain[20 : 20+msgLen]), nil
}

func validWeChatWorkSignature(token, timestamp, nonce, encrypted, msgSignature string) bool {
	parts := []string{token, timestamp, nonce, encrypted}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	expected := hex.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(expected), []byte(strings.TrimSpace(msgSignature))) == 1
}

func wechatWorkAESKey(encodingAESKey string) ([]byte, error) {
	key := strings.TrimSpace(encodingAESKey)
	if len(key) != 43 {
		return nil, fmt.Errorf("EncodingAESKey must be 43 characters")
	}
	decoded, err := base64.StdEncoding.DecodeString(key + "=")
	if err != nil {
		return nil, fmt.Errorf("invalid EncodingAESKey")
	}
	if len(decoded) != 32 {
		return nil, fmt.Errorf("invalid EncodingAESKey length")
	}
	return decoded, nil
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, fmt.Errorf("invalid padding size")
	}
	padding := int(data[len(data)-1])
	if padding == 0 || padding > blockSize || padding > len(data) {
		return nil, fmt.Errorf("invalid padding")
	}
	if !bytes.Equal(bytes.Repeat([]byte{byte(padding)}, padding), data[len(data)-padding:]) {
		return nil, fmt.Errorf("invalid padding")
	}
	return data[:len(data)-padding], nil
}

func notificationName(name, fallback string) string {
	if strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	return fallback
}
