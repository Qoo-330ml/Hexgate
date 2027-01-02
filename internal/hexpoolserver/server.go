package hexpoolserver

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	neturl "net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/net/websocket"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/Qoo-330ml/Hexgate/pkg/hexpoolproto"
)

const (
	DefaultNodeCheckInterval    = 30 * time.Minute
	DefaultNodeProbeTimeout     = 8 * time.Second
	DefaultMinUploadedResources = 1
)

type Options struct {
	DBPath                  string
	AdminToken              string
	AdminUsername           string
	AdminPassword           string
	ResetAdminPassword      bool
	LoginMaxFailures        int
	LoginWindow             time.Duration
	ApplyMaxRequests        int
	ApplyWindow             time.Duration
	PerHolderTimeout        time.Duration
	TotalChallengeTime      time.Duration
	ChallengeCooldown       time.Duration
	NodeCheckInterval       time.Duration
	NodeProbeTimeout        time.Duration
	MinUploadedResources    int // 0 defaults to DefaultMinUploadedResources (1); < 0 disables the requirement
	WebhookHTTPClient       *http.Client
	AllowPrivateCallbacks   bool
	TMDBAPIKey              string
	TMDBAPIBase             string
	TMDBImageBase           string
	TMDBProxy               string
	TMDBHTTPClient          *http.Client
	TMDBFetchDelay          time.Duration
	FFProbePublicStats      bool
	FFProbeAllowPendingRead bool
	FFProbeLookupRPS        float64
	FFProbeLookupBurst      int
	FFProbeBatchLookupRPS   float64
	FFProbeBatchLookupBurst int
	FFProbeSubmitRPS        float64
	FFProbeSubmitBurst      int
	FFProbeSubmitDailyLimit int // 0 defaults to 20000; < 0 disables
}

// NodeCheckResult summarizes one gateway online detection sweep.
type NodeCheckResult struct {
	Checked      int       `json:"checked"`
	Online       int       `json:"online"`
	Disconnected int       `json:"disconnected"`
	CheckedAt    time.Time `json:"checked_at"`
}

// Server is the standalone lightweight HexPool gateway service.
// It stores zero 115 Cookies, zero PickCodes, and never touches 115 CDN URLs.
type Server struct {
	db                     *gorm.DB
	hub                    *wsHub
	adminToken             string
	generatedAdminPassword string
	loginLimiter           *loginRateLimiter
	applyLimiter           *loginRateLimiter
	perHolderTimeout       time.Duration
	totalChallengeTime     time.Duration
	challengeCooldown      time.Duration
	nodeCheckInterval      time.Duration
	nodeProbeTimeout       time.Duration
	minUploadedResources   int
	webhookClient          *http.Client
	allowPrivateCallbacks  bool

	cooldownMu sync.Mutex
	cooldowns  map[string]time.Time

	inFlightMu   sync.Mutex
	inFlightReqs map[string]struct{}

	nodeLoadMu        sync.Mutex
	nodeInFlight      map[string]int
	nodeLastDispatch  map[string]time.Time
	nodeRecentAssists map[string][]time.Time

	nodeSeenMu        sync.Mutex
	nodeLastDBPersist map[string]time.Time

	checkRunMu      sync.Mutex
	checkMetaMu     sync.RWMutex
	lastNodeCheckAt time.Time

	tmdbDefaultCfg   tmdbConfig
	tmdbCfgMu        sync.RWMutex
	tmdbCfg          tmdbConfig
	tmdbCustomClient *http.Client
	tmdbFetchDelay   time.Duration
	tmdbQueue        chan tmdbKey
	tmdbInFlightMu   sync.Mutex
	tmdbInFlight     map[tmdbKey]struct{}

	tmdbResolverWakeCh    chan struct{}
	tmdbResolverMu        sync.Mutex
	tmdbResolverRunning   bool
	tmdbResolverInherited atomic.Int64
	tmdbResolverResolved  atomic.Int64
	tmdbResolverDelay     time.Duration

	ffprobePublicStats        bool
	ffprobeAllowPendingRead   bool
	ffprobeBloom              *sha1BloomFilter
	ffprobeStats              ffprobeStatsCache
	ffprobeLookupLimiter      *nodeTokenBucketLimiter
	ffprobeBatchLookupLimiter *nodeTokenBucketLimiter
	ffprobeSubmitLimiter      *nodeTokenBucketLimiter
	ffprobeDailyQuota         *nodeDailyQuota

	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	engine *gin.Engine
}

func NewServer(opts Options) (*Server, error) {
	db, err := openGatewayDB(opts.DBPath)
	if err != nil {
		return nil, err
	}
	perHolder := opts.PerHolderTimeout
	if perHolder <= 0 {
		perHolder = 12 * time.Second
	}
	totalTime := opts.TotalChallengeTime
	if totalTime <= 0 {
		totalTime = 35 * time.Second
	}
	cooldown := opts.ChallengeCooldown
	if cooldown < 0 {
		cooldown = 0
	} else if cooldown == 0 {
		cooldown = 3 * time.Second
	}
	checkInterval := opts.NodeCheckInterval
	if checkInterval < 0 {
		checkInterval = 0
	} else if checkInterval == 0 {
		checkInterval = DefaultNodeCheckInterval
	}
	probeTimeout := opts.NodeProbeTimeout
	if probeTimeout <= 0 {
		probeTimeout = DefaultNodeProbeTimeout
	}
	minUploadedResources := opts.MinUploadedResources
	if minUploadedResources < 0 {
		minUploadedResources = 0
	} else if minUploadedResources == 0 {
		minUploadedResources = DefaultMinUploadedResources
	}
	cli := opts.WebhookHTTPClient
	if cli == nil {
		cli = newWebhookHTTPClient(perHolder, opts.AllowPrivateCallbacks)
	}

	applyMax := opts.ApplyMaxRequests
	if applyMax <= 0 {
		applyMax = defaultApplyMaxRequests
	}
	applyWindow := opts.ApplyWindow
	if applyWindow <= 0 {
		applyWindow = defaultApplyWindow
	}
	tmdbDelay := opts.TMDBFetchDelay
	if tmdbDelay == 0 && opts.TMDBHTTPClient == nil {
		tmdbDelay = defaultTMDBFetchDelay
	}
	if tmdbDelay < 0 {
		tmdbDelay = 0
	}
	resolverDelay := opts.TMDBFetchDelay
	if resolverDelay == 0 && opts.TMDBHTTPClient == nil {
		resolverDelay = defaultTMDBResolverDelay
	}
	if resolverDelay < 0 {
		resolverDelay = 0
	}

	s := &Server{
		db:                    db,
		hub:                   newWSHub(),
		adminToken:            strings.TrimSpace(opts.AdminToken),
		loginLimiter:          newLoginRateLimiter(opts.LoginMaxFailures, opts.LoginWindow),
		applyLimiter:          newLoginRateLimiter(applyMax, applyWindow),
		perHolderTimeout:      perHolder,
		totalChallengeTime:    totalTime,
		challengeCooldown:     cooldown,
		nodeCheckInterval:     checkInterval,
		nodeProbeTimeout:      probeTimeout,
		minUploadedResources:  minUploadedResources,
		webhookClient:         cli,
		allowPrivateCallbacks: opts.AllowPrivateCallbacks,
		cooldowns:             make(map[string]time.Time),
		inFlightReqs:          make(map[string]struct{}),
		nodeInFlight:          make(map[string]int),
		nodeLastDispatch:      make(map[string]time.Time),
		nodeRecentAssists:     make(map[string][]time.Time),
		nodeLastDBPersist:     make(map[string]time.Time),
		tmdbDefaultCfg: tmdbConfig{
			APIKey:    strings.TrimSpace(opts.TMDBAPIKey),
			APIBase:   normalizeTMDBAPIBase(opts.TMDBAPIBase),
			ImageBase: normalizeTMDBImageBase(opts.TMDBImageBase),
			Proxy:     strings.TrimSpace(opts.TMDBProxy),
		},
		tmdbCustomClient:   opts.TMDBHTTPClient,
		tmdbFetchDelay:     tmdbDelay,
		tmdbQueue:          make(chan tmdbKey, tmdbSyncQueueBufferSize),
		tmdbInFlight:       make(map[tmdbKey]struct{}),
		tmdbResolverWakeCh: make(chan struct{}, 1),
		tmdbResolverDelay:  resolverDelay,
	}
	if err := s.loadTMDBConfigFromDB(); err != nil {
		_ = s.Close()
		return nil, err
	}
	if err := s.initFFProbeCache(opts); err != nil {
		_ = s.Close()
		return nil, err
	}
	genPass, err := s.ensureAdminAccount(opts.AdminUsername, opts.AdminPassword, opts.ResetAdminPassword)
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	s.generatedAdminPassword = genPass
	s.engine = s.buildRouter()
	bgCtx, bgCancel := context.WithCancel(context.Background())
	s.bgCancel = bgCancel
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		s.runTMDBWorker(bgCtx)
	}()
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		s.runTMDBResolverWorker(bgCtx)
	}()
	if s.nodeCheckInterval > 0 {
		s.bgWG.Add(1)
		go func() {
			defer s.bgWG.Done()
			s.runNodeCheckLoop(bgCtx)
		}()
	}
	return s, nil
}

func (s *Server) Handler() http.Handler {
	return s.engine
}

