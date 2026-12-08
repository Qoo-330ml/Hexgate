package dualdriver

import (
	"context"
	"sync"
	"testing"

	"github.com/Qoo-330ml/Hexgate/internal/driver115"
)

func TestLastDownloadDriverTypeIsCookieWhenOnlyCookieDriver(t *testing.T) {
	d := NewDualDriver(&driver115.Driver115{})
	if got := d.LastDownloadDriverType(); got != "cookie" {
		t.Fatalf("只有 cookie 驱动时应恒为 cookie, got %q", got)
	}
}

func TestLastDownloadDriverTypeConcurrentReads(t *testing.T) {
	d := NewDualDriver(&driver115.Driver115{})

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				if got := d.LastDownloadDriverType(); got != "cookie" {
					t.Errorf("并发读取应恒为 cookie, got %q", got)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestLastDownloadDriverTypeWithoutDriver(t *testing.T) {
	d := NewDualDriver(nil)
	if got := d.LastDownloadDriverType(); got != "" {
		t.Fatalf("无驱动时应返回空字符串, got %q", got)
	}
	if _, err := d.DownloadInfoWithUA(context.Background(), "pick", "ua"); err == nil {
		t.Fatal("无 cookie 驱动时取链应返回错误")
	}
	if _, err := d.GetDownloadURLWithUA(context.Background(), "pick", "ua"); err == nil {
		t.Fatal("无 cookie 驱动时获取链接应返回错误")
	}
	if d.LastDownloadDriverType() != "" {
		t.Fatal("失败的取链不应改变驱动类型")
	}
}

func TestHasOpenIsAlwaysFalse(t *testing.T) {
	d := NewDualDriver(&driver115.Driver115{})
	if d.HasOpen() {
		t.Fatal("当前实现不支持 open 驱动")
	}
	if !d.HasCookie() {
		t.Fatal("应识别出 cookie 驱动")
	}
	if d.LastDownloadDriverType() != "cookie" {
		t.Fatal("取链来源应恒为 cookie")
	}
}
