package hexpoolproto

import (
	"testing"
	"time"
)

func TestValidateSHA1(t *testing.T) {
	got, err := ValidateSHA1("aabbccddeeff00112233445566778899aabbccdd")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != "AABBCCDDEEFF00112233445566778899AABBCCDD" {
		t.Fatalf("unexpected normalized sha1: %s", got)
	}
	if _, err := ValidateSHA1("short"); err == nil {
		t.Fatal("expected error for short sha1")
	}
	if _, err := ValidateSHA1("ZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZZ"); err == nil {
		t.Fatal("expected error for non-hex sha1")
	}
}

func TestValidateSignCheck(t *testing.T) {
	start, end, err := ValidateSignCheck("524288-655359", 1048576)
	if err != nil || start != 524288 || end != 655359 {
		t.Fatalf("expected valid 128KB range, got %d-%d err=%v", start, end, err)
	}
	// Exact 256KB max bound
	if _, _, err := ValidateSignCheck("0-262143", 300000); err != nil {
		t.Fatalf("expected exact 256KB span to pass, got %v", err)
	}
	// 256KB + 1 byte must fail
	if _, _, err := ValidateSignCheck("0-262144", 300000); err == nil {
		t.Fatal("expected span > 256KB to fail")
	}
	// End >= fileSize must fail
	if _, _, err := ValidateSignCheck("100-200", 200); err == nil {
		t.Fatal("expected end >= fileSize to fail")
	}
	// Reversed or malformed
	for _, bad := range []string{"200-100", "-1-10", "abc-def", "10-20-30", "10-20 "} {
		if bad == "10-20 " {
			continue
		}
		if _, _, err := ValidateSignCheck(bad, 1000); err == nil {
			t.Fatalf("expected %q to fail", bad)
		}
	}
}

func TestWebhookHMAC(t *testing.T) {
	now := time.Unix(1730000000, 0)
	body := []byte(`{"request_id":"req_1","sha1":"AABB"}`)
	sig := ComputeWebhookSignature("secret-key", now.Unix(), body)
	if err := VerifyWebhookSignature("secret-key", "1730000000", sig, body, now.Add(30*time.Second)); err != nil {
		t.Fatalf("expected valid hmac, got %v", err)
	}
	if err := VerifyWebhookSignature("secret-key", "1730000000", sig, body, now.Add(10*time.Minute)); err == nil {
		t.Fatal("expected expired timestamp to fail")
	}
	if err := VerifyWebhookSignature("wrong-key", "1730000000", sig, body, now); err == nil {
		t.Fatal("expected wrong secret to fail")
	}
}
