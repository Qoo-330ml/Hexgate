package database

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

const (
	DiceBearAvatarStyleURL     = "https://api.dicebear.com/9.x/big-smile/svg"
	LegacyDiceBearStyleURL     = "https://api.dicebear.com/9.x/adventurer-neutral/svg"
	LegacyAvatarURL            = "/avater.jpg"
	currentAvatarSeedNamespace = "hexgate-big-smile:"
	legacyAvatarSeedNamespace  = "hexgate-adventurer-neutral:"
)

// DefaultAvatarURL returns a stable, avatar-looking seed for each account.
func DefaultAvatarURL(seed string) string {
	return avatarURLForStyle(DiceBearAvatarStyleURL, currentAvatarSeedNamespace, seed)
}

func LegacyDefaultAvatarURL(seed string) string {
	return avatarURLForStyle(LegacyDiceBearStyleURL, legacyAvatarSeedNamespace, seed)
}

func avatarURLForStyle(styleURL, namespace, seed string) string {
	seed = strings.TrimSpace(seed)
	if seed == "" {
		seed = "hexgate"
	}
	digest := sha256.Sum256([]byte(namespace + seed))
	return styleURL + "?seed=" + hex.EncodeToString(digest[:])
}

func IsLegacyAvatarURL(value string) bool {
	value = strings.TrimSpace(value)
	return value == "" || value == LegacyAvatarURL
}

func IsCustomAvatarURL(seed, value string) bool {
	value = strings.TrimSpace(value)
	return !IsLegacyAvatarURL(value) && !IsDefaultAvatarURL(seed, value)
}

func IsDefaultAvatarURL(seed, value string) bool {
	value = strings.TrimSpace(value)
	return value == DefaultAvatarURL(seed) || value == LegacyDefaultAvatarURL(seed)
}

func IsLegacyDefaultAvatarURL(seed, value string) bool {
	return strings.TrimSpace(value) == LegacyDefaultAvatarURL(seed)
}