func (s *Server) Close() error {
	if s.bgCancel != nil {
		s.bgCancel()
		s.bgWG.Wait()
		s.bgCancel = nil
	}
	if s.db == nil {
		return nil
	}
	if s.hub != nil {
		for nodeID, seenAt := range s.hub.onlineSnapshots() {
			if !seenAt.IsZero() {
				s.persistNodeLastSeen(nodeID, seenAt, true)
			}
		}
	}
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

func (s *Server) buildRouter() *gin.Engine {
	gin.SetMode(gin.ReleaseMode)
	r := gin.New()
	r.Use(gin.Recovery())

	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{"ok": true})
	})
	// Root "/" intentionally returns 404 to keep the admin entry hidden on public domains.
	r.GET("/admin", s.serveAdminUI)

	v1 := r.Group("/hexpool/v1")
	{
		// Public onboarding endpoints (approval-gated or invite-code)
		v1.POST("/nodes/apply", s.handleNodeApply)
		v1.POST("/nodes/apply-status", s.handleNodeApplyStatus)
		v1.POST("/nodes/register", s.handleNodeRegister)

		// Approved node endpoints
		authed := v1.Group("")
		authed.Use(s.nodeAuthMiddleware())
		authed.GET("/ws", s.handleNodeWS)
		authed.POST("/resources/batch-upsert", s.handleBatchUpsert)
		authed.POST("/resources/batch-delete", s.handleBatchDelete)
		authed.GET("/resources", s.handleListResources)
		authed.POST("/challenge", s.handleChallenge)
		authed.POST("/ffprobe/submit", s.handleFFProbeSubmit)

		// Shared FFprobe cache read/stats endpoints (decoupled from resources/challenge quotas)
		v1.GET("/ffprobe/stats", s.ffprobeStatsAuthMiddleware(), s.handleFFProbeStats)
		ffprobeRead := v1.Group("/ffprobe")
		ffprobeRead.Use(s.ffprobeReadAuthMiddleware())
		ffprobeRead.GET("/lookup", s.handleFFProbeLookup)
		ffprobeRead.POST("/batch-lookup", s.handleFFProbeBatchLookup)
	}

	r.POST("/hexpool/admin/api/login", s.handleAdminLogin)
	r.POST("/hexpool/admin/api/logout", s.handleAdminLogout)

	admin := r.Group("/hexpool/admin/api")
	admin.Use(s.adminAuthMiddleware())
	{
		admin.GET("/me", s.handleAdminMe)
		admin.POST("/password", s.handleAdminChangePassword)
		admin.GET("/overview", s.handleAdminOverview)
		admin.GET("/nodes", s.handleAdminListNodes)
		admin.POST("/nodes/check", s.handleAdminCheckNodes)
		admin.GET("/nodes/:node_id/detail", s.handleAdminNodeDetail)
		admin.POST("/nodes/:node_id/approve", s.handleAdminApproveNode)
		admin.POST("/nodes/:node_id/reject", s.handleAdminRejectNode)
		admin.POST("/nodes/:node_id/revoke", s.handleAdminRevokeNode)
		admin.POST("/nodes/:node_id/enable", s.handleAdminEnableNode)
		admin.DELETE("/nodes/:node_id", s.handleAdminDeleteNode)
		admin.GET("/invites", s.handleAdminListInvites)
		admin.POST("/invites", s.handleAdminCreateInvite)
		admin.DELETE("/invites/:code", s.handleAdminRevokeInvite)
		admin.GET("/resources", s.handleListResources)
		admin.GET("/media-wall", s.handleAdminMediaWall)
		admin.GET("/media-wall/:media_type/:tmdb_id", s.handleAdminMediaWallDetail)
		admin.GET("/settings/tmdb", s.handleAdminGetTMDBSettings)
		admin.PUT("/settings/tmdb", s.handleAdminUpdateTMDBSettings)
		admin.POST("/settings/tmdb/test", s.handleAdminTestTMDBSettings)
		admin.POST("/tmdb/sync", s.handleAdminSyncTMDB)
		admin.POST("/tmdb/resolve-unmatched", s.handleAdminResolveUnmatchedTMDB)
		admin.GET("/audits", s.handleAdminListAudits)
	}

	return r
}

func (s *Server) serveAdminUI(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("X-Frame-Options", "DENY")
	c.Header("X-Content-Type-Options", "nosniff")
	if _, _, ok := s.authenticateAdminRequest(c); !ok {
		c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(adminLoginHTML))
		return
	}
	c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(adminConsoleHTML))
}

// ---- Auth Helpers ----

func randomHexToken(nBytes int) string {
	buf := make([]byte, nBytes)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func hashSecret(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func extractBearerToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if strings.HasPrefix(strings.ToLower(auth), "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	return ""
}

func (s *Server) adminAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		user, mode, ok := s.authenticateAdminRequest(c)
		if !ok {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "admin authentication required"})
			return
		}
		c.Set("hexpool_admin_user", user)
		c.Set("hexpool_admin_mode", mode)
		c.Next()
	}
}

func (s *Server) nodeAuthMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		token := extractBearerToken(c.Request)
		if token == "" {
			token = strings.TrimSpace(c.Query("token"))
		}
		if token == "" {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing node token"})
			return
		}
		var node GatewayNode
		if err := s.db.Where("node_token_hash = ?", hashSecret(token)).First(&node).Error; err != nil {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "invalid node token"})
			return
		}
		if node.Status != hexpoolproto.NodeStatusApproved {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{"error": "node is not approved: " + node.Status})
			return
		}
		if c.FullPath() != "/hexpool/v1/ws" {
			s.persistNodeLastSeen(node.NodeID, time.Now().UTC(), node.LastSeenAt == nil)
		}
		c.Set("hexpool_node", &node)
		c.Next()
	}
}

func currentNode(c *gin.Context) *GatewayNode {
	v, ok := c.Get("hexpool_node")
	if !ok {
		return nil
	}
	n, _ := v.(*GatewayNode)
	return n
}

// ---- Node Onboarding Handlers ----

var errNodeNameConflict = errors.New("node name already in use")

func normalizeNodeNameKey(name string) string {
	fields := strings.Fields(strings.TrimSpace(name))
	return strings.ToLower(strings.Join(fields, " "))
}

func extractClientIP(c *gin.Context) string {
	for _, hdr := range []string{"CF-Connecting-IP", "X-Real-IP", "X-Forwarded-For"} {
		val := strings.TrimSpace(c.GetHeader(hdr))
		if val == "" {
			continue
		}
		if hdr == "X-Forwarded-For" {
			if idx := strings.IndexByte(val, ','); idx >= 0 {
				val = strings.TrimSpace(val[:idx])
			}
		}
		if val != "" {
			return val
		}
	}
	if ip := strings.TrimSpace(c.ClientIP()); ip != "" {
		return ip
	}
	return "unknown"
}

func findActiveNodeNameConflict(tx *gorm.DB, name string, excludeNodeID string) (*GatewayNode, error) {
	key := normalizeNodeNameKey(name)
	if key == "" {
		return nil, nil
	}
	var existing []GatewayNode
	q := tx.Select("node_id", "node_name", "status").
		Where("status IN ?", []string{hexpoolproto.NodeStatusApproved, hexpoolproto.NodeStatusPending})
	if excludeNodeID != "" {
		q = q.Where("node_id <> ?", excludeNodeID)
	}
	if err := q.Find(&existing).Error; err != nil {
		return nil, err
	}
	for i := range existing {
		if normalizeNodeNameKey(existing[i].NodeName) == key {
			return &existing[i], nil
		}
	}
	return nil, nil
}

func conflictNodeNameMessage(name string, existing *GatewayNode) string {
	if existing != nil && existing.Status == hexpoolproto.NodeStatusPending {
		return fmt.Sprintf("节点名称「%s」已有待审批申请，请勿重复提交或更换节点名称", name)
	}
	return fmt.Sprintf("节点名称「%s」已被现有节点使用，请更换其他节点名称后再试", name)
}

func (s *Server) handleNodeApply(c *gin.Context) {
	clientIP := extractClientIP(c)
	if allowed, retryAfter := s.applyLimiter.allow(clientIP); !allowed {
		secs := int(retryAfter.Seconds())
		if secs < 1 {
			secs = 1
		}
		c.Header("Retry-After", fmt.Sprintf("%d", secs))
		c.JSON(http.StatusTooManyRequests, gin.H{
			"error": fmt.Sprintf("提交接入申请过于频繁，请 %d 秒后重试", secs),
		})
		return
	}

	var req hexpoolproto.ApplyNodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	name := strings.TrimSpace(req.NodeName)
	if name == "" {
		name = "Hexgate-" + randomHexToken(3)
	}
	if conflict, err := findActiveNodeNameConflict(s.db, name, ""); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	} else if conflict != nil {
		s.applyLimiter.recordFailure(clientIP)
		log.Printf("[HexPool] 拒绝重名接入申请: name=%q ip=%s conflict_node=%s(%s)", name, clientIP, conflict.NodeID, conflict.Status)
		c.JSON(http.StatusConflict, gin.H{"error": conflictNodeNameMessage(name, conflict)})
		return
	}

	nodeID := "node_" + randomHexToken(8)
	applySecret := "apply_" + randomHexToken(16)
	cbURL := strings.TrimSpace(req.CallbackURL)
	if cbURL != "" {
		if err := validateCallbackURL(cbURL, s.allowPrivateCallbacks); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid callback_url: " + err.Error()})
			return
		}
	}
	node := &GatewayNode{
		NodeID:          nodeID,
		NodeName:        name,
		Status:          hexpoolproto.NodeStatusPending,
		Note:            strings.TrimSpace(req.Note),
		ApplyIP:         clientIP,
		ApplySecretHash: hashSecret(applySecret),
		CallbackURL:     cbURL,
		CallbackSecret:  strings.TrimSpace(req.CallbackSecret),
	}
	if err := s.db.Create(node).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	s.applyLimiter.recordFailure(clientIP)
	log.Printf("[HexPool] 收到节点接入申请: node_id=%s name=%q ip=%s note=%q", nodeID, name, clientIP, node.Note)
	c.JSON(http.StatusOK, hexpoolproto.ApplyNodeResponse{
		NodeID:      nodeID,
		Status:      node.Status,
		ApplySecret: applySecret,
		Message:     "接入申请已提交，等待网关管理员审批",
	})
}

