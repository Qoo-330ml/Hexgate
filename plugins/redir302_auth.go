package plugins

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	neturl "net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	embyTokenValidCacheTTL   = 60 * time.Second
	embyTokenInvalidCacheTTL = 15 * time.Second
	strmSignatureTTL         = 6 * time.Hour
	maxStickyMapEntries      = 10000
	maxProgressBodyBytes     = 1 << 20
	maxAsyncProgressWorkers  = 64
)

type embyTokenAuthCacheEntry struct {
	valid     bool
	userID    string
	expiresAt time.Time
}

func isDirectLoopbackRequest(req *http.Request) bool {
	if req == nil {
		return false
	}
	if strings.TrimSpace(req.Header.Get("X-Forwarded-For")) != "" || strings.TrimSpace(req.Header.Get("X-Real-Ip")) != "" {
		return false
	}
	ip := parseRemoteIP(req.RemoteAddr)
	return ip != nil && ip.IsLoopback()
}

func parseRemoteIP(remoteAddr string) net.IP {
	raw := strings.TrimSpace(remoteAddr)
	if raw == "" {
		return nil
	}
	if host, _, err := net.SplitHostPort(raw); err == nil {
		raw = host
	}
	raw = strings.Trim(raw, "[]")
	return net.ParseIP(raw)
}

const (
	embyHostDNSCacheTTL          = 60 * time.Second
	embyHostDNSErrorTTL          = 3 * time.Second
	localNetworkTopologyCacheTTL = 30 * time.Second
)

type embyHostDNSCacheEntry struct {
	ips       []netip.Addr
	expiresAt time.Time
}

type localNetworkTopology struct {
	inContainer      bool
	localAddrs       []netip.Addr
	localPrefixes    []netip.Prefix
	containerBridges []netip.Prefix
	defaultGateways  []netip.Addr
}

var (
	cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

	localNetworkTopologyMu    sync.Mutex
	localNetworkTopologySnap  localNetworkTopology
	localNetworkTopologyUntil time.Time

	// detectLocalNetworkTopology 可在单元测试中替换，以确定性覆盖不同 Docker 网络拓扑。
	detectLocalNetworkTopology = probeLocalNetworkTopology
)

func getLocalNetworkTopology() localNetworkTopology {
	localNetworkTopologyMu.Lock()
	defer localNetworkTopologyMu.Unlock()
	now := time.Now()
	if now.Before(localNetworkTopologyUntil) {
		return localNetworkTopologySnap
	}
	topo := detectLocalNetworkTopology()
	localNetworkTopologySnap = topo
	localNetworkTopologyUntil = now.Add(localNetworkTopologyCacheTTL)
	return topo
}

func resetLocalNetworkTopologyCache() {
	localNetworkTopologyMu.Lock()
	localNetworkTopologyUntil = time.Time{}
	localNetworkTopologyMu.Unlock()
}

func probeLocalNetworkTopology() localNetworkTopology {
	topo := localNetworkTopology{
		inContainer: isRunningInContainer(),
	}
	if ifaces, err := net.Interfaces(); err == nil {
		for _, iface := range ifaces {
			if iface.Flags&net.FlagUp == 0 {
				continue
			}
			addrs, err := iface.Addrs()
			if err != nil {
				continue
			}
			isBridge := isContainerBridgeInterfaceName(iface.Name)
			for _, a := range addrs {
				ipNet, ok := a.(*net.IPNet)
				if !ok || ipNet == nil || ipNet.IP == nil {
					continue
				}
				addr, ok := netip.AddrFromSlice(ipNet.IP)
				if !ok {
					continue
				}
				addr = addr.Unmap()
				topo.localAddrs = append(topo.localAddrs, addr)
				ones, bits := ipNet.Mask.Size()
				if bits > 0 && ones >= 0 && ones <= bits {
					if pfx, err := addr.Prefix(ones); err == nil {
						topo.localPrefixes = append(topo.localPrefixes, pfx)
						if isBridge && isPrivateNonLoopbackAddr(addr) {
							topo.containerBridges = append(topo.containerBridges, pfx)
						}
					}
				}
			}
		}
	}
	if raw, err := os.ReadFile("/proc/net/route"); err == nil {
		topo.defaultGateways = parseProcNetRouteDefaultGateways(string(raw))
	}
	return topo
}

