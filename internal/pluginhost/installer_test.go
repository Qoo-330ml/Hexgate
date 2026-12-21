package pluginhost

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func buildTestSourcePluginBinary(t *testing.T, id, version string) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	repoRoot := filepath.Clean(filepath.Join(wd, "..", ".."))
	sdkPath := filepath.Join(repoRoot, "pkg", "vfsplugin")

	srcDir := t.TempDir()
	goMod := fmt.Sprintf(`module testplugin_%s

go 1.26.0

require github.com/Qoo-330ml/Hexgate/pkg/vfsplugin v0.0.0

replace github.com/Qoo-330ml/Hexgate/pkg/vfsplugin => %s
`, id, sdkPath)
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}

	mainGo := fmt.Sprintf(`package main

import (
	"context"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type demoPlugin struct{}

func (demoPlugin) Manifest() vfsplugin.Manifest {
	return vfsplugin.Manifest{
		ID:          %q,
		Category:    vfsplugin.CategorySource,
		DisplayName: "Demo Private Source " + %q,
		Version:     %q,
		APIVersion:  vfsplugin.APIVersion,
		Capabilities: []vfsplugin.Capability{
			vfsplugin.CapSourceSearch,
			vfsplugin.CapSourceTMDBIndexed,
		},
	}
}

func (demoPlugin) BuildInstance(_ context.Context, _ vfsplugin.InstanceConfig) (vfsplugin.Instance, error) {
	return nil, vfsplugin.NewError(vfsplugin.ErrCodeUnsupported, "source only")
}

func main() {
	vfsplugin.ServeCLI(demoPlugin{})
}
`, id, version, version)
	if err := os.WriteFile(filepath.Join(srcDir, "main.go"), []byte(mainGo), 0o644); err != nil {
		t.Fatalf("write main.go: %v", err)
	}

	outBin := filepath.Join(srcDir, "hexgate-source-"+id)
	cmd := exec.Command("go", "build", "-o", outBin, ".")
	cmd.Dir = srcDir
	cmd.Env = append(os.Environ(), "GOWORK=off")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build test plugin failed: %v\n%s", err, string(out))
	}
	return outBin
}