func (s *Server) handleNodeApplyStatus(c *gin.Context) {
	var req hexpoolproto.ApplyStatusRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	var node GatewayNode
	if err := s.db.Where("node_id = ?", strings.TrimSpace(req.NodeID)).First(&node).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	if node.ApplySecretHash == "" || subtle.ConstantTimeCompare([]byte(node.ApplySecretHash), []byte(hashSecret(strings.TrimSpace(req.ApplySecret)))) != 1 {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "invalid apply secret"})
		return
	}
	resp := hexpoolproto.ApplyStatusResponse{
		NodeID: node.NodeID,
		Status: node.Status,
	}
	if node.Status == hexpoolproto.NodeStatusApproved && node.ClaimableNodeToken != "" {
		resp.NodeToken = node.ClaimableNodeToken
		resp.Message = "审批已通过，已签发一次性节点凭证"
		// Clear one-time claimable token so subsequent polls cannot re-read plaintext credentials.
		_ = s.db.Model(&GatewayNode{}).Where("id = ?", node.ID).Update("claimable_node_token", "").Error
	} else if node.Status == hexpoolproto.NodeStatusApproved {
		resp.Message = "审批已通过，节点凭证此前已被领取"
	}
	c.JSON(http.StatusOK, resp)
}

func (s *Server) handleNodeRegister(c *gin.Context) {
	var req hexpoolproto.RegisterNodeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	codeStr := strings.TrimSpace(req.InviteCode)
	if codeStr == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invite_code is required"})
		return
	}
	name := strings.TrimSpace(req.NodeName)
	if name == "" {
		name = "Hexgate-" + randomHexToken(3)
	}

	cbURL := strings.TrimSpace(req.CallbackURL)
	if cbURL != "" {
		if err := validateCallbackURL(cbURL, s.allowPrivateCallbacks); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid callback_url: " + err.Error()})
			return
		}
	}

	clientIP := extractClientIP(c)

	var resp hexpoolproto.RegisterNodeResponse
	var conflictMsg string
	err := s.db.Transaction(func(tx *gorm.DB) error {
		var inv GatewayInviteCode
		if err := tx.Where("code = ?", codeStr).First(&inv).Error; err != nil {
			return fmt.Errorf("invalid invite code")
		}
		if inv.Revoked {
			return fmt.Errorf("invite code revoked")
		}
		if inv.ExpiresAt != nil && time.Now().After(*inv.ExpiresAt) {
			return fmt.Errorf("invite code expired")
		}
		if inv.MaxUses > 0 && inv.UsedCount >= inv.MaxUses {
			return fmt.Errorf("invite code usage limit reached")
		}
		if conflict, cerr := findActiveNodeNameConflict(tx, name, ""); cerr != nil {
			return cerr
		} else if conflict != nil {
			conflictMsg = conflictNodeNameMessage(name, conflict)
			return errNodeNameConflict
		}

		nodeID := "node_" + randomHexToken(8)
		nodeToken := "hpt_" + randomHexToken(24)
		node := &GatewayNode{
			NodeID:         nodeID,
			NodeName:       name,
			Status:         hexpoolproto.NodeStatusApproved,
			ApplyIP:        clientIP,
			NodeTokenHash:  hashSecret(nodeToken),
			CallbackURL:    cbURL,
			CallbackSecret: strings.TrimSpace(req.CallbackSecret),
			InvitedByCode:  inv.Code,
		}
		if err := tx.Create(node).Error; err != nil {
			return err
		}
		if err := tx.Model(&GatewayInviteCode{}).Where("id = ?", inv.ID).Update("used_count", inv.UsedCount+1).Error; err != nil {
			return err
		}
		resp = hexpoolproto.RegisterNodeResponse{
			NodeID:    nodeID,
			NodeToken: nodeToken,
			Status:    node.Status,
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, errNodeNameConflict) {
			c.JSON(http.StatusConflict, gin.H{"error": conflictMsg})
			return
		}
		c.JSON(http.StatusForbidden, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, resp)
}

// ---- WebSocket Reverse Tunnel ----

func (s *Server) handleNodeWS(c *gin.Context) {
	node := currentNode(c)
	if node == nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	wsServer := websocket.Server{
		Handshake: func(_ *websocket.Config, _ *http.Request) error {
			return nil
		},
		Handler: func(conn *websocket.Conn) {
			client := s.hub.register(node.NodeID, conn)
			s.persistNodeLastSeen(node.NodeID, time.Now().UTC(), true)
			defer func() {
				lastSeen := s.hub.unregister(node.NodeID, client)
				if !lastSeen.IsZero() {
					s.persistNodeLastSeen(node.NodeID, lastSeen, true)
				}
				_ = conn.Close()
			}()

			const wsReadIdleTimeout = 90 * time.Second
			for {
				_ = conn.SetReadDeadline(time.Now().Add(wsReadIdleTimeout))
				var msg hexpoolproto.WSMessage
				if err := websocket.JSON.Receive(conn, &msg); err != nil {
					return
				}
				switch msg.Type {
				case hexpoolproto.WSTypePing:
					s.hub.touch(client, time.Now().UTC())
					_ = client.sendJSON(hexpoolproto.WSMessage{
						Type: hexpoolproto.WSTypePong,
						TS:   time.Now().Unix(),
					})
				case hexpoolproto.WSTypePong:
					s.hub.notifyPong(client, time.Now().UTC())
				case hexpoolproto.WSTypeChallengeResp:
					s.hub.touch(client, time.Now().UTC())
					s.hub.resolveChallenge(node.NodeID, msg)
				}
			}
		},
	}
	wsServer.ServeHTTP(c.Writer, c.Request)
}

// ---- Resource Index Handlers ----

func (s *Server) handleBatchUpsert(c *gin.Context) {
	node := currentNode(c)
	var req hexpoolproto.BatchUpsertRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	if len(req.Items) > hexpoolproto.MaxBatchSize {
		c.JSON(http.StatusBadRequest, gin.H{"error": fmt.Sprintf("batch size exceeds %d", hexpoolproto.MaxBatchSize)})
		return
	}

	now := time.Now().UTC()
	upserted := 0
	skipped := 0
	hasUnmatchedWithTitle := false
	var newTMDBKeys []tmdbKey
	for _, item := range req.Items {
		sha1Norm, err := hexpoolproto.ValidateSHA1(item.SHA1)
		if err != nil || item.FileSize <= 0 || strings.TrimSpace(item.FileName) == "" {
			skipped++
			continue
		}

		res := GatewayResource{
			SHA1:       sha1Norm,
			FileSize:   item.FileSize,
			FileName:   strings.TrimSpace(item.FileName),
			MediaType:  strings.ToLower(strings.TrimSpace(item.MediaType)),
			TMDBID:     item.TMDBID,
			TMDBTitle:  strings.TrimSpace(item.TMDBTitle),
			TMDBYear:   item.TMDBYear,
			Season:     item.Season,
			Episode:    item.Episode,
			Quality:    strings.TrimSpace(item.Quality),
			Source:     strings.TrimSpace(item.Source),
			VideoCodec: strings.TrimSpace(item.VideoCodec),
			UpdatedAt:  now,
		}

		// Preserve existing TMDB metadata if incoming record has blanks.
		var existing GatewayResource
		existingFound := s.db.Where("sha1 = ?", sha1Norm).First(&existing).Error == nil
		if existingFound {
			if res.MediaType == "" {
				res.MediaType = existing.MediaType
			}
			if res.TMDBID == 0 {
				res.TMDBID = existing.TMDBID
			}
			if res.TMDBTitle == "" {
				res.TMDBTitle = existing.TMDBTitle
			}
			if res.TMDBYear == 0 {
				res.TMDBYear = existing.TMDBYear
			}
			if res.Season == 0 {
				res.Season = existing.Season
			}
			if res.Episode == 0 {
				res.Episode = existing.Episode
			}
			if res.Quality == "" {
				res.Quality = existing.Quality
			}
			if res.Source == "" {
				res.Source = existing.Source
			}
			if res.VideoCodec == "" {
				res.VideoCodec = existing.VideoCodec
			}
		}

		// Instant local inheritance for unmatched items sharing title+year with already-known titles.
		if res.TMDBID <= 0 && res.TMDBTitle != "" {
			normType := normalizeMediaType(res.MediaType, res.Season, res.Episode)
			if inherited := s.lookupInheritedTMDBIDForUpsert(normType, res.TMDBTitle, res.TMDBYear); inherited > 0 {
				res.TMDBID = inherited
			}
		}

		if existingFound {
			res.ID = existing.ID
			res.CreatedAt = existing.CreatedAt
			if err := s.db.Save(&res).Error; err != nil {
				skipped++
				continue
			}
		} else {
			if err := s.db.Create(&res).Error; err != nil {
				// Handle concurrent upsert race on unique sha1: re-check existing row and still record holder.
				var raced GatewayResource
				if findErr := s.db.Where("sha1 = ?", sha1Norm).First(&raced).Error; findErr != nil {
					skipped++
					continue
				}
			}
		}

		holder := GatewayResourceHolder{
			SHA1:       sha1Norm,
			NodeID:     node.NodeID,
			UploadedAt: now,
			UpdatedAt:  now,
		}
		_ = s.db.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "sha1"}, {Name: "node_id"}},
			DoUpdates: clause.AssignmentColumns([]string{"updated_at"}),
		}).Create(&holder).Error
		if res.TMDBID > 0 {
			newTMDBKeys = append(newTMDBKeys, tmdbKey{
				MediaType: normalizeMediaType(res.MediaType, res.Season, res.Episode),
				TMDBID:    res.TMDBID,
			})
		} else if res.TMDBTitle != "" {
			hasUnmatchedWithTitle = true
		}
		upserted++
	}
	if len(newTMDBKeys) > 0 && s.isTMDBConfigured() {
		s.enqueueTMDBFetch(newTMDBKeys, false)
	}
	if hasUnmatchedWithTitle && s.isTMDBConfigured() {
		s.triggerTMDBResolver(false)
	}

	c.JSON(http.StatusOK, hexpoolproto.BatchUpsertResponse{
		Upserted: upserted,
		Skipped:  skipped,
	})
}