func isRunningInContainer() bool {
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv"} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}
	return false
}

func isContainerBridgeInterfaceName(name string) bool {
	lower := strings.ToLower(strings.TrimSpace(name))
	if lower == "" {
		return false
	}
	for _, prefix := range []string{"docker", "br-", "podman", "cni", "nerdctl", "lxcbr"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

func parseProcNetRouteDefaultGateways(raw string) []netip.Addr {
	var gateways []netip.Addr
	seen := make(map[netip.Addr]struct{})
	for i, line := range strings.Split(raw, "\n") {
		if i == 0 {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		if fields[1] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 64)
		if err != nil || flags&0x3 != 0x3 {
			continue
		}
		gwVal, err := strconv.ParseUint(fields[2], 16, 32)
		if err != nil || gwVal == 0 {
			continue
		}
		var b [4]byte
		binary.NativeEndian.PutUint32(b[:], uint32(gwVal))
		addr := netip.AddrFrom4(b)
		if _, dup := seen[addr]; !dup {
			seen[addr] = struct{}{}
			gateways = append(gateways, addr)
		}
	}
	return gateways
}

func isPrivateNonLoopbackAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsUnspecified() || addr.IsMulticast() || addr.IsLinkLocalUnicast() {
		return false
	}
	return addr.IsPrivate() || cgnatPrefix.Contains(addr)
}

func prefixesContainAddr(prefixes []netip.Prefix, addr netip.Addr) bool {
	addr = addr.Unmap()
	for _, pfx := range prefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

func addrsContainAddr(addrs []netip.Addr, target netip.Addr) bool {
	target = target.Unmap()
	for _, a := range addrs {
		if a.Unmap() == target {
			return true
		}
	}
	return false
}

func isDirectContainerBridgeHairpin(remoteAddr netip.Addr, serverIPs []netip.Addr, topo localNetworkTopology) bool {
	remoteAddr = remoteAddr.Unmap()
	if !isPrivateNonLoopbackAddr(remoteAddr) || len(serverIPs) == 0 {
		return false
	}

	// 场景 1：Hexgate 运行在容器 bridge 网络中（如 Docker 默认 bridge / compose 自定义网桥），
	// 同宿主机上的 Emby/Lux 访问宿主机 IP:2083 经 Docker hairpin NAT 后，源 IP 会被改写为本容器默认网关（如 172.17.0.1 / 192.168.112.1）。
	// 约束：emby.url 必须是私网地址且不在本容器自身网段内（从而严格排除 network_mode: host 与 macvlan，避免误信局域网路由器网关）。
	if topo.inContainer &&
		addrsContainAddr(topo.defaultGateways, remoteAddr) &&
		prefixesContainAddr(topo.localPrefixes, remoteAddr) {
		for _, srvIP := range serverIPs {
			srvIP = srvIP.Unmap()
			if isPrivateNonLoopbackAddr(srvIP) && !prefixesContainAddr(topo.localPrefixes, srvIP) {
				return true
			}
		}
	}

	// 场景 2：Hexgate 运行在宿主机网络（network_mode: host 或原生部署），而 Emby/Lux 运行在同机容器网桥内（docker0 / br-*）。
	// 约束：emby.url 必须指向本机地址（回环或本机网卡 IP），且请求源 IP 必须落在同机容器网桥子网内。
	if prefixesContainAddr(topo.containerBridges, remoteAddr) {
		for _, srvIP := range serverIPs {
			srvIP = srvIP.Unmap()
			if srvIP.IsLoopback() || addrsContainAddr(topo.localAddrs, srvIP) {
				return true
			}
		}
	}

	return false
}

func (r *Redir302) lookupEmbyHostIPs(host string) []netip.Addr {
	now := time.Now()
	r.embyHostDNSMu.Lock()
	if entry, ok := r.embyHostDNSCache[host]; ok && now.Before(entry.expiresAt) {
		cached := entry.ips
		r.embyHostDNSMu.Unlock()
		return cached
	}
	r.embyHostDNSMu.Unlock()

	ips, err := net.LookupIP(host)
	var addrs []netip.Addr
	ttl := embyHostDNSErrorTTL
	if err == nil {
		ttl = embyHostDNSCacheTTL
		addrs = make([]netip.Addr, 0, len(ips))
		for _, ip := range ips {
			if addr, ok := netip.AddrFromSlice(ip); ok {
				addrs = append(addrs, addr.Unmap())
			}
		}
	}
	r.embyHostDNSMu.Lock()
	if r.embyHostDNSCache == nil {
		r.embyHostDNSCache = make(map[string]embyHostDNSCacheEntry)
	}
	r.embyHostDNSCache[host] = embyHostDNSCacheEntry{
		ips:       addrs,
		expiresAt: now.Add(ttl),
	}
	r.embyHostDNSMu.Unlock()
	return addrs
}

func (r *Redir302) resolveEmbyServerIPs() []netip.Addr {
	urls := make([]string, 0, 1+len(r.getAdditionalEmbyURLs()))
	if primary := strings.TrimSpace(r.getEmbyURL()); primary != "" {
		urls = append(urls, primary)
	}
	urls = append(urls, r.getAdditionalEmbyURLs()...)
	if len(urls) == 0 {
		return nil
	}

	var out []netip.Addr
	seen := make(map[netip.Addr]struct{})
	addAddr := func(addr netip.Addr) {
		addr = addr.Unmap()
		if !addr.IsValid() {
			return
		}
		if _, dup := seen[addr]; !dup {
			seen[addr] = struct{}{}
			out = append(out, addr)
		}
	}
	for _, rawURL := range urls {
		u, err := neturl.Parse(rawURL)
		if err != nil || u == nil {
			continue
		}
		host := strings.TrimSpace(u.Hostname())
		if host == "" {
			continue
		}
		if hostIP := net.ParseIP(host); hostIP != nil {
			if addr, ok := netip.AddrFromSlice(hostIP); ok {
				addAddr(addr)
			}
			continue
		}
		for _, ip := range r.lookupEmbyHostIPs(host) {
			addAddr(ip)
		}
	}
	return out
}

func (r *Redir302) isDirectEmbyServerRequest(req *http.Request) bool {
	if req == nil {
		return false
	}
	if strings.TrimSpace(req.Header.Get("X-Forwarded-For")) != "" || strings.TrimSpace(req.Header.Get("X-Real-Ip")) != "" {
		return false
	}
	remoteIP := parseRemoteIP(req.RemoteAddr)
	if remoteIP == nil {
		return false
	}
	if remoteIP.IsLoopback() {
		return true
	}
	remoteAddr, ok := netip.AddrFromSlice(remoteIP)
	if !ok {
		return false
	}
	remoteAddr = remoteAddr.Unmap()

	serverIPs := r.resolveEmbyServerIPs()
	if len(serverIPs) == 0 {
		return false
	}
	if addrsContainAddr(serverIPs, remoteAddr) {
		return true
	}
	return isDirectContainerBridgeHairpin(remoteAddr, serverIPs, getLocalNetworkTopology())
}

func embyTokenFromRequest(req *http.Request) string {
	if req == nil {
		return ""
	}
	q := req.URL.Query()
	for _, key := range []string{"api_key", "ApiKey", "apikey", "X-Emby-Token", "x-emby-token", "X-MediaBrowser-Token", "x-mediabrowser-token"} {
		if v := strings.TrimSpace(q.Get(key)); v != "" {
			return v
		}
	}
	for _, key := range []string{"X-Emby-Token", "X-MediaBrowser-Token"} {
		if v := strings.TrimSpace(req.Header.Get(key)); v != "" {
			return v
		}
	}
	for _, key := range []string{"X-Emby-Authorization", "X-MediaBrowser-Authorization", "Authorization"} {
		if v := embyAuthParamFromHeader(req.Header.Get(key), "Token"); v != "" {
			return v
		}
	}
	return ""
}

func embyAuthParamFromHeader(value, targetKey string) string {
	value = strings.ReplaceAll(value, `\"`, `"`)
	value = strings.ReplaceAll(value, `\,`, ",")
	for _, part := range strings.Split(value, ",") {
		key, val, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		k := strings.TrimSpace(key)
		if !strings.EqualFold(k, targetKey) {
			fields := strings.Fields(k)
			if len(fields) == 0 || !strings.EqualFold(fields[len(fields)-1], targetKey) {
				continue
			}
		}
		return strings.Trim(strings.Trim(strings.TrimSpace(val), `\`), `"`)
	}
	return ""
}

func embyDeviceIDFromRequest(req *http.Request) string {
	if req == nil {
		return ""
	}
	q := req.URL.Query()
	for _, key := range []string{"DeviceId", "deviceId", "deviceid", "X-Emby-Device-Id", "x-emby-device-id"} {
		if v := strings.TrimSpace(q.Get(key)); v != "" {
			return v
		}
	}
	if v := strings.TrimSpace(req.Header.Get("X-Emby-Device-Id")); v != "" {
		return v
	}
	for _, key := range []string{"X-Emby-Authorization", "X-MediaBrowser-Authorization", "Authorization"} {
		if v := embyAuthParamFromHeader(req.Header.Get(key), "DeviceId"); v != "" {
			return v
		}
	}
	return ""
}

func isSafeEmbyUserID(userID string) bool {
	id := strings.TrimSpace(userID)
	if id == "" || strings.EqualFold(id, "me") {
		return false
	}
	if strings.Contains(id, "..") || strings.ContainsAny(id, "/\\?# \t\r\n") {
		return false
	}
	return true
}

func tokenCacheKey(embyURL, token string) string {
	sum := sha256.Sum256([]byte(embyURL + "\x00" + token))
	return hex.EncodeToString(sum[:])
}

func (r *Redir302) verifyEmbyRequestAuth(ctx context.Context, req *http.Request) (bool, string) {
	return r.verifyEmbyRequestAuthWithHint(ctx, req, "")
}

func (r *Redir302) verifyEmbyRequestAuthWithHint(ctx context.Context, req *http.Request, hintUserID string) (bool, string) {
	embyURL := strings.TrimRight(r.getEmbyURL(), "/")
	if embyURL == "" {
		return false, ""
	}
	token := embyTokenFromRequest(req)
	if token == "" {
		return false, ""
	}
	claimedUID := embyUserIDFromRequest(req)
	adminKey := r.getEmbyAPIKey()
	if adminKey != "" && subtle.ConstantTimeCompare([]byte(token), []byte(adminKey)) == 1 {
		return true, firstNonEmptyString(claimedUID, hintUserID)
	}
	candidateUID := firstNonEmptyString(claimedUID, hintUserID)
	deviceID := embyDeviceIDFromRequest(req)
	return r.verifyEmbyToken(ctx, embyURL, token, candidateUID, deviceID)
}

func (r *Redir302) verifyEmbyToken(ctx context.Context, embyURL, token, candidateUserID, deviceID string) (bool, string) {
	cacheKey := tokenCacheKey(embyURL, token)
	now := time.Now()
	previousUserID := ""
	if cached, ok := r.embyTokenAuthCache.Load(cacheKey); ok {
		if entry, _ := cached.(*embyTokenAuthCacheEntry); entry != nil {
			if now.Before(entry.expiresAt) {
				if entry.valid && entry.userID == "" && isSafeEmbyUserID(candidateUserID) {
					checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
					outcome, uid := probeEmbyUserByID(checkCtx, embyURL, token, candidateUserID)
					cancel()
					switch outcome {
					case embyAuthProbeValid:
						r.embyTokenAuthCache.Store(cacheKey, &embyTokenAuthCacheEntry{
							valid:     true,
							userID:    uid,
							expiresAt: now.Add(embyTokenValidCacheTTL),
						})
						return true, uid
					case embyAuthProbeUnauthorized:
						r.embyTokenAuthCache.Store(cacheKey, &embyTokenAuthCacheEntry{
							valid:     false,
							userID:    "",
							expiresAt: now.Add(embyTokenInvalidCacheTTL),
						})
						return false, ""
					}
				}
				return entry.valid, entry.userID
			}
			if entry.valid && entry.userID != "" {
				previousUserID = entry.userID
			}
		}
	}

	if candidateUserID == "" {
		candidateUserID = previousUserID
	}

	valid, userID, cacheable := queryEmbyTokenIdentity(ctx, embyURL, token, candidateUserID, deviceID)
	if cacheable {
		ttl := embyTokenInvalidCacheTTL
		if valid {
			ttl = embyTokenValidCacheTTL
		}
		r.embyTokenAuthCache.Store(cacheKey, &embyTokenAuthCacheEntry{
			valid:     valid,
			userID:    userID,
			expiresAt: now.Add(ttl),
		})
		r.maybeCleanEmbyTokenAuthCache(now)
	}
	return valid, userID
}

type embyAuthProbeOutcome int

const (
	embyAuthProbeInconclusive embyAuthProbeOutcome = iota
	embyAuthProbeValid
	embyAuthProbeUnauthorized
	embyAuthProbeTransportError
)

func queryEmbyTokenIdentity(ctx context.Context, embyURL, token, candidateUserID, deviceID string) (valid bool, userID string, cacheable bool) {
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	// 1. Emby-native & Jellyfin: verify token + candidate UserId together via GET /emby/Users/{id}.
	//    Non-admin tokens receive 200 only for their own UserId and 403 for any spoofed UserId.
	if isSafeEmbyUserID(candidateUserID) {
		outcome, uid := probeEmbyUserByID(checkCtx, embyURL, token, candidateUserID)
		switch outcome {
		case embyAuthProbeValid:
			return true, uid, true
		case embyAuthProbeUnauthorized:
			return false, "", true
		case embyAuthProbeTransportError:
			return false, "", false
		}
	}

	// 2. Emby-native & Jellyfin: verify token via GET /emby/Sessions and extract UserId when unambiguous.
	outcome, uid := probeEmbySessions(checkCtx, embyURL, token, deviceID)
	switch outcome {
	case embyAuthProbeValid:
		return true, uid, true
	case embyAuthProbeUnauthorized:
		return false, "", true
	case embyAuthProbeTransportError:
		return false, "", false
	}

	// 3. Emby-native & Jellyfin fallback for non-admin tokens when /Sessions is restricted (403):
	//    GET /emby/System/Endpoint only requires [Authenticated], returning 200 for any valid token and 401 otherwise.
	epOutcome := probeEmbySystemEndpoint(checkCtx, embyURL, token)
	switch epOutcome {
	case embyAuthProbeValid:
		return true, "", true
	case embyAuthProbeUnauthorized:
		return false, "", true
	case embyAuthProbeTransportError:
		return false, "", false
	}

	// 4. Jellyfin compatibility fallback: GET /emby/Users/Me (never reached on Emby 4.8+, where
	//    /emby/Users/Me does not exist and throws 500 FormatException).
	meOutcome, meUID := probeEmbyUsersMe(checkCtx, embyURL, token)
	switch meOutcome {
	case embyAuthProbeValid:
		return true, meUID, true
	case embyAuthProbeUnauthorized:
		return false, "", true
	default:
		return false, "", false
	}
}

func probeEmbyUserByID(ctx context.Context, embyURL, token, candidateUserID string) (embyAuthProbeOutcome, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, embyURL+"/emby/Users/"+neturl.PathEscape(strings.TrimSpace(candidateUserID)), nil)
	if err != nil {
		return embyAuthProbeInconclusive, ""
	}
	req.Header.Set("X-Emby-Token", token)
	resp, err := embyAPIHTTPClient.Do(req)
	if err != nil {
		return embyAuthProbeTransportError, ""
	}
	body, _ := readLimitedBody(resp.Body, 256<<10)
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		var user struct {
			ID string `json:"Id"`
		}
		if json.Unmarshal(body, &user) == nil && strings.TrimSpace(user.ID) != "" {
			return embyAuthProbeValid, strings.TrimSpace(user.ID)
		}
		return embyAuthProbeInconclusive, ""
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return embyAuthProbeUnauthorized, ""
	}
	return embyAuthProbeInconclusive, ""
}

func probeEmbySessions(ctx context.Context, embyURL, token, deviceID string) (embyAuthProbeOutcome, string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, embyURL+"/emby/Sessions", nil)
	if err != nil {
		return embyAuthProbeInconclusive, ""
	}
	req.Header.Set("X-Emby-Token", token)
	resp, err := embyAPIHTTPClient.Do(req)
	if err != nil {
		return embyAuthProbeTransportError, ""
	}
	body, _ := readLimitedBody(resp.Body, 512<<10)
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		var sessions []struct {
			UserID   string `json:"UserId"`
			DeviceID string `json:"DeviceId"`
		}
		if json.Unmarshal(body, &sessions) != nil {
			return embyAuthProbeInconclusive, ""
		}
		return embyAuthProbeValid, resolveUserIDFromEmbySessions(sessions, deviceID)
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return embyAuthProbeUnauthorized, ""
	}
	return embyAuthProbeInconclusive, ""
}

