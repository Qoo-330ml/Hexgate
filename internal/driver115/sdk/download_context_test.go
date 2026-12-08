package sdk

import (
	"context"
	"errors"
	"testing"
)

func TestDownloadRequestsHonorCanceledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	client := Default()
	if _, err := client.DownloadWithUAByAndroidAPIContext(ctx, "pick-code", "test"); !errors.Is(err, context.Canceled) {
		t.Fatalf("android download error = %v, want context canceled", err)
	}
	if _, err := client.DownloadWithUAContext(ctx, "pick-code", "test"); !errors.Is(err, context.Canceled) {
		t.Fatalf("chrome download error = %v, want context canceled", err)
	}
}