func (s *Server) handleBatchDelete(c *gin.Context) {
	node := currentNode(c)
	var req hexpoolproto.BatchDeleteRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return
	}
	if len(req.SHA1s) == 0 {
		c.JSON(http.StatusOK, hexpoolproto.BatchDeleteResponse{Deleted: 0})
		return
	}
	normalized := make([]string, 0, len(req.SHA1s))
	for _, raw := range req.SHA1s {
		if v, err := hexpoolproto.ValidateSHA1(raw); err == nil {
			normalized = append(normalized, v)
		}
	}
	if len(normalized) == 0 {
		c.JSON(http.StatusOK, hexpoolproto.BatchDeleteResponse{Deleted: 0})
		return
	}
	res := s.db.Where("node_id = ? AND sha1 IN ?", node.NodeID, normalized).Delete(&GatewayResourceHolder{})
	s.pruneOrphanResources(normalized)
	c.JSON(http.StatusOK, hexpoolproto.BatchDeleteResponse{Deleted: int(res.RowsAffected)})
}

// pruneOrphanResources removes GatewayResource rows that have zero remaining holders.
func (s *Server) pruneOrphanResources(sha1s []string) {
	seen := make(map[string]struct{}, len(sha1s))
	for _, sha := range sha1s {
		sha = strings.ToUpper(strings.TrimSpace(sha))
		if sha == "" {
			continue
		}
		if _, dup := seen[sha]; dup {
			continue
		}
		seen[sha] = struct{}{}
		var count int64
		s.db.Model(&GatewayResourceHolder{}).Where("sha1 = ?", sha).Count(&count)
		if count == 0 {
			s.db.Where("sha1 = ?", sha).Delete(&GatewayResource{})
		}
	}
}

func (s *Server) handleListResources(c *gin.Context) {
	q := strings.TrimSpace(c.Query("q"))
	mediaType := strings.ToLower(strings.TrimSpace(c.Query("media_type")))
	tmdbID, _ := strconv.Atoi(strings.TrimSpace(c.Query("tmdb_id")))
	onlineOnly := strings.EqualFold(strings.TrimSpace(c.Query("online_only")), "true") || strings.TrimSpace(c.Query("online_only")) == "1"
	unmatchedOnly := strings.EqualFold(strings.TrimSpace(c.Query("unmatched_only")), "true") || strings.TrimSpace(c.Query("unmatched_only")) == "1"
	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	pageSize, _ := strconv.Atoi(c.DefaultQuery("page_size", "20"))
	if page < 1 {
		page = 1
	}
	if pageSize < 1 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}

	onlineMap := s.hub.onlineNodeIDs()
	tx := s.db.Model(&GatewayResource{})
	if q != "" {
		like := "%" + q + "%"
		if qID, err := strconv.Atoi(q); err == nil && qID > 0 && tmdbID == 0 {
			tx = tx.Where("file_name LIKE ? OR tmdb_title LIKE ? OR sha1 LIKE ? OR tmdb_id = ?", like, like, like, qID)
		} else {
			tx = tx.Where("file_name LIKE ? OR tmdb_title LIKE ? OR sha1 LIKE ?", like, like, like)
		}
	}
	if mediaType != "" && mediaType != "all" {
		tx = tx.Where(normalizedMediaTypeSQL("")+" = ?", mediaType)
	}
	if unmatchedOnly {
		tx = tx.Where("tmdb_id <= 0")
	} else if tmdbID > 0 {
		tx = tx.Where("tmdb_id = ?", tmdbID)
	}
	if onlineOnly {
		onlineIDs := make([]string, 0, len(onlineMap))
		for id := range onlineMap {
			onlineIDs = append(onlineIDs, id)
		}
		if len(onlineIDs) == 0 {
			c.JSON(http.StatusOK, hexpoolproto.ResourceListResponse{
				Items:    []hexpoolproto.ResourceItem{},
				Total:    0,
				Page:     page,
				PageSize: pageSize,
			})
			return
		}
		tx = tx.Where("sha1 IN (?)", s.db.Model(&GatewayResourceHolder{}).Select("sha1").Where("node_id IN ?", onlineIDs))
	}

	var total int64
	tx.Count(&total)

	var rows []GatewayResource
	if err := tx.Order("updated_at DESC").Offset((page - 1) * pageSize).Limit(pageSize).Find(&rows).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}

	sha1List := make([]string, 0, len(rows))
	for _, r := range rows {
		sha1List = append(sha1List, r.SHA1)
	}
	holderMap := make(map[string][]string, len(rows))
	if len(sha1List) > 0 {
		var holders []GatewayResourceHolder
		_ = s.db.Where("sha1 IN ?", sha1List).Find(&holders).Error
		for _, h := range holders {
			holderMap[h.SHA1] = append(holderMap[h.SHA1], h.NodeID)
		}
	}

	items := make([]hexpoolproto.ResourceItem, 0, len(rows))
	for _, r := range rows {
		holders := holderMap[r.SHA1]
		onlineCnt := 0
		for _, nid := range holders {
			if onlineMap[nid] {
				onlineCnt++
			}
		}
		items = append(items, hexpoolproto.ResourceItem{
			SHA1:               r.SHA1,
			FileSize:           r.FileSize,
			FileName:           r.FileName,
			MediaType:          r.MediaType,
			TMDBID:             r.TMDBID,
			TMDBTitle:          r.TMDBTitle,
			TMDBYear:           r.TMDBYear,
			Season:             r.Season,
			Episode:            r.Episode,
			Quality:            r.Quality,
			Source:             r.Source,
			VideoCodec:         r.VideoCodec,
			OnlineHoldersCount: onlineCnt,
			TotalHoldersCount:  len(holders),
			UpdatedAt:          r.UpdatedAt.Unix(),
		})
	}

	c.JSON(http.StatusOK, hexpoolproto.ResourceListResponse{
		Items:    items,
		Total:    total,
		Page:     page,
		PageSize: pageSize,
	})
}

// ---- Challenge Scheduling & Relay ----

func (s *Server) checkCooldown(requesterNodeID, sha1 string) bool {
	if s.challengeCooldown <= 0 {
		return true
	}
	key := requesterNodeID + "|" + sha1
	now := time.Now()
	s.cooldownMu.Lock()
	defer s.cooldownMu.Unlock()
	if prev, ok := s.cooldowns[key]; ok && now.Sub(prev) < s.challengeCooldown {
		return false
	}
	s.cooldowns[key] = now
	if len(s.cooldowns) > 4096 {
		cutoff := now.Add(-s.challengeCooldown * 2)
		for k, ts := range s.cooldowns {
			if ts.Before(cutoff) {
				delete(s.cooldowns, k)
			}
		}
	}
	return true
}

func (s *Server) nodeHasMinimumUploads(nodeID string) (bool, error) {
	if s.minUploadedResources <= 0 {
		return true, nil
	}
	var ids []uint
	if err := s.db.Model(&GatewayResourceHolder{}).
		Select("id").
		Where("node_id = ?", nodeID).
		Limit(s.minUploadedResources).
		Pluck("id", &ids).Error; err != nil {
		return false, err
	}
	return len(ids) >= s.minUploadedResources, nil
}

