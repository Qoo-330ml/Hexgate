package iplocation

import "testing"

func TestFormatLocationFiltersIP138MemberNoise(t *testing.T) {
	got := formatLocation("中国江苏省淮安市\n会员查看区县", "", "", "移动")
	want := "中国江苏省淮安市 | 移动"
	if got != want {
		t.Fatalf("formatLocation() = %q, want %q", got, want)
	}
}

func TestCleanValueFiltersIP138MemberNoise(t *testing.T) {
	got := cleanValue("中国江苏省淮安市\n会员查看区县 上报纠错 Ping")
	want := "中国江苏省淮安市"
	if got != want {
		t.Fatalf("cleanValue() = %q, want %q", got, want)
	}
}
