package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type guestFileRecord struct {
	DriverName string `json:"driver_name"`
	ParentPath string `json:"parent_path"`
	Path       string `json:"path"`
	FileID     string `json:"file_id"`
	ParentID   string `json:"parent_id,omitempty"`
	Name       string `json:"name"`
	IsDir      bool   `json:"is_dir,omitempty"`
	Size       int64  `json:"size"`
	ModifiedAt int64  `json:"modified_at"`
	PickCode   string `json:"pick_code,omitempty"`
	SHA1       string `json:"sha1,omitempty"`
	UpdatedAt  int64  `json:"updated_at"`
}

// stateStore maintains fast in-memory caches for path->pickcode mappings and
// transferred guest files, optionally persisting snapshots atomically inside stateDir.
type stateStore struct {
	mu            sync.RWMutex
	stateDir      string
	pathPickCodes map[string]string
	guestFiles    map[string]guestFileRecord
	dirtyPickCode bool
	dirtyGuest    bool
}

func newStateStore(stateDir string) *stateStore {
	s := &stateStore{
		pathPickCodes: make(map[string]string),
		guestFiles:    make(map[string]guestFileRecord),
	}
	s.SetStateDir(stateDir)
	return s
}

func (s *stateStore) SetStateDir(dir string) {
	dir = strings.TrimSpace(dir)
	s.mu.Lock()
	s.stateDir = dir
	s.mu.Unlock()
	if dir != "" {
		s.loadFromDisk()
	}
}

func (s *stateStore) loadFromDisk() {
	s.mu.RLock()
	dir := s.stateDir
	s.mu.RUnlock()
	if dir == "" {
		return
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "path_pickcode.json")); err == nil {
		var m map[string]string
		if json.Unmarshal(raw, &m) == nil && len(m) > 0 {
			s.mu.Lock()
			for k, v := range m {
				if k != "" && v != "" {
					s.pathPickCodes[k] = v
				}
			}
			s.mu.Unlock()
		}
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "guest_files.json")); err == nil {
		var m map[string]guestFileRecord
		if json.Unmarshal(raw, &m) == nil && len(m) > 0 {
			s.mu.Lock()
			for k, v := range m {
				if k != "" && v.FileID != "" {
					s.guestFiles[k] = v
				}
			}
			s.mu.Unlock()
		}
	}
}

func (s *stateStore) Flush() {
	if s == nil {
		return
	}
	s.mu.Lock()
	dir := s.stateDir
	if dir == "" {
		s.mu.Unlock()
		return
	}
	var pcSnap map[string]string
	if s.dirtyPickCode {
		pcSnap = make(map[string]string, len(s.pathPickCodes))
		for k, v := range s.pathPickCodes {
			pcSnap[k] = v
		}
		s.dirtyPickCode = false
	}
	var guestSnap map[string]guestFileRecord
	if s.dirtyGuest {
		guestSnap = make(map[string]guestFileRecord, len(s.guestFiles))
		for k, v := range s.guestFiles {
			guestSnap[k] = v
		}
		s.dirtyGuest = false
	}
	s.mu.Unlock()

	if pcSnap != nil {
		_ = writeAtomicJSON(filepath.Join(dir, "path_pickcode.json"), pcSnap)
	}
	if guestSnap != nil {
		_ = writeAtomicJSON(filepath.Join(dir, "guest_files.json"), guestSnap)
	}
}

func writeAtomicJSON(path string, payload any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *stateStore) GetPickCode(path string) (string, bool) {
	if s == nil || path == "" {
		return "", false
	}
	s.mu.RLock()
	pc, ok := s.pathPickCodes[path]
	s.mu.RUnlock()
	return pc, ok && pc != ""
}

func (s *stateStore) SetPickCode(path, pickCode string) {
	if s == nil || path == "" || pickCode == "" {
		return
	}
	s.mu.Lock()
	if s.pathPickCodes[path] != pickCode {
		s.pathPickCodes[path] = pickCode
		s.dirtyPickCode = true
	}
	s.mu.Unlock()
}

func (s *stateStore) SeedPickCodes(entries map[string]string) int {
	if s == nil || len(entries) == 0 {
		return 0
	}
	s.mu.Lock()
	added := 0
	for k, v := range entries {
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" || v == "" {
			continue
		}
		if s.pathPickCodes[k] != v {
			s.pathPickCodes[k] = v
			s.dirtyPickCode = true
			added++
		}
	}
	s.mu.Unlock()
	return added
}

func (s *stateStore) DumpPickCodes() map[string]string {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]string, len(s.pathPickCodes))
	for k, v := range s.pathPickCodes {
		out[k] = v
	}
	return out
}

func guestFileKey(driverName, path string) string {
	return driverName + "|" + clean115Path(path)
}

func (s *stateStore) UpsertGuestFile(rec guestFileRecord) {
	if s == nil || rec.DriverName == "" || rec.Path == "" || rec.FileID == "" {
		return
	}
	if rec.UpdatedAt <= 0 {
		rec.UpdatedAt = time.Now().Unix()
	}
	rec.ParentPath = clean115Path(rec.ParentPath)
	rec.Path = clean115Path(rec.Path)
	rec.SHA1 = strings.ToUpper(strings.TrimSpace(rec.SHA1))

	s.mu.Lock()
	s.guestFiles[guestFileKey(rec.DriverName, rec.Path)] = rec
	s.dirtyGuest = true
	s.mu.Unlock()
}

func (s *stateStore) ListGuestFilesUnderPath(driverName, targetDir string) []guestFileRecord {
	if s == nil || driverName == "" {
		return nil
	}
	cleanDir := clean115Path(targetDir)
	prefix := ""
	if cleanDir != "" && cleanDir != "." {
		prefix = cleanDir + "/"
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []guestFileRecord
	for _, rec := range s.guestFiles {
		if rec.DriverName != driverName || rec.IsDir {
			continue
		}
		if prefix == "" || strings.HasPrefix(rec.Path, prefix) || rec.ParentPath == cleanDir {
			out = append(out, rec)
		}
	}
	return out
}

func (s *stateStore) DeleteGuestFilesByIDs(driverName string, fileIDs []string) {
	if s == nil || driverName == "" || len(fileIDs) == 0 {
		return
	}
	idSet := make(map[string]struct{}, len(fileIDs))
	for _, id := range fileIDs {
		idSet[id] = struct{}{}
	}
	s.mu.Lock()
	for k, rec := range s.guestFiles {
		if rec.DriverName != driverName {
			continue
		}
		if _, ok := idSet[rec.FileID]; ok {
			delete(s.guestFiles, k)
			s.dirtyGuest = true
		}
	}
	s.mu.Unlock()
}
