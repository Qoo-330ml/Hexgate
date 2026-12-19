package sdk

import "testing"

func TestExtractFileNameFromDownloadURL(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "115 CDN 英文文件名",
			raw:  "https://cdnfhnfile.115cdn.net/6805f9a8e7/Three.Body.S01E01.2160p.mkv?t=1794806810&u=1",
			want: "Three.Body.S01E01.2160p.mkv",
		},
		{
			name: "115 CDN 中文 URL 编码文件名",
			raw:  "https://cdnfhnfile.115cdn.net/abc/%E4%B8%89%E4%BD%93.S01E01.4K.mkv?t=1794806810",
			want: "三体.S01E01.4K.mkv",
		},
		{
			name: "无后缀哈希路径忽略",
			raw:  "https://cdnfhnfile.115cdn.net/abc/6805f9a8e7b1c2d3e4f5a6b7c8d9e0f1?t=1794806810",
			want: "",
		},
		{
			name: "以斜杠结尾目录路径忽略",
			raw:  "https://cdnfhnfile.115cdn.net/abc/movie.mkv/",
			want: "",
		},
		{
			name: "无扩展名通用路径段忽略",
			raw:  "https://cdnfhnfile.115cdn.net/stream?id=123",
			want: "",
		},
		{
			name: "空字符串",
			raw:  "",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractFileNameFromDownloadURL(tc.raw); got != tc.want {
				t.Fatalf("extractFileNameFromDownloadURL(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}