func resolveUserIDFromEmbySessions(sessions []struct {
	UserID   string `json:"UserId"`
	DeviceID string `json:"DeviceId"`
}, deviceID string) string {
	targetDevice := strings.TrimSpace(deviceID)
	if targetDevice != "" {
		matchedUID := ""
		for _, s := range sessions {
			if !strings.EqualFold(strings.TrimSpace(s.DeviceID), targetDevice) {
				continue
			}
			uid := strings.TrimSpace(s.UserID)
			if uid == "" {
				continue
			}
			if matchedUID == "" {
				matchedUID = uid
			} else if matchedUID != uid {
				matchedUID = ""
				break
			}
		}
		if matchedUID != "" {
			return matchedUID
		}
	}

	soleUID := ""
	for _, s := range sessions {
		uid := strings.TrimSpace(s.UserID)
		if uid == "" {
			continue
		}
		if soleUID == "" {
			soleUID = uid
		} else if soleUID != uid {
			return ""
		}
	}
	return soleUID
}

func probeEmbySystemEndpoint(ctx context.Context, embyURL, token string) embyAuthProbeOutcome {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, embyURL+"/emby/System/Endpoint", nil)
	if err != nil {
		return embyAuthProbeInconclusive
	}
	req.Header.Set("X-Emby-Token", token)
	resp, err := embyAPIHTTPClient.Do(req)
	if err != nil {
		return embyAuthProbeTransportError
	}
	body, _ := readLimitedBody(resp.Body, 64<<10)
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		var ep struct {
			IsLocal     *bool `json:"IsLocal"`
			IsInNetwork *bool `json:"IsInNetwork"`
		}
		if json.Unmarshal(body, &ep) == nil && (ep.IsLocal != nil || ep.IsInNetwork != nil) {
			return embyAuthProbeValid
		}
		return embyAuthProbeInconclusive
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return embyAuthProbeUnauthorized
	}
	return embyAuthProbeInconclusive
}

