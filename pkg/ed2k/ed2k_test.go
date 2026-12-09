package ed2k

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

func TestMD4RFC1320Vectors(t *testing.T) {
	vectors := []struct {
		in   string
		want string
	}{
		{"", "31d6cfe0d16ae931b73c59d7e0c089c0"},
		{"a", "bde52cb31de33e46245e05fbdbd6fb24"},
		{"abc", "a448017aaf21d8525fc10ae87aa6729d"},
		{"message digest", "d9130a8164549fe818874806e1c7014b"},
		{"abcdefghijklmnopqrstuvwxyz", "d79e1c308aa5bbcdeea8ed63df412da9"},
		{"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789", "043f8582f241db351ce627e153e7f0e4"},
		{"12345678901234567890123456789012345678901234567890123456789012345678901234567890", "e33b4ddc9c38f2199c3e7b164fcc0536"},
	}
	for _, tc := range vectors {
		h := NewMD4()
		_, _ = h.Write([]byte(tc.in))
		got := hex.EncodeToString(h.Sum(nil))
		if got != tc.want {
			t.Fatalf("md4(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestED2KSmallAndMultiChunk(t *testing.T) {
	// Small payload (< 9,728,000 bytes): equals direct MD4.
	gotHex, n, err := HashReader(strings.NewReader("abc"))
	if err != nil || n != 3 {
		t.Fatalf("unexpected err=%v n=%d", err, n)
	}
	if gotHex != "A448017AAF21D8525FC10AE87AA6729D" {
		t.Fatalf("small ed2k mismatch: %s", gotHex)
	}
	link := FormatLink("test|video.mkv", 3, gotHex)
	if link != "ed2k://|file|test_video.mkv|3|A448017AAF21D8525FC10AE87AA6729D|/" {
		t.Fatalf("unexpected link: %s", link)
	}

	// Exact 1-chunk boundary (9,728,000 zero bytes): must include trailing empty-chunk MD4.
	zeros := make([]byte, ChunkSize)
	h := New()
	_, _ = h.Write(zeros)
	gotExact := h.SumHex()

	chunk1 := NewMD4()
	_, _ = chunk1.Write(zeros)
	emptyMD4 := NewMD4().Sum(nil)
	outer := NewMD4()
	_, _ = outer.Write(chunk1.Sum(nil))
	_, _ = outer.Write(emptyMD4)
	wantExact := strings.ToUpper(hex.EncodeToString(outer.Sum(nil)))
	if gotExact != wantExact {
		t.Fatalf("exact chunk boundary mismatch: got %s want %s", gotExact, wantExact)
	}

	// Multi-chunk (ChunkSize + 5 bytes)
	h2 := New()
	_, _ = h2.Write(zeros)
	_, _ = h2.Write([]byte("hello"))
	gotMulti := h2.SumHex()

	chunk2 := NewMD4()
	_, _ = chunk2.Write([]byte("hello"))
	outer2 := NewMD4()
	_, _ = outer2.Write(chunk1.Sum(nil))
	_, _ = outer2.Write(chunk2.Sum(nil))
	wantMulti := strings.ToUpper(hex.EncodeToString(outer2.Sum(nil)))
	if gotMulti != wantMulti {
		t.Fatalf("multi-chunk mismatch: got %s want %s", gotMulti, wantMulti)
	}

	// Streaming writes in odd chunk sizes must match single write
	h3 := New()
	src := bytes.NewReader(append(zeros, []byte("hello")...))
	buf := make([]byte, 4093)
	for {
		nr, rerr := src.Read(buf)
		if nr > 0 {
			_, _ = h3.Write(buf[:nr])
		}
		if rerr != nil {
			break
		}
	}
	if h3.SumHex() != wantMulti {
		t.Fatalf("streamed multi-chunk mismatch: got %s want %s", h3.SumHex(), wantMulti)
	}
}