func makeTarGzBytes(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	if err := tw.WriteHeader(&tar.Header{
		Name: name,
		Mode: 0o755,
		Size: int64(len(data)),
	}); err != nil {
		t.Fatalf("tar header: %v", err)
	}
	if _, err := tw.Write(data); err != nil {
		t.Fatalf("tar write: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("tar close: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

func makeZipBytes(t *testing.T, name string, data []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(name)
	if err != nil {
		t.Fatalf("zip create: %v", err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatalf("zip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("zip close: %v", err)
	}
	return buf.Bytes()
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func TestPluginInstallerUploadManifestUpgradeAndUninstall(t *testing.T) {
	ctx := context.Background()
	binV1Path := buildTestSourcePluginBinary(t, "privdemo", "1.0.0")
	binV2Path := buildTestSourcePluginBinary(t, "privdemo", "2.0.0")
	binV1, err := os.ReadFile(binV1Path)
	if err != nil {
		t.Fatalf("read v1: %v", err)
	}
	binV2, err := os.ReadFile(binV2Path)
	if err != nil {
		t.Fatalf("read v2: %v", err)
	}

	root := t.TempDir()
	builtinDir := filepath.Join(root, "builtin", "sources")
	installRoot := filepath.Join(root, "data", "plugins")
	runDir, err := os.MkdirTemp("/tmp", "hg-inst-*")
	if err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	if err := os.MkdirAll(builtinDir, 0o755); err != nil {
		t.Fatalf("mkdir builtin: %v", err)
	}

	mgr := NewManager(Options{
		PluginDirs: []string{
			filepath.Join(installRoot, "sources"),
			builtinDir,
		},
		InstallRoot: installRoot,
		RunDir:      runDir,
		StateDir:    filepath.Join(installRoot, "state"),
		SocketsFile: filepath.Join(runDir, "sockets.json"),
	})
	defer mgr.StopAll()

	// 1. Reject non-executable / invalid payload.
	if _, err := mgr.InstallFromReader(ctx, strings.NewReader("not-a-binary"), "bad.bin", InstallOptions{}); err == nil {
		t.Fatal("expected error for invalid binary payload")
	}

	// 2. Upload .zip archive and verify installation + dynamic category discovery.
	zipV1 := makeZipBytes(t, "privdemo-bin", binV1)
	res1, err := mgr.InstallFromReader(ctx, bytes.NewReader(zipV1), "privdemo.zip", InstallOptions{
		ExpectedSHA256: sha256Hex(zipV1),
	})
	if err != nil {
		t.Fatalf("InstallFromReader zip v1 failed: %v", err)
	}
	if !res1.OK || res1.Package.ID != "privdemo" || res1.Package.Manifest.Version != "1.0.0" || res1.Package.Source != "external" {
		t.Fatalf("unexpected v1 install result: %+v", res1)
	}
	if !mgr.isSourcePlugin("privdemo") {
		t.Fatal("expected privdemo to be dynamically recognized as source plugin")
	}

	// 3. Re-installing without AllowOverwrite should return PluginConflictError.
	_, err = mgr.InstallFromReader(ctx, bytes.NewReader(binV2), "hexgate-source-privdemo", InstallOptions{})
	var conflictErr *PluginConflictError
	if !errors.As(err, &conflictErr) {
		t.Fatalf("expected PluginConflictError, got: %v", err)
	}
	if conflictErr.ExistingVersion != "1.0.0" || conflictErr.IncomingVersion != "2.0.0" {
		t.Fatalf("unexpected conflict details: %+v", conflictErr)
	}

	// 4. Remote manifest + registry URL flow with SHA-256 verification and upgrade.
	tarV2 := makeTarGzBytes(t, "hexgate-source-privdemo", binV2)
	tarV2SHA := sha256Hex(tarV2)
	var activeAuth string
	manifestVersion := "2.0.0"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if activeAuth != "" && r.Header.Get("Authorization") != activeAuth {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("unauthorized"))
			return
		}
		switch r.URL.Path {
		case "/registry.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(PluginRegistryIndex{
				Schema: PluginRegistrySchemaV1,
				Name:   "Private Hub",
				Plugins: []PluginRegistryEntry{
					{
						ID:          "privdemo",
						Category:    "source",
						DisplayName: "Demo Private Source",
						Version:     manifestVersion,
						ManifestURL: "/privdemo/manifest.json",
					},
				},
			})
		case "/privdemo/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(PluginPackageManifest{
				Schema:      PluginPackageSchemaV1,
				ID:          "privdemo",
				Category:    "source",
				DisplayName: "Demo Private Source",
				Version:     manifestVersion,
				APIVersion:  "vfs.v1",
				Artifacts: map[string]PackageArtifactSpec{
					HostPlatformKey(): {
						URL:    "/privdemo/pkg.tar.gz",
						SHA256: tarV2SHA,
						Size:   int64(len(tarV2)),
					},
				},
			})
		case "/privdemo/pkg.tar.gz":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(tarV2)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	activeAuth = "Bearer top-secret-token"
	inspectedReg, err := mgr.InspectURL(ctx, InstallOptions{
		URL:        srv.URL + "/registry.json",
		AuthHeader: "top-secret-token",
	})
	if err != nil {
		t.Fatalf("InspectURL registry failed: %v", err)
	}
	if inspectedReg.Kind != "registry" || len(inspectedReg.Registry.Plugins) != 1 || !inspectedReg.Registry.Plugins[0].HasUpdate {
		t.Fatalf("unexpected registry inspect result: %+v", inspectedReg)
	}

	res2, err := mgr.InstallFromURL(ctx, InstallOptions{
		URL:            srv.URL + "/registry.json",
		PluginID:       "privdemo",
		AuthHeader:     "top-secret-token",
		AllowOverwrite: true,
	})
	if err != nil {
		t.Fatalf("InstallFromURL from registry failed: %v", err)
	}
	if !res2.Replaced || res2.PreviousVersion != "1.0.0" || res2.Package.Manifest.Version != "2.0.0" || !res2.Package.CanUpgrade {
		t.Fatalf("unexpected v2 install result: %+v", res2)
	}

	// Verify ListPackages includes metadata and running state.
	listed := mgr.ListPackages(ctx, "source")
	if len(listed.Packages) != 1 || listed.Packages[0].Manifest.Version != "2.0.0" || !listed.Packages[0].CanUpgrade {
		t.Fatalf("unexpected ListPackages output: %+v", listed)
	}

	// CheckUpdate reports no update when version matches, and update when remote bumps.
	updNone, err := mgr.CheckUpdate(ctx, "privdemo", "top-secret-token", "")
	if err != nil || updNone.HasUpdate {
		t.Fatalf("expected no update, got %+v err=%v", updNone, err)
	}
	manifestVersion = "2.1.0"
	updAvail, err := mgr.CheckUpdate(ctx, "privdemo", "top-secret-token", "")
	if err != nil || !updAvail.HasUpdate || updAvail.LatestVersion != "2.1.0" {
		t.Fatalf("expected update available, got %+v err=%v", updAvail, err)
	}

	// 5. Place a builtin binary of the same ID, verify override detection & fallback on uninstall.
	if err := os.WriteFile(filepath.Join(builtinDir, "hexgate-source-privdemo"), binV1, 0o755); err != nil {
		t.Fatalf("write builtin fallback: %v", err)
	}
	slots := mgr.DiscoverBinarySlots()
	if slots["privdemo"].Source != "override" || !slots["privdemo"].HasBuiltinFallback {
		t.Fatalf("expected override slot, got %+v", slots["privdemo"])
	}

	uninst, err := mgr.UninstallPlugin(ctx, "privdemo", true)
	if err != nil {
		t.Fatalf("UninstallPlugin failed: %v", err)
	}
	if !uninst.OK || !uninst.FallbackBuiltin {
		t.Fatalf("expected fallback to builtin after uninstall, got %+v", uninst)
	}
	mfAfter, err := mgr.LookupPluginManifest(ctx, "privdemo")
	if err != nil || mfAfter.Version != "1.0.0" {
		t.Fatalf("expected builtin v1.0.0 after uninstall, got mf=%+v err=%v", mfAfter, err)
	}
}

func TestExtractRemoteURLAndAuth(t *testing.T) {
	t.Run("userinfo single token", func(t *testing.T) {
		reqU, sanU, auth, err := extractRemoteURLAndAuth("https://github_pat_secret@raw.githubusercontent.com/org/repo/dist/registry.json", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantClean := "https://raw.githubusercontent.com/org/repo/dist/registry.json"
		if reqU != wantClean || sanU != wantClean {
			t.Fatalf("reqU=%q sanU=%q, want %q", reqU, sanU, wantClean)
		}
		if auth != "Bearer github_pat_secret" {
			t.Fatalf("auth=%q, want Bearer github_pat_secret", auth)
		}
	})

	t.Run("userinfo bearer sentinel and basic auth", func(t *testing.T) {
		_, sanU, auth, err := extractRemoteURLAndAuth("https://bearer:tok_abc@example.com/manifest.json", "")
		if err != nil || sanU != "https://example.com/manifest.json" || auth != "Bearer tok_abc" {
			t.Fatalf("bearer sentinel failed: sanU=%q auth=%q err=%v", sanU, auth, err)
		}
		_, sanU2, auth2, err := extractRemoteURLAndAuth("https://alice:s3cr3t@example.com/manifest.json", "")
		if err != nil || sanU2 != "https://example.com/manifest.json" || !strings.HasPrefix(auth2, "Basic ") {
			t.Fatalf("basic auth failed: sanU=%q auth=%q err=%v", sanU2, auth2, err)
		}
	})

	t.Run("query token stripped on github and sanitized everywhere", func(t *testing.T) {
		reqU, sanU, auth, err := extractRemoteURLAndAuth("https://raw.githubusercontent.com/org/repo/dist/registry.json?token=ghp_999&v=1", "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if reqU != "https://raw.githubusercontent.com/org/repo/dist/registry.json?v=1" {
			t.Fatalf("expected github token param stripped from reqU, got %q", reqU)
		}
		if sanU != "https://raw.githubusercontent.com/org/repo/dist/registry.json?v=1" {
			t.Fatalf("expected token param stripped from sanU, got %q", sanU)
		}
		if auth != "Bearer ghp_999" {
			t.Fatalf("auth=%q, want Bearer ghp_999", auth)
		}
	})
}

func TestInstallerURLWithEmbeddedTokenAuth(t *testing.T) {
	ctx := context.Background()
	binPath := buildTestSourcePluginBinary(t, "tokdemo", "1.2.3")
	bin, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatalf("read test plugin: %v", err)
	}
	tgz := makeTarGzBytes(t, "hexgate-source-tokdemo", bin)
	sum := sha256Hex(tgz)
	const wantSecret = "ghp_embed_token_test_123"

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+wantSecret {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/registry.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(PluginRegistryIndex{
				Schema: PluginRegistrySchemaV1,
				Name:   "Auth Test Registry",
				Plugins: []PluginRegistryEntry{
					{
						ID:          "tokdemo",
						Category:    "source",
						DisplayName: "Token Demo",
						Version:     "1.2.3",
						ManifestURL: "./tokdemo/manifest.json",
					},
				},
			})
		case "/tokdemo/manifest.json":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(PluginPackageManifest{
				Schema:      PluginPackageSchemaV1,
				ID:          "tokdemo",
				Category:    "source",
				DisplayName: "Token Demo",
				Version:     "1.2.3",
				Artifacts: map[string]PackageArtifactSpec{
					HostPlatformKey(): {
						URL:    "./hexgate-source-tokdemo.tar.gz",
						SHA256: sum,
						Size:   int64(len(tgz)),
					},
				},
			})
		case "/tokdemo/hexgate-source-tokdemo.tar.gz":
			w.Header().Set("Content-Type", "application/gzip")
			_, _ = w.Write(tgz)
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()

	root := t.TempDir()
	installRoot := filepath.Join(root, "data", "plugins")
	runDir, err := os.MkdirTemp("/tmp", "hg-tok-*")
	if err != nil {
		t.Fatalf("mkdir runDir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	mgr := NewManager(Options{
		PluginDirs:  []string{filepath.Join(installRoot, "sources")},
		InstallRoot: installRoot,
		RunDir:      runDir,
		StateDir:    filepath.Join(installRoot, "state"),
		SocketsFile: filepath.Join(runDir, "sockets.json"),
	})
	defer mgr.StopAll()

	// 1. Userinfo embedded token: http://<token>@127.0.0.1:port/registry.json
	userinfoURL := strings.Replace(ts.URL, "http://", "http://"+wantSecret+"@", 1) + "/registry.json"
	inspected, err := mgr.InspectURL(ctx, InstallOptions{URL: userinfoURL})
	if err != nil {
		t.Fatalf("InspectURL with userinfo token failed: %v", err)
	}
	if strings.Contains(inspected.URL, wantSecret) {
		t.Fatalf("secret leaked in InspectURLResult.URL: %q", inspected.URL)
	}
	res, err := mgr.InstallFromURL(ctx, InstallOptions{URL: userinfoURL, PluginID: "tokdemo"})
	if err != nil {
		t.Fatalf("InstallFromURL with userinfo token failed: %v", err)
	}
	if res.Package.InstallMeta == nil || strings.Contains(res.Package.InstallMeta.SourceURL, wantSecret) {
		t.Fatalf("secret leaked in installed meta SourceURL: %+v", res.Package.InstallMeta)
	}

	// 2. Query embedded token: http://127.0.0.1:port/registry.json?token=<token>
	queryURL := ts.URL + "/registry.json?token=" + wantSecret
	res2, err := mgr.InstallFromURL(ctx, InstallOptions{
		URL:            queryURL,
		PluginID:       "tokdemo",
		AllowOverwrite: true,
	})
	if err != nil {
		t.Fatalf("InstallFromURL with query token failed: %v", err)
	}
	if res2.Package.InstallMeta == nil || strings.Contains(res2.Package.InstallMeta.SourceURL, wantSecret) {
		t.Fatalf("secret leaked in query-token installed meta: %+v", res2.Package.InstallMeta)
	}
}