func probeEmbyUsersMe(ctx context.Context, embyURL, token string) (embyAuthProbeOutcome, string) {
	meReq, err := http.NewRequestWithContext(ctx, http.MethodGet, embyURL+"/emby/Users/Me", nil)
	if err != nil {
		return embyAuthProbeInconclusive, ""
	}
	meReq.Header.Set("X-Emby-Token", token)
	resp, err := embyAPIHTTPClient.Do(meReq)
	if err != nil {
		return embyAuthProbeTransportError, ""
	}
	body, _ := readLimitedBody(resp.Body, 256<<10)
	_ = resp.Body.Close()

	if resp.StatusCode == http.StatusOK {
		var me struct {
			ID string `json:"Id"`
		}
		if json.Unmarshal(body, &me) == nil && strings.TrimSpace(me.ID) != "" {
			return embyAuthProbeValid, strings.TrimSpace(me.ID)
		}
		return embyAuthProbeInconclusive, ""
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return embyAuthProbeUnauthorized, ""
	}
	return embyAuthProbeInconclusive, ""
}

func (r *Redir302) strmSignKey() []byte {
	r.strmSignKeyOnce.Do(func() {
		if r.ConfigFile != "" {
			secretPath := filepath.Join(filepath.Dir(r.ConfigFile), ".strm_sign_secret")
			if raw, err := os.ReadFile(secretPath); err == nil {
				if trimmed := strings.TrimSpace(string(raw)); len(trimmed) >= 32 {
					r.strmSignSecret = []byte(trimmed)
					return
				}
			}
			buf := make([]byte, 32)
			if _, err := rand.Read(buf); err != nil {
				panic(fmt.Sprintf("redir302: crypto/rand failed while generating STRM signing key: %v", err))
			}
			keyHex := hex.EncodeToString(buf)
			if err := os.MkdirAll(filepath.Dir(secretPath), 0755); err == nil {
				_ = os.WriteFile(secretPath, []byte(keyHex+"\n"), 0600)
			}
			r.strmSignSecret = []byte(keyHex)
			return
		}
		buf := make([]byte, 32)
		if _, err := rand.Read(buf); err != nil {
			panic(fmt.Sprintf("redir302: crypto/rand failed while generating STRM signing key: %v", err))
		}
		r.strmSignSecret = []byte(hex.EncodeToString(buf))
	})
	return r.strmSignSecret
}

