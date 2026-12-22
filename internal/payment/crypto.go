package payment

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

const provisioningHKDFInfo = "hexgate-payment-provisioning-v1"

// ProvisioningPayload holds short-lived credentials for a paid new-account order.
// It is encrypted with AES-256-GCM at order creation and permanently wiped once
// the Emby account is provisioned or the order expires/closes.
type ProvisioningPayload struct {
	Username string `json:"username"`
	Password string `json:"password"`
	Email    string `json:"email,omitempty"`
}

// DeriveProvisioningKey derives a 32-byte AES-256 key from masterSecret via HKDF-SHA256.
func DeriveProvisioningKey(masterSecret []byte) ([]byte, error) {
	if len(masterSecret) == 0 {
		return nil, errors.New("master secret is empty")
	}
	return hkdf.Key(sha256.New, masterSecret, nil, provisioningHKDFInfo, 32)
}

// EncryptProvisioningPayload encrypts a ProvisioningPayload using AES-256-GCM
// and returns a base64url-encoded string (12-byte nonce + ciphertext + tag).
func EncryptProvisioningPayload(key []byte, payload ProvisioningPayload) (string, error) {
	if len(key) != 32 {
		return "", fmt.Errorf("invalid AES-256 key length: %d", len(key))
	}
	plaintext, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, plaintext, nil)
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

// DecryptProvisioningPayload decrypts a base64url AES-256-GCM provisioning blob.
func DecryptProvisioningPayload(key []byte, encoded string) (*ProvisioningPayload, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("invalid AES-256 key length: %d", len(key))
	}
	encoded = strings.TrimSpace(encoded)
	if encoded == "" {
		return nil, errors.New("provisioning payload is empty")
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode provisioning payload: %w", err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("provisioning payload is truncated")
	}
	nonce := raw[:gcm.NonceSize()]
	ciphertext := raw[gcm.NonceSize():]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, fmt.Errorf("decrypt provisioning payload: %w", err)
	}
	var out ProvisioningPayload
	if err := json.Unmarshal(plaintext, &out); err != nil {
		return nil, fmt.Errorf("unmarshal provisioning payload: %w", err)
	}
	return &out, nil
}

const orderIDAlphabet = "0123456789ABCDEFGHJKLMNPQRSTUVWXYZ"

// GenerateOrderID generates a 20-char unique order ID: HG + yyMMddHHmmss + 6 random chars.
func GenerateOrderID(now time.Time) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	suffix := make([]byte, 6)
	for i := range suffix {
		suffix[i] = orderIDAlphabet[int(b[i])%len(orderIDAlphabet)]
	}
	return "HG" + now.Format("060102150405") + string(suffix)
}

// GenerateRefundID generates a unique refund ID: RF + yyMMddHHmmss + 6 random chars.
func GenerateRefundID(now time.Time) string {
	var b [6]byte
	_, _ = rand.Read(b[:])
	suffix := make([]byte, 6)
	for i := range suffix {
		suffix[i] = orderIDAlphabet[int(b[i])%len(orderIDAlphabet)]
	}
	return "RF" + now.Format("060102150405") + string(suffix)
}

// GenerateQueryToken creates a 32-byte random base64url token and its lowercase SHA-256 hex digest.
func GenerateQueryToken() (raw string, hashHex string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	raw = base64.RawURLEncoding.EncodeToString(buf)
	return raw, HashQueryToken(raw), nil
}

// HashQueryToken computes lowercase hex SHA-256 of a query token.
func HashQueryToken(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}
