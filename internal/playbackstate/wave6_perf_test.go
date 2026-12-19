package playbackstate

import (
	"fmt"
	"testing"
	"time"
)

func TestPlaybackStateMultiAccountAndExpiry(t *testing.T) {
	ResetForTest()
	defer ResetForTest()

	Mark("acc1", "srcA", "10.0.0.1", "Infuse/8", 2*time.Second)
	Mark("acc2", "srcA", "10.0.0.1", "Infuse/8", 200*time.Millisecond)
	Mark("acc1", "srcB", "10.0.0.2", "mpv/0.38", 150*time.Millisecond)

	if !HasLease("acc1", "srcA", "10.0.0.1", "Infuse/8") {
		t.Fatalf("expected active lease for acc1/srcA")
	}
	if !HasLeaseForSource("srcA", "10.0.0.1", "Infuse/8") {
		t.Fatalf("expected active source lease for srcA")
	}
	if !HasActiveAccount("acc2") {
		t.Fatalf("expected active account acc2")
	}
	if HasLeaseForSource("srcA", "10.0.0.9", "Infuse/8") {
		t.Fatalf("unexpected active lease for unknown client IP")
	}

	// Shortening acc1/srcA TTL must recompute maxExp correctly.
	Mark("acc1", "srcA", "10.0.0.1", "Infuse/8", 80*time.Millisecond)
	time.Sleep(100 * time.Millisecond)

	if HasLease("acc1", "srcA", "10.0.0.1", "Infuse/8") {
		t.Fatalf("acc1/srcA should have expired after TTL shortening")
	}
	// acc2/srcA (200ms) is still valid, so HasLeaseForSource must remain true.
	if !HasLeaseForSource("srcA", "10.0.0.1", "Infuse/8") {
		t.Fatalf("srcA should still be active via acc2")
	}

	time.Sleep(130 * time.Millisecond)
	if HasLeaseForSource("srcA", "10.0.0.1", "Infuse/8") {
		t.Fatalf("srcA should be expired once all accounts expire")
	}
	if HasActiveAccount("acc1") || HasActiveAccount("acc2") {
		t.Fatalf("expected all accounts expired")
	}
}

func BenchmarkPlaybackState_HasLeaseForSource_1000(b *testing.B) {
	ResetForTest()
	defer ResetForTest()
	for i := 0; i < 1000; i++ {
		Mark(fmt.Sprintf("acc-%d", i%20), fmt.Sprintf("src-%d", i), "10.0.0.1", "Infuse/8", time.Hour)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !HasLeaseForSource("src-777", "10.0.0.1", "Infuse/8") {
			b.Fatal("expected hit")
		}
	}
}

func BenchmarkPlaybackState_HasActiveAccount_1000(b *testing.B) {
	ResetForTest()
	defer ResetForTest()
	for i := 0; i < 1000; i++ {
		Mark(fmt.Sprintf("acc-%d", i%20), fmt.Sprintf("src-%d", i), "10.0.0.1", "Infuse/8", time.Hour)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if !HasActiveAccount("acc-13") {
			b.Fatal("expected hit")
		}
	}
}