func computeSTRMSignature(key []byte, storage, pickCode, path, uid string, exp int64) string {
	mac := hmac.New(sha256.New, key)
	fmt.Fprintf(mac, "%s\x00%s\x00%s\x00%s\x00%d", storage, pickCode, path, uid, exp)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil)[:24])
}

func (r *Redir302) signSTRMURL(rawURL, userID string) string {
	u, err := neturl.Parse(rawURL)
	if err != nil || u.Path != standardSTRMPath {
		return rawURL
	}
	q := u.Query()
	exp := time.Now().Add(strmSignatureTTL).Unix()
	uid := strings.TrimSpace(userID)
	if uid != "" {
		q.Set("uid", uid)
	}
	q.Set("exp", strconv.FormatInt(exp, 10))
	q.Set("sig", computeSTRMSignature(r.strmSignKey(), q.Get("storage"), q.Get("pickcode"), q.Get("path"), uid, exp))
	u.RawQuery = q.Encode()
	return u.String()
}

func (r *Redir302) verifySTRMSignature(req *http.Request) (bool, string) {
	ok, uid, _ := r.verifySTRMSignatureWithPath(req)
	return ok, uid
}

func (r *Redir302) verifySTRMSignatureWithPath(req *http.Request) (bool, string, string) {
	if req == nil || req.URL == nil {
		return false, "", ""
	}
	q := req.URL.Query()
	sig := strings.TrimSpace(q.Get("sig"))
	expRaw := strings.TrimSpace(q.Get("exp"))
	if sig == "" || expRaw == "" {
		return false, "", ""
	}
	exp, err := strconv.ParseInt(expRaw, 10, 64)
	if err != nil || time.Now().Unix() > exp {
		return false, "", ""
	}
	uid := strings.TrimSpace(q.Get("uid"))
	storage := q.Get("storage")
	pickCode := q.Get("pickcode")
	rawPath := q.Get("path")
	key := r.strmSignKey()

	expected := computeSTRMSignature(key, storage, pickCode, rawPath, uid, exp)
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) == 1 {
		return true, uid, rawPath
	}
	// 部分播放器（如 LuxPlayer）跟跳 302 Location 时会对 query 中的 path 做二次百分号编码
	// （例如 %2F -> %252F）。仅当还原单层编码后的 path 精确命中同一 HMAC 签名时放行并返回规范化路径。
	if strings.Contains(rawPath, "%") {
		if unescaped, err := neturl.PathUnescape(rawPath); err == nil && unescaped != rawPath {
			expectedUnescaped := computeSTRMSignature(key, storage, pickCode, unescaped, uid, exp)
			if subtle.ConstantTimeCompare([]byte(sig), []byte(expectedUnescaped)) == 1 {
				return true, uid, unescaped
			}
		}
	}
	return false, "", ""
}

