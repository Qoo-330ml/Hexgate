package payment

import (
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

// CentsToYuan formats an integer amount in cents into a 2-decimal Yuan string
// without floating-point rounding (e.g., 1500 -> "15.00", 1 -> "0.01").
func CentsToYuan(cents int64) string {
	neg := cents < 0
	if neg {
		cents = -cents
	}
	yuan := cents / 100
	rem := cents % 100
	if neg {
		return fmt.Sprintf("-%d.%02d", yuan, rem)
	}
	return fmt.Sprintf("%d.%02d", yuan, rem)
}

// YuanToCents parses a non-negative Yuan decimal string (up to 2 fractional digits)
// into integer cents without floating-point arithmetic.
func YuanToCents(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, fmt.Errorf("金额为空")
	}
	if strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return 0, fmt.Errorf("金额不能带符号: %q", raw)
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 {
		return 0, fmt.Errorf("金额格式无效: %q", raw)
	}
	intPartStr := parts[0]
	if intPartStr == "" {
		return 0, fmt.Errorf("金额格式无效: %q", raw)
	}
	for _, r := range intPartStr {
		if r < '0' || r > '9' {
			return 0, fmt.Errorf("金额包含非法字符: %q", raw)
		}
	}
	yuan, err := strconv.ParseInt(intPartStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("金额超出范围: %w", err)
	}

	var frac int64
	if len(parts) == 2 {
		fracStr := parts[1]
		if len(fracStr) == 0 || len(fracStr) > 2 {
			return 0, fmt.Errorf("金额小数位无效（最多 2 位）: %q", raw)
		}
		for _, r := range fracStr {
			if r < '0' || r > '9' {
				return 0, fmt.Errorf("金额包含非法字符: %q", raw)
			}
		}
		if len(fracStr) == 1 {
			fracStr += "0"
		}
		frac, err = strconv.ParseInt(fracStr, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("金额小数解析失败: %w", err)
		}
	}

	const maxYuan = (1<<63 - 1) / 100
	if yuan > maxYuan {
		return 0, fmt.Errorf("金额溢出: %q", raw)
	}
	return yuan*100 + frac, nil
}

// AlipayDeeplink builds the mobile Alipay app launch link from a QR URL.
func AlipayDeeplink(qrURL string) string {
	qrURL = strings.TrimSpace(qrURL)
	if qrURL == "" {
		return ""
	}
	return "alipays://platformapi/startapp?appId=20000067&url=" + url.QueryEscape(qrURL)
}
