package gcfg

import (
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"syscall"
	"time"
)

var timeType = reflect.TypeOf(time.Time{})

type configFileSig struct {
	modTimeNano int64
	size        int64
	dev         uint64
	ino         uint64
}

type cachedConfigEntry struct {
	sig          configFileSig
	cfg          *Config
	lastStatNano int64
}

// readOnlyStatThrottleNS 限制 LoadReadOnly 对同一路径执行 os.Stat 的最小间隔。
// 进程内的 Save / Update 会立即调用 InvalidateCache 清除缓存，无需等待该窗口；
// 仅对外部进程直接改写文件的场景，最多延迟 500ms 感知。
const readOnlyStatThrottleNS = int64(500 * time.Millisecond)

var configSnapshotCache = struct {
	mu      sync.RWMutex
	entries map[string]cachedConfigEntry
}{
	entries: make(map[string]cachedConfigEntry, 4),
}

var refTypeCache sync.Map // map[reflect.Type]bool

func statConfigFile(path string) (configFileSig, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return configFileSig{}, err
	}
	sig := configFileSig{
		modTimeNano: fi.ModTime().UnixNano(),
		size:        fi.Size(),
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		sig.dev = uint64(st.Dev)
		sig.ino = uint64(st.Ino)
	}
	return sig, nil
}

// InvalidateCache removes cached config snapshot(s) for path (or all if path is empty).
func InvalidateCache(path string) {
	configSnapshotCache.mu.Lock()
	defer configSnapshotCache.mu.Unlock()
	if path == "" {
		clear(configSnapshotCache.entries)
		return
	}
	delete(configSnapshotCache.entries, filepath.Clean(path))
}

func loadCached(path string) (*Config, error) {
	cfg, err := loadCachedEntry(path, false)
	if err != nil {
		return nil, err
	}
	return cloneConfig(cfg), nil
}

// loadCachedReadOnly 返回缓存中的只读 *Config 快照，零反射深拷贝。
// 调用方禁止修改返回对象中的任何字段、切片或 map。
func loadCachedReadOnly(path string) (*Config, error) {
	return loadCachedEntry(path, true)
}

func loadCachedEntry(path string, throttleStat bool) (*Config, error) {
	cleanPath := filepath.Clean(path)
	nowNano := time.Now().UnixNano()

	if throttleStat {
		configSnapshotCache.mu.RLock()
		entry, ok := configSnapshotCache.entries[cleanPath]
		configSnapshotCache.mu.RUnlock()
		if ok && entry.cfg != nil && nowNano-entry.lastStatNano < readOnlyStatThrottleNS {
			return entry.cfg, nil
		}
	}

	sig, err := statConfigFile(cleanPath)
	if err != nil {
		return loadUncached(path)
	}

	configSnapshotCache.mu.RLock()
	entry, ok := configSnapshotCache.entries[cleanPath]
	configSnapshotCache.mu.RUnlock()
	if ok && entry.sig == sig && entry.cfg != nil {
		if throttleStat && nowNano-entry.lastStatNano >= readOnlyStatThrottleNS {
			configSnapshotCache.mu.Lock()
			if cur, exists := configSnapshotCache.entries[cleanPath]; exists && cur.sig == sig && cur.cfg != nil {
				cur.lastStatNano = nowNano
				configSnapshotCache.entries[cleanPath] = cur
			}
			configSnapshotCache.mu.Unlock()
		}
		return entry.cfg, nil
	}

	cfg, err := loadUncached(path)
	if err != nil {
		return nil, err
	}
	// Re-stat after reading to avoid caching stale metadata if file changed mid-read.
	if postSig, statErr := statConfigFile(cleanPath); statErr == nil && postSig == sig {
		configSnapshotCache.mu.Lock()
		configSnapshotCache.entries[cleanPath] = cachedConfigEntry{
			sig:          sig,
			cfg:          cfg,
			lastStatNano: nowNano,
		}
		configSnapshotCache.mu.Unlock()
	}
	return cfg, nil
}

func cloneConfig(src *Config) *Config {
	if src == nil {
		return nil
	}
	dst := new(Config)
	cloneInto(reflect.ValueOf(dst).Elem(), reflect.ValueOf(src).Elem())
	return dst
}

func typeContainsRefs(t reflect.Type) bool {
	if v, ok := refTypeCache.Load(t); ok {
		return v.(bool)
	}
	res := computeTypeContainsRefs(t, make(map[reflect.Type]bool))
	refTypeCache.Store(t, res)
	return res
}

func computeTypeContainsRefs(t reflect.Type, seen map[reflect.Type]bool) bool {
	if t == timeType {
		// time.Time holds an immutable shared *time.Location pointer; value-copying is safe and preserves it.
		return false
	}
	switch t.Kind() {
	case reflect.Ptr, reflect.Map, reflect.Slice, reflect.Interface, reflect.Chan, reflect.Func, reflect.UnsafePointer:
		return true
	case reflect.Array:
		return computeTypeContainsRefs(t.Elem(), seen)
	case reflect.Struct:
		if seen[t] {
			return false
		}
		seen[t] = true
		for i := 0; i < t.NumField(); i++ {
			if computeTypeContainsRefs(t.Field(i).Type, seen) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

func cloneInto(dst, src reflect.Value) {
	if !src.IsValid() {
		return
	}
	if !typeContainsRefs(src.Type()) {
		dst.Set(src)
		return
	}
	switch src.Kind() {
	case reflect.Ptr:
		if src.IsNil() {
			return
		}
		n := reflect.New(src.Type().Elem())
		cloneInto(n.Elem(), src.Elem())
		dst.Set(n)
	case reflect.Interface:
		if src.IsNil() {
			return
		}
		elem := src.Elem()
		if !typeContainsRefs(elem.Type()) {
			dst.Set(src)
			return
		}
		cp := reflect.New(elem.Type()).Elem()
		cloneInto(cp, elem)
		dst.Set(cp)
	case reflect.Slice:
		if src.IsNil() {
			return
		}
		n := src.Len()
		cp := reflect.MakeSlice(src.Type(), n, n)
		if !typeContainsRefs(src.Type().Elem()) {
			reflect.Copy(cp, src)
		} else {
			for i := 0; i < n; i++ {
				cloneInto(cp.Index(i), src.Index(i))
			}
		}
		dst.Set(cp)
	case reflect.Map:
		if src.IsNil() {
			return
		}
		cp := reflect.MakeMapWithSize(src.Type(), src.Len())
		iter := src.MapRange()
		elemHasRefs := typeContainsRefs(src.Type().Elem())
		for iter.Next() {
			k := iter.Key()
			v := iter.Value()
			if elemHasRefs {
				vCopy := reflect.New(v.Type()).Elem()
				cloneInto(vCopy, v)
				cp.SetMapIndex(k, vCopy)
			} else {
				cp.SetMapIndex(k, v)
			}
		}
		dst.Set(cp)
	case reflect.Struct:
		// Copy the entire struct first so unexported value fields (e.g. opaque stdlib types) are never zeroed.
		dst.Set(src)
		n := src.NumField()
		for i := 0; i < n; i++ {
			fDst := dst.Field(i)
			if !fDst.CanSet() || !typeContainsRefs(fDst.Type()) {
				continue
			}
			cloneInto(fDst, src.Field(i))
		}
	case reflect.Array:
		n := src.Len()
		for i := 0; i < n; i++ {
			cloneInto(dst.Index(i), src.Index(i))
		}
	default:
		dst.Set(src)
	}
}