func (r *Redir302) authorizeSTRMRequest(ctx context.Context, req *http.Request) (bool, string) {
	ok, uid, _ := r.authorizeSTRMRequestWithPath(ctx, req)
	return ok, uid
}

func (r *Redir302) authorizeSTRMRequestWithPath(ctx context.Context, req *http.Request) (bool, string, string) {
	if ok, uid, normalizedPath := r.verifySTRMSignatureWithPath(req); ok {
		return true, uid, normalizedPath
	}
	if r.isDirectEmbyServerRequest(req) {
		return true, "", ""
	}
	if r.getEmbyURL() != "" {
		if ok, uid := r.verifyEmbyRequestAuth(ctx, req); ok {
			return true, uid, ""
		}
	}
	return false, "", ""
}

func redactURLForLog(u *neturl.URL) string {
	if u == nil {
		return ""
	}
	cp := *u
	q := cp.Query()
	changed := false
	for _, key := range []string{"api_key", "ApiKey", "apikey", "X-Emby-Token", "x-emby-token", "X-MediaBrowser-Token", "x-mediabrowser-token", "sig"} {
		if q.Has(key) {
			q.Set(key, "[REDACTED]")
			changed = true
		}
	}
	if changed {
		cp.RawQuery = q.Encode()
	}
	return cp.String()
}