func (s *Server) handleChallenge(c *gin.Context) {
	requester := currentNode(c)
	startTime := time.Now()

	var req hexpoolproto.ChallengeRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		c.JSON(http.StatusBadRequest, hexpoolproto.ChallengeResponse{
			OK:        false,
			ErrorCode: hexpoolproto.ErrCodeInvalidRange,
			ErrorMsg:  "invalid request body",
		})
		return
	}
	reqID := strings.TrimSpace(req.RequestID)
	if reqID == "" {
		reqID = "req_" + randomHexToken(12)
	}
	sha1Norm, err := hexpoolproto.ValidateSHA1(req.SHA1)
	if err != nil {
		c.JSON(http.StatusBadRequest, hexpoolproto.ChallengeResponse{
			RequestID: reqID,
			OK:        false,
			ErrorCode: hexpoolproto.ErrCodeInvalidRange,
			ErrorMsg:  err.Error(),
		})
		return
	}
	if _, _, err := hexpoolproto.ValidateSignCheck(req.SignCheck, 0); err != nil {
		c.JSON(http.StatusBadRequest, hexpoolproto.ChallengeResponse{
			RequestID: reqID,
			OK:        false,
			ErrorCode: hexpoolproto.ErrCodeInvalidRange,
			ErrorMsg:  err.Error(),
		})
		return
	}

	// Single-use request_id check (prevents replay & concurrent duplicate collision).
	if !s.acquireInFlightRequestID(reqID) {
		c.JSON(http.StatusConflict, hexpoolproto.ChallengeResponse{
			RequestID: reqID,
			OK:        false,
			ErrorCode: hexpoolproto.ErrCodeDuplicateRequest,
			ErrorMsg:  "request_id already in flight",
		})
		return
	}
	defer s.releaseInFlightRequestID(reqID)

	var existingAudit int64
	s.db.Model(&GatewayChallengeAudit{}).Where("request_id = ?", reqID).Count(&existingAudit)
	if existingAudit > 0 {
		c.JSON(http.StatusConflict, hexpoolproto.ChallengeResponse{
			RequestID: reqID,
			OK:        false,
			ErrorCode: hexpoolproto.ErrCodeDuplicateRequest,
			ErrorMsg:  "request_id already used",
		})
		return
	}

	var auditRes GatewayResource
	_ = s.db.Select("file_name, tmdb_title").Where("sha1 = ?", sha1Norm).First(&auditRes).Error

	// Require requester node to have contributed shared resources before receiving assistance.
	hasMinUploads, err := s.nodeHasMinimumUploads(requester.NodeID)
	if err != nil {
		c.JSON(http.StatusInternalServerError, hexpoolproto.ChallengeResponse{
			RequestID: reqID,
			OK:        false,
			ErrorCode: hexpoolproto.ErrCodeInternal,
			ErrorMsg:  "failed to verify requester uploaded resources",
		})
		return
	}
	if !hasMinUploads {
		errMsg := "当前节点尚未上传任何共享资源，请先配置 115 STRM 任务并同步资源后再请求协助"
		if s.minUploadedResources > 1 {
			errMsg = fmt.Sprintf("当前节点已上传共享资源不足 %d 个，请先同步更多资源后再请求协助", s.minUploadedResources)
		}
		s.recordAudit(reqID, requester.NodeID, "", sha1Norm, auditRes.FileName, auditRes.TMDBTitle, "failed", hexpoolproto.ErrCodeUploadRequired, time.Since(startTime))
		c.JSON(http.StatusForbidden, hexpoolproto.ChallengeResponse{
			RequestID: reqID,
			OK:        false,
			ErrorCode: hexpoolproto.ErrCodeUploadRequired,
			ErrorMsg:  errMsg,
		})
		return
	}

	// Per-(requester, sha1) anti-probe cooldown.
	if !s.checkCooldown(requester.NodeID, sha1Norm) {
		c.JSON(http.StatusTooManyRequests, hexpoolproto.ChallengeResponse{
			RequestID: reqID,
			OK:        false,
			ErrorCode: hexpoolproto.ErrCodeRateLimited,
			ErrorMsg:  "challenge cooldown active for this file",
		})
		return
	}

	var holders []GatewayResourceHolder
	_ = s.db.Where("sha1 = ? AND node_id <> ?", sha1Norm, requester.NodeID).Find(&holders).Error
	if len(holders) == 0 {
		s.recordAudit(reqID, requester.NodeID, "", sha1Norm, auditRes.FileName, auditRes.TMDBTitle, "failed", hexpoolproto.ErrCodeNoOnlineHolder, time.Since(startTime))
		c.JSON(http.StatusOK, hexpoolproto.ChallengeResponse{
			RequestID: reqID,
			OK:        false,
			ErrorCode: hexpoolproto.ErrCodeNoOnlineHolder,
			ErrorMsg:  "no holders available for sha1",
		})
		return
	}

	holderNodeIDs := make([]string, 0, len(holders))
	for _, h := range holders {
		holderNodeIDs = append(holderNodeIDs, h.NodeID)
	}
	var nodes []GatewayNode
	_ = s.db.Where("node_id IN ? AND status = ?", holderNodeIDs, hexpoolproto.NodeStatusApproved).Find(&nodes).Error
	nodeByID := make(map[string]GatewayNode, len(nodes))
	for _, n := range nodes {
		nodeByID[n.NodeID] = n
	}

	type candidate struct {
		holder        GatewayResourceHolder
		node          GatewayNode
		wsOnline      bool
		hasHook       bool
		inFlight      int
		recentAssists int
		nodeLastAt    time.Time
	}
	nowSnap := time.Now().UTC()
	candidates := make([]candidate, 0, len(holders))
	for _, h := range holders {
		n, ok := nodeByID[h.NodeID]
		if !ok {
			continue
		}
		online := s.hub.isOnline(n.NodeID)
		hasHook := strings.TrimSpace(n.CallbackURL) != "" && strings.TrimSpace(n.CallbackSecret) != ""
		if !online && !hasHook {
			continue
		}
		inFlight, recentCnt, nodeLastAt := s.snapshotNodeLoad(n.NodeID, n.LastAssistAt, nowSnap)
		candidates = append(candidates, candidate{
			holder:        h,
			node:          n,
			wsOnline:      online,
			hasHook:       hasHook,
			inFlight:      inFlight,
			recentAssists: recentCnt,
			nodeLastAt:    nodeLastAt,
		})
	}
	if len(candidates) == 0 {
		s.recordAudit(reqID, requester.NodeID, "", sha1Norm, auditRes.FileName, auditRes.TMDBTitle, "failed", hexpoolproto.ErrCodeNoOnlineHolder, time.Since(startTime))
		c.JSON(http.StatusOK, hexpoolproto.ChallengeResponse{
			RequestID: reqID,
			OK:        false,
			ErrorCode: hexpoolproto.ErrCodeNoOnlineHolder,
			ErrorMsg:  "no online holders available",
		})
		return
	}

	// Shuffle before stable sorting so completely tied fresh nodes don't always hit the first registered node.
	shuffleSlice(candidates)

	// Rank: WS online -> lower holder fail_count -> lower live in-flight concurrency
	// -> fewer recent assists (1h window) -> node-global LRU -> per-file LRU -> lower lifetime assists.
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].wsOnline != candidates[j].wsOnline {
			return candidates[i].wsOnline
		}
		if candidates[i].holder.FailCount != candidates[j].holder.FailCount {
			return candidates[i].holder.FailCount < candidates[j].holder.FailCount
		}
		if candidates[i].inFlight != candidates[j].inFlight {
			return candidates[i].inFlight < candidates[j].inFlight
		}
		if candidates[i].recentAssists != candidates[j].recentAssists {
			return candidates[i].recentAssists < candidates[j].recentAssists
		}
		if !candidates[i].nodeLastAt.Equal(candidates[j].nodeLastAt) {
			return candidates[i].nodeLastAt.Before(candidates[j].nodeLastAt)
		}
		ti := time.Time{}
		if candidates[i].holder.LastAssistAt != nil {
			ti = *candidates[i].holder.LastAssistAt
		}
		tj := time.Time{}
		if candidates[j].holder.LastAssistAt != nil {
			tj = *candidates[j].holder.LastAssistAt
		}
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return candidates[i].node.AssistSuccessCount < candidates[j].node.AssistSuccessCount
	})

	overallCtx, overallCancel := context.WithTimeout(c.Request.Context(), s.totalChallengeTime)
	defer overallCancel()

	lastErrCode := hexpoolproto.ErrCodeChallengeTimeout
	lastErrMsg := "all candidate holders failed or timed out"

	for _, cand := range candidates {
		if overallCtx.Err() != nil {
			lastErrCode = hexpoolproto.ErrCodeChallengeTimeout
			break
		}
		attemptReqID := "ch_" + randomHexToken(16)
		attemptCtx, attemptCancel := context.WithTimeout(overallCtx, s.perHolderTimeout)
		deadlineUnix := time.Now().Add(s.perHolderTimeout).Unix()

		s.beginNodeChallenge(cand.node.NodeID, time.Now().UTC())
		var resp hexpoolproto.ChallengeResponse
		var callErr error
		if cand.wsOnline {
			wsResp, err := s.hub.sendChallenge(attemptCtx, cand.node.NodeID, hexpoolproto.WSMessage{
				Type:         hexpoolproto.WSTypeChallengeReq,
				RequestID:    attemptReqID,
				SHA1:         sha1Norm,
				SignCheck:    strings.TrimSpace(req.SignCheck),
				DeadlineUnix: deadlineUnix,
			})
			if err != nil {
				callErr = err
			} else {
				resp = hexpoolproto.ChallengeResponse{
					RequestID: wsResp.RequestID,
					OK:        wsResp.OK,
					SignVal:   wsResp.SignVal,
					ErrorCode: wsResp.ErrorCode,
					ErrorMsg:  wsResp.ErrorMsg,
				}
			}
		} else if cand.hasHook {
			resp, callErr = s.callWebhookChallenge(attemptCtx, cand.node, hexpoolproto.ChallengeRequest{
				RequestID:    attemptReqID,
				SHA1:         sha1Norm,
				SignCheck:    strings.TrimSpace(req.SignCheck),
				DeadlineUnix: deadlineUnix,
			})
		}
		attemptCancel()
		s.endNodeChallenge(cand.node.NodeID)

		now := time.Now().UTC()
		if callErr == nil && resp.OK {
			if signVal, err := hexpoolproto.ValidateSHA1(resp.SignVal); err == nil {
				s.recordNodeAssistEvent(cand.node.NodeID, now)
				_ = s.db.Model(&GatewayResourceHolder{}).Where("id = ?", cand.holder.ID).Updates(map[string]any{
					"last_verified_at": &now,
					"last_assist_at":   &now,
					"fail_count":       0,
				}).Error
				_ = s.db.Model(&GatewayNode{}).Where("node_id = ?", cand.node.NodeID).Updates(map[string]any{
					"assist_success_count": gorm.Expr("assist_success_count + 1"),
					"last_assist_at":       &now,
				}).Error
				s.recordAudit(reqID, requester.NodeID, cand.node.NodeID, sha1Norm, auditRes.FileName, auditRes.TMDBTitle, "ok", "", time.Since(startTime))
				c.JSON(http.StatusOK, hexpoolproto.ChallengeResponse{
					RequestID:       reqID,
					OK:              true,
					SignVal:         signVal,
					HolderNodeAlias: cand.node.NodeName,
				})
				return
			}
			callErr = errors.New("holder returned invalid sign_val")
		}

		// Record failure & immediately prune stale holder if file missing / unshared.
		errCode := strings.TrimSpace(resp.ErrorCode)
		if callErr != nil {
			if errors.Is(callErr, context.DeadlineExceeded) {
				errCode = hexpoolproto.ErrCodeChallengeTimeout
			} else if errCode == "" {
				errCode = hexpoolproto.ErrCodeInternal
			}
			lastErrMsg = callErr.Error()
		} else if resp.ErrorMsg != "" {
			lastErrMsg = resp.ErrorMsg
		}
		if errCode != "" {
			lastErrCode = errCode
		}

		if errCode == hexpoolproto.ErrCodeHolderFileMissing || errCode == hexpoolproto.ErrCodeNotShared {
			_ = s.db.Delete(&GatewayResourceHolder{}, cand.holder.ID).Error
			s.pruneOrphanResources([]string{sha1Norm})
		} else {
			_ = s.db.Model(&GatewayResourceHolder{}).Where("id = ?", cand.holder.ID).Updates(map[string]any{
				"last_assist_at": &now,
				"fail_count":     gorm.Expr("fail_count + 1"),
			}).Error
		}
		nodeUpdates := map[string]any{
			"assist_fail_count": gorm.Expr("assist_fail_count + 1"),
		}
		if errCode == hexpoolproto.ErrCodeRateLimited {
			// Push rate-limited node to the back of global LRU rotation so other files bypass it briefly.
			s.recordNodeAssistEvent(cand.node.NodeID, now)
			nodeUpdates["last_assist_at"] = &now
		}
		_ = s.db.Model(&GatewayNode{}).Where("node_id = ?", cand.node.NodeID).Updates(nodeUpdates).Error
	}

	s.recordAudit(reqID, requester.NodeID, "", sha1Norm, auditRes.FileName, auditRes.TMDBTitle, "failed", lastErrCode, time.Since(startTime))
	c.JSON(http.StatusOK, hexpoolproto.ChallengeResponse{
		RequestID: reqID,
		OK:        false,
		ErrorCode: lastErrCode,
		ErrorMsg:  lastErrMsg,
	})
}

