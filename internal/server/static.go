package server

import (
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
)

func registerFrontendRoutes(r *gin.Engine) {
	r.GET("/assets/*filepath", func(c *gin.Context) {
		filePath, ok := frontendFilePath("./frontend/dist/assets", c.Param("filepath"))
		if !ok {
			c.Status(http.StatusNotFound)
			return
		}
		serveFrontendFile(c, filePath, "public, max-age=31536000, immutable")
	})
	r.GET("/icons.png", func(c *gin.Context) {
		serveFrontendFile(c, "./frontend/dist/icons.png", "public, max-age=86400")
	})
	r.GET("/notification-default.png", func(c *gin.Context) {
		serveFrontendFile(c, "./frontend/dist/notification-default.png", "public, max-age=86400")
	})
	r.GET("/logo.png", func(c *gin.Context) {
		serveFrontendFile(c, "./frontend/dist/logo.png", "public, max-age=86400")
	})
	r.GET("/avater.jpg", func(c *gin.Context) {
		serveFrontendFile(c, "./frontend/dist/avater.jpg", "public, max-age=86400")
	})
	r.GET("/", func(c *gin.Context) {
		serveFrontendIndex(c)
	})
	r.NoRoute(func(c *gin.Context) {
		if !strings.HasPrefix(c.Request.URL.Path, "/api") {
			filePath, ok := frontendFilePath("./frontend/dist", c.Request.URL.Path)
			if ok {
				serveFrontendFile(c, filePath, frontendCacheControl(filePath))
				return
			}
			serveFrontendIndex(c)
		}
	})
}

func frontendCacheControl(filePath string) string {
	if filepath.Base(filePath) == "index.html" {
		return "no-store"
	}
	assetsRoot, _ := filepath.Abs("./frontend/dist/assets")
	absPath, _ := filepath.Abs(filePath)
	if strings.HasPrefix(absPath, assetsRoot+string(os.PathSeparator)) {
		return "public, max-age=31536000, immutable"
	}
	return "public, max-age=86400"
}

func frontendFilePath(root string, requestPath string) (string, bool) {
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	requestPath, err = url.PathUnescape(requestPath)
	if err != nil {
		return "", false
	}
	if hasParentDirSegment(requestPath) {
		return "", false
	}
	cleanPath := strings.TrimPrefix(filepath.Clean(string(os.PathSeparator)+requestPath), string(os.PathSeparator))
	filePath := filepath.Join(rootAbs, cleanPath)
	rel, err := filepath.Rel(rootAbs, filePath)
	if err != nil || rel == "." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) || rel == ".." {
		return "", false
	}
	info, err := os.Stat(filePath)
	if err != nil || info.IsDir() {
		return "", false
	}
	return filePath, true
}

func hasParentDirSegment(path string) bool {
	return strings.Contains(path, "/../") ||
		strings.HasPrefix(path, "../") ||
		strings.HasSuffix(path, "/..") ||
		path == ".." ||
		strings.Contains(path, "\\..\\") ||
		strings.HasPrefix(path, "..\\") ||
		strings.HasSuffix(path, "\\..")
}

func serveFrontendFile(c *gin.Context, filePath string, cacheControl string) {
	c.Header("Cache-Control", cacheControl)
	c.File(filePath)
}

func serveFrontendIndex(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.File("./frontend/dist/index.html")
}

func serveUploadedAvatar(c *gin.Context) {
	filename := strings.TrimSpace(c.Param("filename"))
	if filename == "" || filename == "." || strings.Contains(filename, "..") || strings.Contains(filename, "/") || strings.Contains(filename, "\\") {
		c.Status(http.StatusNotFound)
		return
	}
	avatarDir := filepath.Join(filepath.Dir(configPath), "avatars")
	filePath := filepath.Join(avatarDir, filename)
	info, err := os.Stat(filePath)
	if err != nil || info.IsDir() {
		c.Status(http.StatusNotFound)
		return
	}
	c.Header("Cache-Control", "public, max-age=86400")
	c.File(filePath)
}
