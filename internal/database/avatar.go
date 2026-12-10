package database

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const (
	DiceBearAvatarStyleURL     = "https://api.dicebear.com/9.x/big-smile/svg"
	currentAvatarSeedNamespace = "hexgate-big-smile:"
)

// DefaultAvatarURL returns a stable default avatar URL for each account seed.
func DefaultAvatarURL(seed string) string {
	seed = strings.TrimSpace(seed)
	if seed == "" {
		seed = "hexgate"
	}
	digest := sha256.Sum256([]byte(currentAvatarSeedNamespace + seed))
	return DiceBearAvatarStyleURL + "?seed=" + hex.EncodeToString(digest[:])
}

func IsDefaultAvatarURL(seed, value string) bool {
	value = strings.TrimSpace(value)
	return value == "" || value == DefaultAvatarURL(seed)
}

func IsCustomAvatarURL(seed, value string) bool {
	return !IsDefaultAvatarURL(seed, value)
}