func (s *Server) callWebhookChallenge(ctx context.Context, node GatewayNode, req hexpoolproto.ChallengeRequest) (hexpoolproto.ChallengeResponse, error) {
	if err := validateCallbackURL(node.CallbackURL, s.allowPrivateCallbacks); err != nil {
		return hexpoolproto.ChallengeResponse{}, fmt.Errorf("blocked callback_url: %w", err)
	}
	body, err := json.Marshal(req)
	if err != nil {
		return hexpoolproto.ChallengeResponse{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, node.CallbackURL, bytes.NewReader(body))
	if err != nil {
		return hexpoolproto.ChallengeResponse{}, err
	}
	ts := time.Now().Unix()
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(hexpoolproto.HeaderTimestamp, strconv.FormatInt(ts, 10))
	httpReq.Header.Set(hexpoolproto.HeaderSignature, hexpoolproto.ComputeWebhookSignature(node.CallbackSecret, ts, body))

	httpResp, err := s.webhookClient.Do(httpReq)
	if err != nil {
		return hexpoolproto.ChallengeResponse{}, err
	}
	defer httpResp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(httpResp.Body, 64*1024))
	var out hexpoolproto.ChallengeResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return hexpoolproto.ChallengeResponse{}, fmt.Errorf("decode webhook response (status %d): %w", httpResp.StatusCode, err)
	}
	return out, nil
}

func (s *Server) recordAudit(reqID, requesterID, holderID, sha1, fileName, tmdbTitle, status, errCode string, dur time.Duration) {
	_ = s.db.Create(&GatewayChallengeAudit{
		RequestID:       reqID,
		RequesterNodeID: requesterID,
		HolderNodeID:    holderID,
		SHA1:            sha1,
		FileName:        strings.TrimSpace(fileName),
		TMDBTitle:       strings.TrimSpace(tmdbTitle),
		Status:          status,
		ErrorCode:       errCode,
		LatencyMs:       dur.Milliseconds(),
	}).Error
}

// ---- Periodic Online Detection & Last-Seen Persistence ----

func (s *Server) persistNodeLastSeen(nodeID string, at time.Time, force bool) {
	if nodeID == "" || s.db == nil {
		return
	}
	if at.IsZero() {
		at = time.Now().UTC()
	} else {
		at = at.UTC()
	}
	const minPersistGap = time.Minute
	s.nodeSeenMu.Lock()
	prev, ok := s.nodeLastDBPersist[nodeID]
	if ok && at.Before(prev) {
		s.nodeSeenMu.Unlock()
		return
	}
	if !force && ok && at.Sub(prev) < minPersistGap {
		s.nodeSeenMu.Unlock()
		return
	}
	s.nodeLastDBPersist[nodeID] = at
	s.nodeSeenMu.Unlock()
	_ = s.db.Model(&GatewayNode{}).Where("node_id = ?", nodeID).Update("last_seen_at", &at).Error
}

func (s *Server) runNodeCheckLoop(ctx context.Context) {
	ticker := time.NewTicker(s.nodeCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.CheckNodesOnline(ctx)
		}
	}
}

// CheckNodesOnline actively probes all currently connected WS nodes with ping/pong,
// updates last_seen_at in SQLite for live nodes, and disconnects unresponsive tunnels.
func (s *Server) CheckNodesOnline(ctx context.Context) NodeCheckResult {
	s.checkRunMu.Lock()
	defer s.checkRunMu.Unlock()

	clients := s.hub.snapshotClients()
	var (
		mu           sync.Mutex
		online       int
		disconnected int
		wg           sync.WaitGroup
		sem          = make(chan struct{}, 16)
	)
	for _, cl := range clients {
		wg.Add(1)
		sem <- struct{}{}
		go func(c *wsClient) {
			defer wg.Done()
			defer func() { <-sem }()
			seenAt, err := s.hub.probeClient(ctx, c, s.nodeProbeTimeout)
			if err == nil {
				s.persistNodeLastSeen(c.nodeID, seenAt, true)
				mu.Lock()
				online++
				mu.Unlock()
				return
			}
			if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
				return
			}
			mu.Lock()
			disconnected++
			mu.Unlock()
		}(cl)
	}
	wg.Wait()

	checkedAt := time.Now().UTC()
	if ctx.Err() == nil {
		s.checkMetaMu.Lock()
		s.lastNodeCheckAt = checkedAt
		s.checkMetaMu.Unlock()
	}
	return NodeCheckResult{
		Checked:      len(clients),
		Online:       online,
		Disconnected: disconnected,
		CheckedAt:    checkedAt,
	}
}

func (s *Server) lastNodeCheckTime() *time.Time {
	s.checkMetaMu.RLock()
	t := s.lastNodeCheckAt
	s.checkMetaMu.RUnlock()
	if t.IsZero() {
		return nil
	}
	cp := t
	return &cp
}

// ---- Admin API Handlers ----

func (s *Server) handleAdminOverview(c *gin.Context) {
	var pendingNodes, approvedNodes, totalRes, totalHolders, unmatchedRes int64
	s.db.Model(&GatewayNode{}).Where("status = ?", hexpoolproto.NodeStatusPending).Count(&pendingNodes)
	s.db.Model(&GatewayNode{}).Where("status = ?", hexpoolproto.NodeStatusApproved).Count(&approvedNodes)
	s.db.Model(&GatewayResource{}).Count(&totalRes)
	s.db.Model(&GatewayResourceHolder{}).Count(&totalHolders)
	s.db.Model(&GatewayResource{}).Where("tmdb_id <= 0").Count(&unmatchedRes)
	totalTitles, cachedOK, _, _ := s.queryTMDBCacheStats()
	ffprobeTotal, ffprobeConfirmed, _ := s.getFFProbeStats()
	resp := gin.H{
		"pending_nodes":             pendingNodes,
		"approved_nodes":            approvedNodes,
		"online_nodes":              s.hub.onlineCount(),
		"total_resources":           totalRes,
		"total_holders":             totalHolders,
		"total_titles":              totalTitles,
		"unmatched_resources":       unmatchedRes,
		"tmdb_configured":           s.isTMDBConfigured(),
		"tmdb_cached_ok":            cachedOK,
		"ffprobe_cache_records":     ffprobeTotal,
		"ffprobe_confirmed_records": ffprobeConfirmed,
		"node_check_interval_sec":   int(s.nodeCheckInterval.Seconds()),
	}
	if lastCheck := s.lastNodeCheckTime(); lastCheck != nil {
		resp["last_node_check_at"] = lastCheck
	}
	c.JSON(http.StatusOK, resp)
}

type nodeUploadStats struct {
	UploadedCount  int64
	UploadedBytes  int64
	LastUploadedAt *time.Time
}

func parseSQLiteTimestamp(raw string) *time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05-07:00",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			utc := t.UTC()
			return &utc
		}
	}
	return nil
}

func (s *Server) queryNodeUploadStats() map[string]nodeUploadStats {
	type statsRow struct {
		NodeID         string `gorm:"column:node_id"`
		UploadedCount  int64  `gorm:"column:uploaded_count"`
		UploadedBytes  int64  `gorm:"column:uploaded_bytes"`
		LastUploadedAt string `gorm:"column:last_uploaded_at"`
	}
	var rows []statsRow
	_ = s.db.Table("hexpool_resource_holders AS h").
		Select("h.node_id AS node_id, COUNT(h.sha1) AS uploaded_count, COALESCE(SUM(r.file_size), 0) AS uploaded_bytes, COALESCE(MAX(h.uploaded_at), '') AS last_uploaded_at").
		Joins("LEFT JOIN hexpool_resources AS r ON r.sha1 = h.sha1").
		Group("h.node_id").
		Scan(&rows).Error

	out := make(map[string]nodeUploadStats, len(rows))
	for _, row := range rows {
		out[row.NodeID] = nodeUploadStats{
			UploadedCount:  row.UploadedCount,
			UploadedBytes:  row.UploadedBytes,
			LastUploadedAt: parseSQLiteTimestamp(row.LastUploadedAt),
		}
	}
	return out
}

type nodeRequestStats struct {
	SuccessCount int64
	FailCount    int64
}

type adminNodeView struct {
	GatewayNode
	Online              bool       `json:"online"`
	UploadedCount       int64      `json:"uploaded_count"`
	UploadedBytes       int64      `json:"uploaded_bytes"`
	LastUploadedAt      *time.Time `json:"last_uploaded_at,omitempty"`
	RequestSuccessCount int64      `json:"request_success_count"`
	RequestFailCount    int64      `json:"request_fail_count"`
}

