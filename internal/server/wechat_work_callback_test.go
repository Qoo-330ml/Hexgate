package server

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
)

func TestWeChatWorkCallbackURLVerification(t *testing.T) {
	oldConfigPath := configPath
	defer func() { configPath = oldConfigPath }()

	dir := t.TempDir()
	configPath = filepath.Join(dir, "config.yaml")
	aesKey := strings.TrimRight(base64.StdEncoding.EncodeToString([]byte("12345678901234567890123456789012")), "=")
	cfg := &gcfg.Config{
		System: gcfg.SystemConfig{WebhookAPIKey: "hexgate-key"},
		Notification: gcfg.NotificationConfig{
			WeChatWorkApps: []gcfg.WeChatWorkAppNotificationConfig{{
				Name:           "企业微信应用",
				Token:          "token",
				EncodingAESKey: aesKey,
			}},
		},
	}
	if err := gcfg.Save(configPath, cfg); err != nil {
		t.Fatal(err)
	}

	plain := "verify-ok"
	encrypted := encryptWeChatWorkTestMessage(t, aesKey, plain)
	signature := signWeChatWorkTestMessage("token", "1780000000", "nonce", encrypted)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.GET("/api/wechatwork/callback/:index", receiveWeChatWorkCallback)
	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/wechatwork/callback/0?key=hexgate-key&msg_signature=%s&timestamp=1780000000&nonce=nonce&echostr=%s", url.QueryEscape(signature), url.QueryEscape(encrypted)), nil)
	rec := httptest.NewRecorder()

	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != plain {
		t.Fatalf("body = %q, want %q", got, plain)
	}
}

func TestWeChatWorkAdminAllowed(t *testing.T) {
	if !wechatWorkAdminAllowed("Alice, Bob", "alice") {
		t.Fatal("configured admin should be allowed")
	}
	if wechatWorkAdminAllowed("Alice, Bob", "Mallory") {
		t.Fatal("unconfigured user should be rejected")
	}
}

func encryptWeChatWorkTestMessage(t *testing.T, encodingAESKey, message string) string {
	t.Helper()
	key, err := wechatWorkAESKey(encodingAESKey)
	if err != nil {
		t.Fatal(err)
	}
	plain := make([]byte, 20+len(message)+len("corp"))
	copy(plain[:16], []byte("1234567890123456"))
	binary.BigEndian.PutUint32(plain[16:20], uint32(len(message)))
	copy(plain[20:], []byte(message))
	copy(plain[20+len(message):], []byte("corp"))
	plain = pkcs7Pad(plain, wechatWorkPKCS7BlockSize)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	encrypted := make([]byte, len(plain))
	cipher.NewCBCEncrypter(block, key[:aes.BlockSize]).CryptBlocks(encrypted, plain)
	return base64.StdEncoding.EncodeToString(encrypted)
}

func signWeChatWorkTestMessage(token, timestamp, nonce, encrypted string) string {
	parts := []string{token, timestamp, nonce, encrypted}
	sort.Strings(parts)
	sum := sha1.Sum([]byte(strings.Join(parts, "")))
	return hex.EncodeToString(sum[:])
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padding := blockSize - len(data)%blockSize
	return append(data, bytes.Repeat([]byte{byte(padding)}, padding)...)
}

func TestMain(m *testing.M) {
	os.Exit(m.Run())
}
