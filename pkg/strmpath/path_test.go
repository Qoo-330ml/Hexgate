package strmpath

import (
	"strings"
	"testing"
)

func TestExpectedStrmRelPathMatchesOutputRules(t *testing.T) {
	got, err := ExpectedStrmRelPath("Media/Shows/Season 1/Episode 01.mkv", "Media/Shows", 0)
	if err != nil {
		t.Fatal(err)
	}
	if got != "Season 1/Episode 01.strm" {
		t.Fatalf("path = %q", got)
	}

	got, err = ExpectedStrmRelPath("Media/Shows/Show/Season 1/Episode 01.mkv", "Media/Shows", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got != "Season 1/Episode 01.strm" {
		t.Fatalf("stripped path = %q", got)
	}
}

func TestExpectedStrmRelPathShortensLongNames(t *testing.T) {
	name := strings.Repeat("剧", 200) + ".mkv"
	got, err := ExpectedStrmRelPath("root/"+name, "root", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len([]byte(got)) > MaxOutputNameBytes || !strings.HasSuffix(got, ".strm") {
		t.Fatalf("shortened path = %q (%d bytes)", got, len([]byte(got)))
	}
}