type challengeAuditView struct {
	GatewayChallengeAudit
	RequesterNodeName string `json:"requester_node_name,omitempty"`
	HolderNodeName    string `json:"holder_node_name,omitempty"`
	TMDBID            int    `json:"tmdb_id,omitempty"`
	Season            int    `json:"season,omitempty"`
	Episode           int    `json:"episode,omitempty"`
	FileSize          int64  `json:"file_size,omitempty"`
}

type nodeUploadedResourceView struct {
	SHA1       string     `json:"sha1"`
	FileName   string     `json:"file_name"`
	FileSize   int64      `json:"file_size"`
	MediaType  string     `json:"media_type,omitempty"`
	TMDBID     int        `json:"tmdb_id,omitempty"`
	TMDBTitle  string     `json:"tmdb_title,omitempty"`
	TMDBYear   int        `json:"tmdb_year,omitempty"`
	Season     int        `json:"season,omitempty"`
	Episode    int        `json:"episode,omitempty"`
	UploadedAt *time.Time `json:"uploaded_at,omitempty"`
}

func (s *Server) queryNodeRequestStats() map[string]nodeRequestStats {
	type statsRow struct {
		NodeID       string `gorm:"column:node_id"`
		SuccessCount int64  `gorm:"column:success_count"`
		FailCount    int64  `gorm:"column:fail_count"`
	}
	var rows []statsRow
	_ = s.db.Table("hexpool_challenge_audits").
		Select("requester_node_id AS node_id, SUM(CASE WHEN status = 'ok' THEN 1 ELSE 0 END) AS success_count, SUM(CASE WHEN status <> 'ok' THEN 1 ELSE 0 END) AS fail_count").
		Group("requester_node_id").
		Scan(&rows).Error

	out := make(map[string]nodeRequestStats, len(rows))
	for _, row := range rows {
		out[row.NodeID] = nodeRequestStats{
			SuccessCount: row.SuccessCount,
			FailCount:    row.FailCount,
		}
	}
	return out
}

func (s *Server) enrichChallengeAudits(audits []GatewayChallengeAudit) []challengeAuditView {
	out := make([]challengeAuditView, 0, len(audits))
	if len(audits) == 0 {
		return out
	}
	nodeIDSet := make(map[string]struct{}, len(audits)*2)
	shaSet := make(map[string]struct{}, len(audits))
	for _, a := range audits {
		if a.RequesterNodeID != "" {
			nodeIDSet[a.RequesterNodeID] = struct{}{}
		}
		if a.HolderNodeID != "" {
			nodeIDSet[a.HolderNodeID] = struct{}{}
		}
		if a.SHA1 != "" {
			shaSet[a.SHA1] = struct{}{}
		}
	}

	nodeNames := make(map[string]string, len(nodeIDSet))
	if len(nodeIDSet) > 0 {
		nodeIDs := make([]string, 0, len(nodeIDSet))
		for id := range nodeIDSet {
			nodeIDs = append(nodeIDs, id)
		}
		var nodes []GatewayNode
		_ = s.db.Select("node_id, node_name").Where("node_id IN ?", nodeIDs).Find(&nodes).Error
		for _, n := range nodes {
			nodeNames[n.NodeID] = n.NodeName
		}
	}

	resBySHA := make(map[string]GatewayResource, len(shaSet))
	if len(shaSet) > 0 {
		shas := make([]string, 0, len(shaSet))
		for sha := range shaSet {
			shas = append(shas, sha)
		}
		var resources []GatewayResource
		_ = s.db.Select("sha1, file_name, file_size, tmdb_id, tmdb_title, season, episode").Where("sha1 IN ?", shas).Find(&resources).Error
		for _, r := range resources {
			resBySHA[r.SHA1] = r
		}
	}

	for _, a := range audits {
		v := challengeAuditView{
			GatewayChallengeAudit: a,
			RequesterNodeName:     nodeNames[a.RequesterNodeID],
			HolderNodeName:        nodeNames[a.HolderNodeID],
		}
		if r, ok := resBySHA[a.SHA1]; ok {
			if v.FileName == "" {
				v.FileName = r.FileName
			}
			if v.TMDBTitle == "" {
				v.TMDBTitle = r.TMDBTitle
			}
			v.TMDBID = r.TMDBID
			v.Season = r.Season
			v.Episode = r.Episode
			v.FileSize = r.FileSize
		}
		out = append(out, v)
	}
	return out
}

func (s *Server) buildAdminNodeView(n GatewayNode, onlineSnaps map[string]time.Time, uploadStats map[string]nodeUploadStats, reqStats map[string]nodeRequestStats) adminNodeView {
	liveSeen, isOnline := onlineSnaps[n.NodeID]
	if isOnline && !liveSeen.IsZero() && (n.LastSeenAt == nil || liveSeen.After(*n.LastSeenAt)) {
		t := liveSeen
		n.LastSeenAt = &t
	}
	up := uploadStats[n.NodeID]
	rq := reqStats[n.NodeID]
	return adminNodeView{
		GatewayNode:         n,
		Online:              isOnline,
		UploadedCount:       up.UploadedCount,
		UploadedBytes:       up.UploadedBytes,
		LastUploadedAt:      up.LastUploadedAt,
		RequestSuccessCount: rq.SuccessCount,
		RequestFailCount:    rq.FailCount,
	}
}

func (s *Server) handleAdminListNodes(c *gin.Context) {
	var nodes []GatewayNode
	_ = s.db.Order("created_at DESC").Find(&nodes).Error
	onlineSnaps := s.hub.onlineSnapshots()
	uploadStats := s.queryNodeUploadStats()
	reqStats := s.queryNodeRequestStats()
	items := make([]adminNodeView, 0, len(nodes))
	for _, n := range nodes {
		items = append(items, s.buildAdminNodeView(n, onlineSnaps, uploadStats, reqStats))
	}
	c.JSON(http.StatusOK, gin.H{"items": items})
}

func (s *Server) handleAdminNodeDetail(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	var node GatewayNode
	if err := s.db.Where("node_id = ?", nodeID).First(&node).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}

	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}

	onlineSnaps := s.hub.onlineSnapshots()
	uploadStats := s.queryNodeUploadStats()
	reqStats := s.queryNodeRequestStats()
	view := s.buildAdminNodeView(node, onlineSnaps, uploadStats, reqStats)

	var assistedTotal int64
	s.db.Model(&GatewayChallengeAudit{}).Where("holder_node_id = ?", nodeID).Count(&assistedTotal)
	var assistedRows []GatewayChallengeAudit
	_ = s.db.Where("holder_node_id = ?", nodeID).Order("created_at DESC").Limit(limit).Find(&assistedRows).Error

	var requestedTotal int64
	s.db.Model(&GatewayChallengeAudit{}).Where("requester_node_id = ?", nodeID).Count(&requestedTotal)
	var requestedRows []GatewayChallengeAudit
	_ = s.db.Where("requester_node_id = ?", nodeID).Order("created_at DESC").Limit(limit).Find(&requestedRows).Error

	type holderResRow struct {
		SHA1       string `gorm:"column:sha1"`
		FileName   string `gorm:"column:file_name"`
		FileSize   int64  `gorm:"column:file_size"`
		MediaType  string `gorm:"column:media_type"`
		TMDBID     int    `gorm:"column:tmdb_id"`
		TMDBTitle  string `gorm:"column:tmdb_title"`
		TMDBYear   int    `gorm:"column:tmdb_year"`
		Season     int    `gorm:"column:season"`
		Episode    int    `gorm:"column:episode"`
		UploadedAt string `gorm:"column:uploaded_at"`
	}
	var rawResources []holderResRow
	_ = s.db.Table("hexpool_resource_holders AS h").
		Select("h.sha1 AS sha1, COALESCE(r.file_name, '') AS file_name, COALESCE(r.file_size, 0) AS file_size, COALESCE(r.media_type, '') AS media_type, COALESCE(r.tmdb_id, 0) AS tmdb_id, COALESCE(r.tmdb_title, '') AS tmdb_title, COALESCE(r.tmdb_year, 0) AS tmdb_year, COALESCE(r.season, 0) AS season, COALESCE(r.episode, 0) AS episode, COALESCE(h.uploaded_at, '') AS uploaded_at").
		Joins("LEFT JOIN hexpool_resources AS r ON r.sha1 = h.sha1").
		Where("h.node_id = ?", nodeID).
		Order("h.uploaded_at DESC").
		Limit(limit).
		Scan(&rawResources).Error

	resources := make([]nodeUploadedResourceView, 0, len(rawResources))
	for _, r := range rawResources {
		resources = append(resources, nodeUploadedResourceView{
			SHA1:       r.SHA1,
			FileName:   r.FileName,
			FileSize:   r.FileSize,
			MediaType:  r.MediaType,
			TMDBID:     r.TMDBID,
			TMDBTitle:  r.TMDBTitle,
			TMDBYear:   r.TMDBYear,
			Season:     r.Season,
			Episode:    r.Episode,
			UploadedAt: parseSQLiteTimestamp(r.UploadedAt),
		})
	}

	c.JSON(http.StatusOK, gin.H{
		"node":            view,
		"assisted_total":  assistedTotal,
		"assisted":        s.enrichChallengeAudits(assistedRows),
		"requested_total": requestedTotal,
		"requested":       s.enrichChallengeAudits(requestedRows),
		"uploaded_total":  view.UploadedCount,
		"resources":       resources,
	})
}

func (s *Server) handleAdminCheckNodes(c *gin.Context) {
	res := s.CheckNodesOnline(c.Request.Context())
	c.JSON(http.StatusOK, res)
}

func (s *Server) handleAdminApproveNode(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	var node GatewayNode
	if err := s.db.Where("node_id = ?", nodeID).First(&node).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	token := "hpt_" + randomHexToken(24)
	updates := map[string]any{
		"status":               hexpoolproto.NodeStatusApproved,
		"node_token_hash":      hashSecret(token),
		"claimable_node_token": token,
	}
	if err := s.db.Model(&GatewayNode{}).Where("id = ?", node.ID).Updates(updates).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{"node_id": node.NodeID, "status": hexpoolproto.NodeStatusApproved})
}

