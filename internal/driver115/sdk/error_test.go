package sdk

import (
	"errors"
	"testing"
)

func TestGetErrClassifiesRiskBlocked(t *testing.T) {
	err := GetErr(0, `<!doctypehtml><html><title>405</title><img src="https://errors.aliyun.com/images/405.png"></html>`)
	if !errors.Is(err, ErrRiskBlocked) {
		t.Fatalf("err=%v, want ErrRiskBlocked", err)
	}
}

func TestGetErrClassifiesRateLimited(t *testing.T) {
	err := GetErr(429, `too many requests`)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err=%v, want ErrRateLimited", err)
	}
}

func TestGetErrClassifiesExpiredCookie(t *testing.T) {
	err := GetErr(99, `user not login`)
	if !errors.Is(err, ErrExpiredCookie) {
		t.Fatalf("err=%v, want ErrExpiredCookie", err)
	}
}
