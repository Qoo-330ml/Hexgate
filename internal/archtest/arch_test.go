package archtest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

const modulePrefix = "github.com/Qoo-330ml/Hexgate/"

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot resolve arch_test.go path")
	}
	root := filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("repo root %q missing go.mod: %v", root, err)
	}
	return root
}

type parsedProdFile struct {
	relPath string
	pkgPath string
	fset    *token.FileSet
	file    *ast.File
}

func walkProdGoFiles(t *testing.T, root string, dirs []string) []parsedProdFile {
	t.Helper()
	fset := token.NewFileSet()
	var out []parsedProdFile

	for _, dir := range dirs {
		absDir := filepath.Join(root, dir)
		if _, err := os.Stat(absDir); err != nil {
			continue
		}
		err := filepath.WalkDir(absDir, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if d.IsDir() {
				name := d.Name()
				if strings.HasPrefix(name, ".") || name == "testdata" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			rel = filepath.ToSlash(rel)
			parsed, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", rel, err)
			}
			pkgDir := filepath.ToSlash(filepath.Dir(rel))
			out = append(out, parsedProdFile{
				relPath: rel,
				pkgPath: pkgDir,
				fset:    fset,
				file:    parsed,
			})
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", dir, err)
		}
	}
	return out
}

func importPathOf(spec *ast.ImportSpec) string {
	v, err := strconv.Unquote(spec.Path.Value)
	if err != nil {
		return ""
	}
	return v
}

func localNameOfImport(spec *ast.ImportSpec, path string) string {
	if spec.Name != nil {
		return spec.Name.Name
	}
	parts := strings.Split(path, "/")
	return parts[len(parts)-1]
}

// TestNoHTTPTestInProductionCode 防止新增生产代码依赖 net/http/httptest。
func TestNoHTTPTestInProductionCode(t *testing.T) {
	root := repoRoot(t)
	files := walkProdGoFiles(t, root, []string{"cmd", "internal", "pkg", "plugins", "drivers"})

	// 已知历史遗留（待后续将 dashboard 总览面板采集改为直接调用 domain 函数后移除）。
	legacyAllowlist := map[string]bool{
		"internal/server/dashboard.go": true,
	}

	for _, pf := range files {
		for _, imp := range pf.file.Imports {
			if importPathOf(imp) == "net/http/httptest" && !legacyAllowlist[pf.relPath] {
				t.Errorf("%s imports net/http/httptest in production code; call domain functions directly instead", pf.relPath)
			}
		}
	}
}

// TestNoUnboundedDefaultHTTPClientInProductionCode 强制生产代码统一使用带超时的 HTTP client（internal/httpx 或 drivers/*/internal/httpx）。
func TestNoUnboundedDefaultHTTPClientInProductionCode(t *testing.T) {
	root := repoRoot(t)
	files := walkProdGoFiles(t, root, []string{"cmd", "internal", "pkg", "plugins", "drivers"})
	banned := map[string]bool{
		"DefaultClient": true,
		"Get":           true,
		"Post":          true,
		"PostForm":      true,
		"Head":          true,
	}

	for _, pf := range files {
		httpAliases := map[string]bool{}
		for _, imp := range pf.file.Imports {
			if importPathOf(imp) == "net/http" {
				alias := localNameOfImport(imp, "net/http")
				if alias != "_" && alias != "." {
					httpAliases[alias] = true
				}
			}
		}
		if len(httpAliases) == 0 {
			continue
		}
		ast.Inspect(pf.file, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || !httpAliases[ident.Name] {
				return true
			}
			if banned[sel.Sel.Name] {
				pos := pf.fset.Position(sel.Pos())
				t.Errorf("%s:%d uses %s.%s; use httpx.Default() / httpx.NewClient instead",
					pf.relPath, pos.Line, ident.Name, sel.Sel.Name)
			}
			return true
		})
	}
}

// TestNoDirectFmtPrintInLibraryPackages 强制 internal/pkg/plugins 使用结构化 zap 日志，避免散落的 fmt.Print* stdout 输出。
func TestNoDirectFmtPrintInLibraryPackages(t *testing.T) {
	root := repoRoot(t)
	files := walkProdGoFiles(t, root, []string{"internal", "pkg", "plugins"})
	banned := map[string]bool{
		"Print":   true,
		"Printf":  true,
		"Println": true,
	}

	for _, pf := range files {
		// plugins/redir302_fastpath.go 中的 debugLogf 受 HEXGATE_REDIR302_DEBUG=1 显式开关控制。
		if pf.relPath == "plugins/redir302_fastpath.go" {
			continue
		}
		fmtAliases := map[string]bool{}
		for _, imp := range pf.file.Imports {
			if importPathOf(imp) == "fmt" {
				alias := localNameOfImport(imp, "fmt")
				if alias != "_" && alias != "." {
					fmtAliases[alias] = true
				}
			}
		}
		if len(fmtAliases) == 0 {
			continue
		}
		ast.Inspect(pf.file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			ident, ok := sel.X.(*ast.Ident)
			if !ok || !fmtAliases[ident.Name] {
				return true
			}
			if banned[sel.Sel.Name] {
				pos := pf.fset.Position(sel.Pos())
				t.Errorf("%s:%d calls %s.%s; use structured zap logging instead",
					pf.relPath, pos.Line, ident.Name, sel.Sel.Name)
			}
			return true
		})
	}
}

