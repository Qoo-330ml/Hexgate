package server

import (
	"strings"
	"sync"

	"github.com/Qoo-330ml/Hexgate/internal/gcfg"
	"github.com/Qoo-330ml/Hexgate/internal/organizer"
)

type sharedTMDBKey struct {
	apiKey   string
	language string
	region   string
	proxy    string
}

var (
	sharedMetadataMu     sync.RWMutex
	sharedTMDBCurrentKey sharedTMDBKey
	sharedTMDBClient     *organizer.TMDBClient
	sharedTMDBProxyErr   error
	sharedDoubanClient   *organizer.DoubanClient
)

// getSharedTMDBClient returns a process-wide cached TMDBClient keyed by (apiKey, language, region, proxy)
// so cross-request search/detail caches stay warm and proxy transports are never leaked per request.
func getSharedTMDBClient(cfg *gcfg.Config) (*organizer.TMDBClient, error) {
	var key sharedTMDBKey
	if cfg != nil {
		key = sharedTMDBKey{
			apiKey:   strings.TrimSpace(cfg.Organizer.TMDBAPIKey),
			language: strings.TrimSpace(cfg.Organizer.Language),
			region:   strings.TrimSpace(cfg.Organizer.Region),
			proxy:    strings.TrimSpace(cfg.System.Proxy),
		}
	}

	sharedMetadataMu.RLock()
	if sharedTMDBClient != nil && sharedTMDBCurrentKey == key {
		cli, pErr := sharedTMDBClient, sharedTMDBProxyErr
		sharedMetadataMu.RUnlock()
		return cli, pErr
	}
	sharedMetadataMu.RUnlock()

	sharedMetadataMu.Lock()
	if sharedTMDBClient != nil && sharedTMDBCurrentKey == key {
		cli, pErr := sharedTMDBClient, sharedTMDBProxyErr
		sharedMetadataMu.Unlock()
		return cli, pErr
	}
	cli := organizer.NewTMDBClient(key.apiKey, key.language, key.region)
	pErr := cli.SetProxy(key.proxy)
	prev := sharedTMDBClient
	sharedTMDBClient = cli
	sharedTMDBCurrentKey = key
	sharedTMDBProxyErr = pErr
	sharedMetadataMu.Unlock()

	if prev != nil {
		prev.CloseIdleConnections()
	}
	return cli, pErr
}

// getSharedDoubanClient returns a process-wide cached DoubanClient sharing its 6h/1h in-memory TTL cache.
func getSharedDoubanClient() *organizer.DoubanClient {
	sharedMetadataMu.RLock()
	if sharedDoubanClient != nil {
		cli := sharedDoubanClient
		sharedMetadataMu.RUnlock()
		return cli
	}
	sharedMetadataMu.RUnlock()

	sharedMetadataMu.Lock()
	defer sharedMetadataMu.Unlock()
	if sharedDoubanClient == nil {
		sharedDoubanClient = organizer.NewDoubanClient()
	}
	return sharedDoubanClient
}

func resetSharedMetadataClients() {
	sharedMetadataMu.Lock()
	prev := sharedTMDBClient
	sharedTMDBClient = nil
	sharedTMDBCurrentKey = sharedTMDBKey{}
	sharedTMDBProxyErr = nil
	sharedDoubanClient = nil
	sharedMetadataMu.Unlock()
	if prev != nil {
		prev.CloseIdleConnections()
	}
}
