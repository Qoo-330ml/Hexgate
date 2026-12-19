package dualdriver

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Qoo-330ml/Hexgate/internal/vfs"
	"github.com/Qoo-330ml/Hexgate/pkg/vfsplugin"
)

type typedActionStubDriver struct {
	stubVFSDriver
	payloadJSON []byte
	typedCalls  int
	legacyCalls int
}

func (s *typedActionStubDriver) ExecuteAction(_ context.Context, _ string, _ map[string]any) (*vfsplugin.ActionResponse, error) {
	s.legacyCalls++
	var resp vfsplugin.ActionResponse
	if err := json.Unmarshal(s.payloadJSON, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (s *typedActionStubDriver) ExecuteActionLong(ctx context.Context, actionID string, params map[string]any) (*vfsplugin.ActionResponse, error) {
	return s.ExecuteAction(ctx, actionID, params)
}

func (s *typedActionStubDriver) ExecuteActionInto(_ context.Context, _ string, _ map[string]any, out any) error {
	s.typedCalls++
	return json.Unmarshal(s.payloadJSON, out)
}

func (s *typedActionStubDriver) ExecuteActionLongInto(ctx context.Context, actionID string, params map[string]any, out any) error {
	return s.ExecuteActionInto(ctx, actionID, params, out)
}

func makeSampleTreeExportPayload(n int) []byte {
	entries := make([]vfsplugin.Entry, n)
	for i := 0; i < n; i++ {
		entries[i] = vfsplugin.Entry{
			ID:       fmt.Sprintf("fid-%d", i),
			ParentID: "pid-root",
			Name:     fmt.Sprintf("Show.S01E%03d.2160p.mkv", i),
			Path:     fmt.Sprintf("/Media/Show/Season 01/Show.S01E%03d.2160p.mkv", i),
			Size:     int64(1024*1024*500 + i),
			Ref:      fmt.Sprintf("pc%08d", i),
			Hash:     fmt.Sprintf("%040x", i+1),
		}
	}
	payload := map[string]any{
		"ok": true,
		"data": map[string]any{
			"entries": entries,
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func TestDualDriverTypedActionExportTreeAndFlatFiles(t *testing.T) {
	payload := makeSampleTreeExportPayload(32)
	stub := &typedActionStubDriver{
		stubVFSDriver: stubVFSDriver{kind: vfs.Kind115, name: "acc", driverType: "115"},
		payloadJSON:   payload,
	}
	d := NewVFSDriver(stub)

	entries, err := d.ExportStrmDirTreeEntriesWithType(context.Background(), "cid-1", "/Media", 30*time.Second, 4)
	if err != nil {
		t.Fatalf("ExportStrmDirTreeEntriesWithType error: %v", err)
	}
	if len(entries) != 32 {
		t.Fatalf("unexpected result: len=%d", len(entries))
	}
	if entries[0].Name != "Show.S01E000.2160p.mkv" || entries[31].PickCode != "pc00000031" {
		t.Fatalf("entry fields mismatch: first=%+v last=%+v", entries[0], entries[31])
	}
	if stub.typedCalls != 1 || stub.legacyCalls != 0 {
		t.Fatalf("expected direct typed decode path (typed=1, legacy=0), got typed=%d legacy=%d", stub.typedCalls, stub.legacyCalls)
	}

	files, truncated, err := d.ListFlatFilesWithPathsWithType(context.Background(), "cid-1", "/Media", 100, 4, nil)
	if err != nil {
		t.Fatalf("ListFlatFilesWithPathsWithType error: %v", err)
	}
	if len(files) != 32 || truncated {
		t.Fatalf("unexpected flat result: files=%d truncated=%v", len(files), truncated)
	}
	if stub.typedCalls != 2 || stub.legacyCalls != 0 {
		t.Fatalf("expected 2 typed calls, got typed=%d legacy=%d", stub.typedCalls, stub.legacyCalls)
	}
}

func BenchmarkDualDriver_DirectDecode_2000Entries(b *testing.B) {
	payload := makeSampleTreeExportPayload(2000)
	stub := &typedActionStubDriver{
		stubVFSDriver: stubVFSDriver{kind: vfs.Kind115, name: "acc", driverType: "115"},
		payloadJSON:   payload,
	}
	d := NewVFSDriver(stub)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		entries, err := d.ExportStrmDirTreeEntriesWithType(ctx, "cid-1", "/Media", 30*time.Second, 4)
		if err != nil || len(entries) != 2000 {
			b.Fatalf("direct decode failed: len=%d err=%v", len(entries), err)
		}
	}
}

func BenchmarkDualDriver_LegacyMapReencode_2000Entries(b *testing.B) {
	payload := makeSampleTreeExportPayload(2000)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var resp vfsplugin.ActionResponse
		if err := json.Unmarshal(payload, &resp); err != nil {
			b.Fatal(err)
		}
		raw, err := json.Marshal(resp.Data["entries"])
		if err != nil {
			b.Fatal(err)
		}
		var entries []vfsplugin.Entry
		if err := json.Unmarshal(raw, &entries); err != nil {
			b.Fatal(err)
		}
		if len(entries) != 2000 {
			b.Fatalf("legacy decode len=%d", len(entries))
		}
	}
}
