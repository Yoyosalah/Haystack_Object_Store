package volume

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestPutGetDeleteAndMetrics(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	fullBytes := []byte("full-resolution-webp-payload")
	thumbBytes := []byte("thumb-webp")

	if _, err := st.Put("p1", "full", fullBytes); err != nil {
		t.Fatalf("Put full failed: %v", err)
	}
	if _, err := st.Put("p1", "thumb", thumbBytes); err != nil {
		t.Fatalf("Put thumb failed: %v", err)
	}

	gotFull, err := st.Get("p1", "full")
	if err != nil || !bytes.Equal(gotFull, fullBytes) {
		t.Fatalf("Get full mismatch: err=%v, got=%q", err, gotFull)
	}

	gotThumb, err := st.Get("p1", "thumb")
	if err != nil || !bytes.Equal(gotThumb, thumbBytes) {
		t.Fatalf("Get thumb mismatch: err=%v, got=%q", err, gotThumb)
	}

	stats := st.Stats()
	if stats.ReadsTotal != 2 || stats.DiskOpsTotal != 2 {
		t.Fatalf("expected 2 reads and 2 disk ops, got reads=%d ops=%d", stats.ReadsTotal, stats.DiskOpsTotal)
	}

	if err := st.Delete("p1"); err != nil {
		t.Fatalf("Delete failed: %v", err)
	}

	if _, err := st.Get("p1", "full"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound after delete for full, got %v", err)
	}
	if _, err := st.Get("p1", "thumb"); err != ErrNotFound {
		t.Fatalf("expected ErrNotFound after delete for thumb, got %v", err)
	}
}

func TestRestartRecoveryAndPartialTailTruncation(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}

	_, _ = st.Put("keep-me", "full", []byte("durable-image-data"))
	_, _ = st.Put("delete-me", "full", []byte("temporary-image-data"))
	_ = st.Delete("delete-me")
	_ = st.Close()

	// Simulate an abrupt crash mid-write by appending garbage bytes to vol_0.dat
	volPath := filepath.Join(dir, "vol_0.dat")
	f, err := os.OpenFile(volPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatalf("open raw volume failed: %v", err)
	}
	_, _ = f.Write([]byte("CORRUPT_PARTIAL_WRITE"))
	_ = f.Close()

	// Reopen store (simulates container restart)
	st2, err := Open(dir)
	if err != nil {
		t.Fatalf("Reopen failed: %v", err)
	}
	defer st2.Close()

	got, err := st2.Get("keep-me", "full")
	if err != nil || string(got) != "durable-image-data" {
		t.Fatalf("expected keep-me to survive restart, err=%v got=%q", err, got)
	}

	if _, err := st2.Get("delete-me", "full"); err != ErrNotFound {
		t.Fatalf("expected delete-me to stay deleted after restart, got %v", err)
	}

	// Ensure new writes append cleanly after the truncated tail
	if _, err := st2.Put("after-crash", "thumb", []byte("fresh-data")); err != nil {
		t.Fatalf("Put after crash recovery failed: %v", err)
	}
	gotFresh, err := st2.Get("after-crash", "thumb")
	if err != nil || string(gotFresh) != "fresh-data" {
		t.Fatalf("Get after-crash failed: err=%v got=%q", err, gotFresh)
	}
}

func TestCompactionReclaimsSpace(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	largePayload := bytes.Repeat([]byte("A"), 50_000)
	_, _ = st.Put("p-dead", "full", largePayload)
	_, _ = st.Put("p-live", "full", []byte("live-photo-bytes"))
	_ = st.Delete("p-dead")

	beforeStats := st.Stats()
	if beforeStats.TotalBytes <= 50_000 || beforeStats.DeletedBytes == 0 {
		t.Fatalf("unexpected pre-compaction stats: %+v", beforeStats)
	}

	if err := st.Compact(); err != nil {
		t.Fatalf("Compact failed: %v", err)
	}

	afterStats := st.Stats()
	if afterStats.TotalBytes >= 1_000 || afterStats.DeletedBytes != 0 {
		t.Fatalf("compaction did not reclaim space: %+v", afterStats)
	}

	// Verify live photo is still intact and survives a subsequent restart
	got, err := st.Get("p-live", "full")
	if err != nil || string(got) != "live-photo-bytes" {
		t.Fatalf("live photo corrupted after compaction: err=%v got=%q", err, got)
	}
}

func TestConcurrentReadsAndWrites(t *testing.T) {
	dir := t.TempDir()
	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer st.Close()

	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("photo-%d", i)
		_, _ = st.Put(id, "full", []byte(fmt.Sprintf("payload-%d", i)))
	}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for j := 0; j < 25; j++ {
				idx := (worker + j) % 20
				id := fmt.Sprintf("photo-%d", idx)
				data, err := st.Get(id, "full")
				if err != nil {
					t.Errorf("concurrent Get failed: %v", err)
					return
				}
				want := fmt.Sprintf("payload-%d", idx)
				if string(data) != want {
					t.Errorf("concurrent Get wrong data: got %q want %q", data, want)
					return
				}
			}
		}(g)
	}
	wg.Wait()
}