// TestPackageLayerBoundaries 守卫核心包之间的单向分层依赖。
func TestPackageLayerBoundaries(t *testing.T) {
	root := repoRoot(t)
	files := walkProdGoFiles(t, root, []string{"cmd", "internal", "pkg", "plugins"})

	type rule struct {
		fromMatch func(pkg string) bool
		forbid    func(imp string) bool
		reason    string
	}

	hasPrefix := func(target, prefix string) bool {
		return target == prefix || strings.HasPrefix(target, prefix+"/")
	}

	rules := []rule{
		{
			fromMatch: func(pkg string) bool { return hasPrefix(pkg, "pkg") },
			forbid: func(imp string) bool {
				return hasPrefix(imp, "internal") || hasPrefix(imp, "plugins") || hasPrefix(imp, "cmd")
			},
			reason: "pkg/* 必须保持为可复用公共包，不得依赖 internal/plugins/cmd",
		},
		{
			fromMatch: func(pkg string) bool {
				return pkg == "internal/httpx" || pkg == "internal/gcfg" || pkg == "internal/playbackstate" || pkg == "internal/iphiofd" || pkg == "internal/hexlog"
			},
			forbid: func(imp string) bool {
				return hasPrefix(imp, "internal/database") || hasPrefix(imp, "internal/server") ||
					hasPrefix(imp, "internal/emby") || hasPrefix(imp, "plugins") || hasPrefix(imp, "cmd")
			},
			reason: "基础设施叶子包不得依赖 database/server/emby/plugins/cmd",
		},
		{
			fromMatch: func(pkg string) bool { return pkg == "internal/emby" },
			forbid: func(imp string) bool {
				return hasPrefix(imp, "internal/database") || hasPrefix(imp, "internal/server") ||
					hasPrefix(imp, "internal/gcfg") || hasPrefix(imp, "plugins") || hasPrefix(imp, "cmd")
			},
			reason: "internal/emby 应保持为无状态协议客户端（仅允许依赖基础设施包）",
		},
		{
			fromMatch: func(pkg string) bool { return hasPrefix(pkg, "internal/database") },
			forbid: func(imp string) bool {
				return hasPrefix(imp, "internal/server") || hasPrefix(imp, "internal/emby") ||
					hasPrefix(imp, "internal/gcfg") || hasPrefix(imp, "plugins") || hasPrefix(imp, "cmd")
			},
			reason: "internal/database 为数据持久层，不得反向依赖业务服务或驱动层",
		},
		{
			fromMatch: func(pkg string) bool { return hasPrefix(pkg, "internal") },
			forbid:    func(imp string) bool { return hasPrefix(imp, "plugins") || hasPrefix(imp, "cmd") },
			reason:    "internal/* 不得反向依赖 plugins 或 cmd/*",
		},
		{
			fromMatch: func(pkg string) bool { return pkg != "cmd/server" && !hasPrefix(pkg, "internal/server") },
			forbid:    func(imp string) bool { return hasPrefix(imp, "internal/server") },
			reason:    "internal/server 仅允许由 cmd/server 入口引用",
		},
		{
			fromMatch: func(pkg string) bool { return pkg != "cmd/caddy" && !hasPrefix(pkg, "plugins") },
			forbid:    func(imp string) bool { return hasPrefix(imp, "plugins") },
			reason:    "plugins 仅允许由 cmd/caddy 入口引用",
		},
	}

	for _, pf := range files {
		for _, imp := range pf.file.Imports {
			full := importPathOf(imp)
			if !strings.HasPrefix(full, modulePrefix) {
				continue
			}
			relImp := strings.TrimPrefix(full, modulePrefix)
			for _, r := range rules {
				if r.fromMatch(pf.pkgPath) && r.forbid(relImp) {
					t.Errorf("%s (%s) imports %s: %s", pf.relPath, pf.pkgPath, relImp, r.reason)
				}
			}
		}
	}
}
