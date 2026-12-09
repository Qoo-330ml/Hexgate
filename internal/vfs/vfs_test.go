package vfs

import "testing"

func TestVFSPathHelpers(t *testing.T) {
	if got := CleanPath(` \video\\movies\ `); got != "/video/movies" {
		t.Fatalf("CleanPath = %q", got)
	}
	if got := CleanPath("0"); got != "/" {
		t.Fatalf("CleanPath(0) = %q", got)
	}
	if got := JoinPath("/Media", "/Shows/S01"); got != "/Media/Shows/S01" {
		t.Fatalf("JoinPath = %q", got)
	}
	if got := ParentPath("/Media/Shows/S01"); got != "/Media/Shows" {
		t.Fatalf("ParentPath = %q", got)
	}
	if got := ResolveRefAsPath("0"); got != "/" {
		t.Fatalf("ResolveRefAsPath(0) = %q", got)
	}
}
