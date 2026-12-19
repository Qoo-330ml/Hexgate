package gcfg

import (
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestNormalizeAndValidateTrustedProxies(t *testing.T) {
	got := NormalizeTrustedProxies([]string{" 192.168.10.6/32, private ", "10.0.0.0/8\n192.168.10.6/32", "PRIVATE_RANGES"})
	want := []string{"192.168.10.6/32", "private_ranges", "10.0.0.0/8"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("NormalizeTrustedProxies() = %#v, want %#v", got, want)
	}

	if err := ValidateTrustedProxies(want); err != nil {
		t.Fatalf("ValidateTrustedProxies(%#v) unexpected error: %v", want, err)
	}
	if err := ValidateTrustedProxies([]string{"192.168.10.6", "2001:db8::/32"}); err != nil {
		t.Fatalf("ValidateTrustedProxies(single ip + ipv6 cidr) unexpected error: %v", err)
	}
	if err := ValidateTrustedProxies([]string{"192.168.10.6/32", "not-an-ip"}); err == nil {
		t.Fatal("expected error for invalid trusted_proxies entry")
	}

	args := CaddyfileTrustedProxyArgs([]string{"192.168.10.6", "private", "bad-entry", "10.0.0.0/8"})
	wantArgs := []string{"192.168.10.6/32", "private_ranges", "10.0.0.0/8"}
	if !reflect.DeepEqual(args, wantArgs) {
		t.Fatalf("CaddyfileTrustedProxyArgs() = %#v, want %#v", args, wantArgs)
	}
}

func TestResolveClientIP(t *testing.T) {
	luckyOnly, invalid := ParseTrustedProxyPrefixes([]string{"192.168.10.6/32"})
	if len(invalid) != 0 {
		t.Fatalf("unexpected invalid entries: %#v", invalid)
	}
	multiHop, _ := ParseTrustedProxyPrefixes([]string{"192.168.10.6/32", "10.0.0.2/32"})
	privateRanges, _ := ParseTrustedProxyPrefixes([]string{"private_ranges"})

	cases := []struct {
		name        string
		remoteAddr  string
		xff         []string
		realIP      string
		trusted     []string
		wantIP      string
		wantTrusted bool
	}{
		{
			name:        "empty trusted proxies ignores XFF and X-Real-Ip",
			remoteAddr:  "192.168.10.6:54321",
			xff:         []string{"180.164.8.134"},
			realIP:      "104.224.157.218",
			trusted:     nil,
			wantIP:      "192.168.10.6",
			wantTrusted: false,
		},
		{
			name:        "untrusted remote ignores XFF even inside LAN",
			remoteAddr:  "192.168.10.99:54321",
			xff:         []string{"180.164.8.134"},
			realIP:      "104.224.157.218",
			trusted:     []string{"192.168.10.6/32"},
			wantIP:      "192.168.10.99",
			wantTrusted: false,
		},
		{
			name:        "trusted Lucky strips self from right and returns public IP",
			remoteAddr:  "192.168.10.6:54321",
			xff:         []string{"180.164.8.134, 192.168.10.6"},
			trusted:     []string{"192.168.10.6/32"},
			wantIP:      "180.164.8.134",
			wantTrusted: true,
		},
		{
			name:        "trusted Lucky ignores spoofed leftmost XFF by walking right-to-left",
			remoteAddr:  "192.168.10.6:54321",
			xff:         []string{"1.1.1.1, 180.164.8.134"},
			realIP:      "2.2.2.2",
			trusted:     []string{"192.168.10.6/32"},
			wantIP:      "180.164.8.134",
			wantTrusted: true,
		},
		{
			name:        "multi-hop trusted proxies strip right-to-left across multiple headers",
			remoteAddr:  "192.168.10.6:54321",
			xff:         []string{"1.1.1.1, 180.164.8.134", "10.0.0.2"},
			trusted:     []string{"192.168.10.6/32", "10.0.0.2/32"},
			wantIP:      "180.164.8.134",
			wantTrusted: true,
		},
		{
			name:        "explicit private_ranges preserves LAN client when all hops are private",
			remoteAddr:  "192.168.10.6:54321",
			xff:         []string{"192.168.10.50, 192.168.10.6"},
			trusted:     []string{"private_ranges"},
			wantIP:      "192.168.10.50",
			wantTrusted: true,
		},
		{
			name:        "IPv4-mapped IPv6 remote matches IPv4 CIDR",
			remoteAddr:  "[::ffff:192.168.10.6]:54321",
			xff:         []string{"240e:3b4:1234::56, ::ffff:192.168.10.6"},
			trusted:     []string{"192.168.10.6/32"},
			wantIP:      "240e:3b4:1234::56",
			wantTrusted: true,
		},
		{
			name:        "trusted proxy falls back to X-Real-Ip only when XFF is absent",
			remoteAddr:  "192.168.10.6:54321",
			realIP:      "180.164.8.134",
			trusted:     []string{"192.168.10.6/32"},
			wantIP:      "180.164.8.134",
			wantTrusted: true,
		},
		{
			name:        "malformed rightmost XFF stops leftward walk and falls back to remote_ip",
			remoteAddr:  "192.168.10.6:54321",
			xff:         []string{"180.164.8.134, not-an-ip"},
			realIP:      "2.2.2.2",
			trusted:     []string{"192.168.10.6/32"},
			wantIP:      "192.168.10.6",
			wantTrusted: true,
		},
	}

	_ = luckyOnly
	_ = multiHop
	_ = privateRanges

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prefixes, _ := ParseTrustedProxyPrefixes(tc.trusted)
			h := make(http.Header)
			for _, v := range tc.xff {
				h.Add("X-Forwarded-For", v)
			}
			if tc.realIP != "" {
				h.Set("X-Real-Ip", tc.realIP)
			}
			gotIP, gotTrusted := ResolveClientIP(tc.remoteAddr, h, prefixes)
			if gotIP != tc.wantIP || gotTrusted != tc.wantTrusted {
				t.Fatalf("ResolveClientIP() = (%q, %v), want (%q, %v)", gotIP, gotTrusted, tc.wantIP, tc.wantTrusted)
			}
		})
	}
}

func TestConfigLoadNormalizesTrustedProxies(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(`
system:
  trusted_proxies:
    - "192.168.10.6/32, private"
    - "192.168.10.6/32"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"192.168.10.6/32", "private_ranges"}
	if !reflect.DeepEqual(cfg.System.TrustedProxies, want) {
		t.Fatalf("cfg.System.TrustedProxies = %#v, want %#v", cfg.System.TrustedProxies, want)
	}
}