func is115CookieHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(host, ".")
	for _, suffix := range []string{"115.com", "115cdn.com", "115cdn.net"} {
		if host == suffix || strings.HasSuffix(host, "."+suffix) {
			return true
		}
	}
	return false
}

func closeClientIdleConnections(c *http.Client) {
	if c == nil || c.Transport == nil {
		return
	}
	if closer, ok := c.Transport.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (r *Redir302) getEmbyURL() string {
	r.stateMu.RLock()
	v := r.EmbyURL
	r.stateMu.RUnlock()
	return v
}

func (r *Redir302) getAdditionalEmbyURLs() []string {
	r.stateMu.RLock()
	if len(r.additionalEmbyURLs) == 0 {
		r.stateMu.RUnlock()
		return nil
	}
	out := append([]string(nil), r.additionalEmbyURLs...)
	r.stateMu.RUnlock()
	return out
}

func (r *Redir302) getEmbyAPIKey() string {
	r.stateMu.RLock()
	v := r.EmbyAPIKey
	r.stateMu.RUnlock()
	return v
}

func (r *Redir302) getEmbyUserID() string {
	r.stateMu.RLock()
	v := r.EmbyUserID
	r.stateMu.RUnlock()
	return v
}

func (r *Redir302) setEmbyUserID(id string) {
	r.stateMu.Lock()
	r.EmbyUserID = id
	r.stateMu.Unlock()
}

func (r *Redir302) getStandardSTRMHost() string {
	r.stateMu.RLock()
	v := r.StandardSTRMHost
	r.stateMu.RUnlock()
	return v
}

func (r *Redir302) getPlaybackPreheat() bool {
	r.stateMu.RLock()
	v := r.PlaybackPreheat
	r.stateMu.RUnlock()
	return v
}

func (r *Redir302) getDetailPreheat() bool {
	r.stateMu.RLock()
	v := r.DetailPreheat
	r.stateMu.RUnlock()
	return v
}

func (r *Redir302) getDetailPreheatDelay() time.Duration {
	r.stateMu.RLock()
	ms := r.DetailPreheatDelayMs
	r.stateMu.RUnlock()
	if ms <= 0 {
		ms = 800
	}
	if ms < 100 {
		ms = 100
	}
	if ms > 30000 {
		ms = 30000
	}
	return time.Duration(ms) * time.Millisecond
}

func (r *Redir302) acquireProgressWorker() bool {
	r.progressSemOnce.Do(func() {
		r.progressSem = make(chan struct{}, maxAsyncProgressWorkers)
	})
	select {
	case r.progressSem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (r *Redir302) releaseProgressWorker() {
	if r.progressSem != nil {
		select {
		case <-r.progressSem:
		default:
		}
	}
}