func (s *Server) handleAdminRejectNode(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	res := s.db.Model(&GatewayNode{}).Where("node_id = ?", nodeID).Updates(map[string]any{
		"status":               hexpoolproto.NodeStatusRejected,
		"claimable_node_token": "",
	})
	if res.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	s.hub.disconnect(nodeID)
	c.JSON(http.StatusOK, gin.H{"node_id": nodeID, "status": hexpoolproto.NodeStatusRejected})
}

func (s *Server) handleAdminRevokeNode(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	res := s.db.Model(&GatewayNode{}).Where("node_id = ?", nodeID).Updates(map[string]any{
		"status":               hexpoolproto.NodeStatusRevoked,
		"claimable_node_token": "",
	})
	if res.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	s.hub.disconnect(nodeID)
	c.JSON(http.StatusOK, gin.H{"node_id": nodeID, "status": hexpoolproto.NodeStatusRevoked})
}

func (s *Server) handleAdminEnableNode(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	var node GatewayNode
	if err := s.db.Where("node_id = ?", nodeID).First(&node).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	if conflict, err := findActiveNodeNameConflict(s.db, node.NodeName, node.NodeID); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	} else if conflict != nil {
		c.JSON(http.StatusConflict, gin.H{
			"error": fmt.Sprintf("存在同名的活跃/待审节点（%s），无法重新启用重复节点", conflict.NodeID),
		})
		return
	}
	updates := map[string]any{"status": hexpoolproto.NodeStatusApproved}
	if node.NodeTokenHash == "" {
		token := "hpt_" + randomHexToken(24)
		updates["node_token_hash"] = hashSecret(token)
		updates["claimable_node_token"] = token
	}
	_ = s.db.Model(&GatewayNode{}).Where("id = ?", node.ID).Updates(updates).Error
	c.JSON(http.StatusOK, gin.H{"node_id": node.NodeID, "status": hexpoolproto.NodeStatusApproved})
}

func (s *Server) handleAdminDeleteNode(c *gin.Context) {
	nodeID := strings.TrimSpace(c.Param("node_id"))
	var node GatewayNode
	if err := s.db.Where("node_id = ?", nodeID).First(&node).Error; err != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "node not found"})
		return
	}
	if node.Status == hexpoolproto.NodeStatusApproved {
		c.JSON(http.StatusBadRequest, gin.H{"error": "节点当前为已批准状态，请先吊销后再删除"})
		return
	}
	s.hub.disconnect(nodeID)

	var removedHolders int64
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		res := tx.Where("node_id = ?", nodeID).Delete(&GatewayResourceHolder{})
		if res.Error != nil {
			return res.Error
		}
		removedHolders = res.RowsAffected
		if err := tx.Delete(&node).Error; err != nil {
			return err
		}
		if removedHolders > 0 {
			if err := tx.Exec("DELETE FROM hexpool_resources WHERE NOT EXISTS (SELECT 1 FROM hexpool_resource_holders h WHERE h.sha1 = hexpool_resources.sha1)").Error; err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"node_id":         nodeID,
		"deleted":         true,
		"removed_holders": removedHolders,
	})
}

func (s *Server) handleAdminListInvites(c *gin.Context) {
	var invites []GatewayInviteCode
	_ = s.db.Order("created_at DESC").Find(&invites).Error
	c.JSON(http.StatusOK, gin.H{"items": invites})
}

func (s *Server) handleAdminCreateInvite(c *gin.Context) {
	var req struct {
		Note     string `json:"note"`
		MaxUses  int    `json:"max_uses"`
		TTLHours int    `json:"ttl_hours"`
	}
	if c.Request.Body != nil && c.Request.ContentLength != 0 {
		if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid json body"})
			return
		}
	}
	if req.MaxUses <= 0 {
		req.MaxUses = 1
	}
	var expiresAt *time.Time
	if req.TTLHours > 0 {
		t := time.Now().UTC().Add(time.Duration(req.TTLHours) * time.Hour)
		expiresAt = &t
	}
	inv := &GatewayInviteCode{
		Code:      "HP-" + strings.ToUpper(randomHexToken(6)),
		Note:      strings.TrimSpace(req.Note),
		MaxUses:   req.MaxUses,
		ExpiresAt: expiresAt,
	}
	if err := s.db.Create(inv).Error; err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, inv)
}

func (s *Server) handleAdminRevokeInvite(c *gin.Context) {
	code := strings.TrimSpace(c.Param("code"))
	res := s.db.Model(&GatewayInviteCode{}).Where("code = ?", code).Update("revoked", true)
	if res.RowsAffected == 0 {
		c.JSON(http.StatusNotFound, gin.H{"error": "invite code not found"})
		return
	}
	c.JSON(http.StatusOK, gin.H{"code": code, "revoked": true})
}

func (s *Server) handleAdminListAudits(c *gin.Context) {
	limit, _ := strconv.Atoi(c.DefaultQuery("limit", "50"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	var audits []GatewayChallengeAudit
	_ = s.db.Order("created_at DESC").Limit(limit).Find(&audits).Error
	c.JSON(http.StatusOK, gin.H{"items": s.enrichChallengeAudits(audits)})
}

func (s *Server) acquireInFlightRequestID(reqID string) bool {
	s.inFlightMu.Lock()
	defer s.inFlightMu.Unlock()
	if _, exists := s.inFlightReqs[reqID]; exists {
		return false
	}
	s.inFlightReqs[reqID] = struct{}{}
	return true
}

func (s *Server) releaseInFlightRequestID(reqID string) {
	s.inFlightMu.Lock()
	delete(s.inFlightReqs, reqID)
	s.inFlightMu.Unlock()
}

const nodeRecentAssistWindow = time.Hour

func (s *Server) pruneRecentAssistsLocked(nodeID string, now time.Time) []time.Time {
	cutoff := now.Add(-nodeRecentAssistWindow)
	events := s.nodeRecentAssists[nodeID]
	if len(events) == 0 {
		return nil
	}
	kept := events[:0]
	for _, ts := range events {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(s.nodeRecentAssists, nodeID)
		return nil
	}
	s.nodeRecentAssists[nodeID] = kept
	return kept
}

func (s *Server) snapshotNodeLoad(nodeID string, dbLastAssist *time.Time, now time.Time) (int, int, time.Time) {
	s.nodeLoadMu.Lock()
	defer s.nodeLoadMu.Unlock()
	inFlight := s.nodeInFlight[nodeID]
	recent := len(s.pruneRecentAssistsLocked(nodeID, now))
	lastAt := time.Time{}
	if dbLastAssist != nil {
		lastAt = *dbLastAssist
	}
	if memLast, ok := s.nodeLastDispatch[nodeID]; ok && memLast.After(lastAt) {
		lastAt = memLast
	}
	return inFlight, recent, lastAt
}

func (s *Server) beginNodeChallenge(nodeID string, now time.Time) {
	s.nodeLoadMu.Lock()
	s.nodeInFlight[nodeID]++
	if prev, ok := s.nodeLastDispatch[nodeID]; !ok || now.After(prev) {
		s.nodeLastDispatch[nodeID] = now
	}
	s.nodeLoadMu.Unlock()
}

func (s *Server) endNodeChallenge(nodeID string) {
	s.nodeLoadMu.Lock()
	if cur := s.nodeInFlight[nodeID]; cur <= 1 {
		delete(s.nodeInFlight, nodeID)
	} else {
		s.nodeInFlight[nodeID] = cur - 1
	}
	s.nodeLoadMu.Unlock()
}

func (s *Server) recordNodeAssistEvent(nodeID string, now time.Time) {
	s.nodeLoadMu.Lock()
	kept := s.pruneRecentAssistsLocked(nodeID, now)
	s.nodeRecentAssists[nodeID] = append(kept, now)
	if prev, ok := s.nodeLastDispatch[nodeID]; !ok || now.After(prev) {
		s.nodeLastDispatch[nodeID] = now
	}
	s.nodeLoadMu.Unlock()
}

func shuffleSlice[T any](items []T) {
	n := len(items)
	if n <= 1 {
		return
	}
	var buf [8]byte
	for i := n - 1; i > 0; i-- {
		_, _ = rand.Read(buf[:])
		j := int(binary.LittleEndian.Uint64(buf[:]) % uint64(i+1))
		items[i], items[j] = items[j], items[i]
	}
}

func isPrivateOrReservedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified()
}

func validateCallbackURL(raw string, allowPrivate bool) error {
	u, err := neturl.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("malformed URL")
	}
	scheme := strings.ToLower(strings.TrimSpace(u.Scheme))
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("unsupported scheme %q", u.Scheme)
	}
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return fmt.Errorf("missing host")
	}
	if allowPrivate {
		return nil
	}
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return fmt.Errorf("loopback host not allowed")
	}
	if ip := net.ParseIP(host); ip != nil {
		if isPrivateOrReservedIP(ip) {
			return fmt.Errorf("private/reserved IP %s not allowed", ip.String())
		}
		return nil
	}
	ips, err := net.LookupIP(host)
	if err != nil {
		return fmt.Errorf("resolve host failed: %w", err)
	}
	for _, ip := range ips {
		if isPrivateOrReservedIP(ip) {
			return fmt.Errorf("host resolves to private/reserved IP %s", ip.String())
		}
	}
	return nil
}

func newWebhookHTTPClient(timeout time.Duration, allowPrivate bool) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			if allowPrivate {
				return dialer.DialContext(ctx, network, addr)
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, err
			}
			for _, ipAddr := range ips {
				if isPrivateOrReservedIP(ipAddr.IP) {
					return nil, fmt.Errorf("callback target IP %s is blocked", ipAddr.IP.String())
				}
			}
			if len(ips) == 0 {
				return nil, fmt.Errorf("callback host %s resolved to no IPs", host)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
