package iphiofd

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"math/rand"
	"strings"
	"time"
)

const (
	pStr     = "3kp"
	tail     = "135"
	alphabet = "0123456789abcdefghijklmnopqrstuvwxyz"
)

func randStr(n int) string {
	var sb strings.Builder
	sb.Grow(n)
	for i := 0; i < n; i++ {
		sb.WriteByte(alphabet[rand.Intn(len(alphabet))])
	}
	return sb.String()
}

func buildSecurityFields(serviceID string) (k, t, x, r string) {
	arr := []byte(randStr(7))
	for _, ch := range pStr {
		idx := rand.Intn(len(arr) + 1)
		arr = append(arr, 0)
		copy(arr[idx+1:], arr[idx:])
		arr[idx] = byte(ch)
	}
	d := string(arr)

	var kPos strings.Builder
	for _, ch := range pStr {
		idx := strings.Index(d, string(ch))
		kPos.WriteString(fmt.Sprintf("%d", idx))
	}

	tRand := randStr(22)
	k = d + tRand

	j := rand.Intn(10)
	ts := time.Now().UnixMilli()
	t = fmt.Sprintf("%d%d%s%s", j, ts, kPos.String(), tail)

	r = randStr(32)

	v := t + serviceID + t + r + k
	hash := md5.Sum([]byte(v))
	x = hex.EncodeToString(hash[:]) + randStr(8)

	return
}
