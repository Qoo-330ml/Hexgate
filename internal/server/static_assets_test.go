package server

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// frontendDistAssetPattern 匹配 static.go 中直接以字符串字面量引用的前端产物路径。
var frontendDistAssetPattern = regexp.MustCompile(`"\./frontend/dist/([^"/]+)"`)

// 由 vite 构建生成、不需要出现在 frontend/public 下的路径。
var generatedFrontendAssets = map[string]bool{
	"assets":     true,
	"index.html": true,
}

// TestStaticRoutesReferenceExistingAssets 防止再次出现「发布时清理静态资源，
// 但后端/前端仍在引用」导致的资源 404（例如 0.0.62 误删 logo.png）。
func TestStaticRoutesReferenceExistingAssets(t *testing.T) {
	source, err := os.ReadFile("static.go")
	if err != nil {
		t.Fatalf("read static.go: %v", err)
	}

	matches := frontendDistAssetPattern.FindAllStringSubmatch(string(source), -1)
	if len(matches) == 0 {
		t.Fatal("static.go 中未找到任何 ./frontend/dist 资源引用，检查测试匹配规则是否失效")
	}

	publicDir := filepath.Join("..", "..", "frontend", "public")
	for _, match := range matches {
		name := match[1]
		if generatedFrontendAssets[name] {
			continue
		}
		if _, err := os.Stat(filepath.Join(publicDir, name)); err != nil {
			t.Errorf("static.go 引用了 ./frontend/dist/%s，但 frontend/public/%s 不存在：%v", name, name, err)
		}
	}
}
