package rough

import (
	"os"
	"path/filepath"
	"testing"
)

func TestDiffManifests(t *testing.T) {
	pre := []ManifestEntry{
		{Path: "keep.txt", SizeBytes: 10, MtimeNS: 100, SHA256: "aaa"},
		{Path: "mod.txt", SizeBytes: 10, MtimeNS: 100, SHA256: "bbb"},
		{Path: "del.txt", SizeBytes: 25, MtimeNS: 100, SHA256: "ccc"},
	}
	post := []ManifestEntry{
		{Path: "add.stl", SizeBytes: 500, MtimeNS: 200, SHA256: "ddd"},
		{Path: "keep.txt", SizeBytes: 10, MtimeNS: 100, SHA256: "aaa"},
		{Path: "mod.txt", SizeBytes: 12, MtimeNS: 200, SHA256: "eee"},
	}
	diffs := DiffManifests(pre, post)
	if len(diffs) != 3 {
		t.Fatalf("len(diffs) = %d, want 3: %+v", len(diffs), diffs)
	}
	if diffs[0].Path != "add.stl" || diffs[0].ChangeType != "added" {
		t.Fatalf("diffs[0] = %+v", diffs[0])
	}
	if diffs[1].Path != "del.txt" || diffs[1].ChangeType != "deleted" || diffs[1].OldSizeBytes != 25 {
		t.Fatalf("diffs[1] = %+v", diffs[1])
	}
	if diffs[2].Path != "mod.txt" || diffs[2].ChangeType != "modified" || diffs[2].OldSizeBytes != 10 {
		t.Fatalf("diffs[2] = %+v", diffs[2])
	}
}

func TestIsBinaryAndTruncateUTF8(t *testing.T) {
	if IsBinary([]byte("hello 日本語\n")) {
		t.Fatal("valid UTF-8 text detected as binary")
	}
	if !IsBinary([]byte("abc\x00def")) {
		t.Fatal("NUL byte not detected as binary")
	}
	if !IsBinary([]byte{0xff, 0xfe, 0x01}) {
		t.Fatal("invalid UTF-8 not detected as binary")
	}
	// Each Japanese char is 3 bytes in UTF-8.
	clipped, trunc := TruncateUTF8([]byte("あいう"), 5)
	if !trunc || string(clipped) != "あ" {
		t.Fatalf("TruncateUTF8 = (%q, %v), want (\"あ\", true)", string(clipped), trunc)
	}
}

func TestResultsStore_BlobsTraversalAndCleanup(t *testing.T) {
	base := t.TempDir()
	rs := NewResultsStore(base)
	rel := RunRelDir("rough-abc", 1)

	origBytes, trunc, err := rs.WriteOutput(rel, []byte("hello world"), 5)
	if err != nil || origBytes != 11 || !trunc {
		t.Fatalf("WriteOutput = (%d, %v, %v)", origBytes, trunc, err)
	}
	txt, avail, err := rs.ReadOutput(rel)
	if err != nil || !avail || txt != "hello" {
		t.Fatalf("ReadOutput = (%q, %v, %v)", txt, avail, err)
	}

	blob, err := rs.WriteFileBlob(rel, 0, "deadbeef1234567890", []byte("mesh data"))
	if err != nil {
		t.Fatalf("WriteFileBlob: %v", err)
	}
	data, err := rs.ReadFileBlob(rel, blob)
	if err != nil || string(data) != "mesh data" {
		t.Fatalf("ReadFileBlob = (%q, %v)", string(data), err)
	}

	// Path traversal must be rejected.
	if _, err := rs.ReadFileBlob(rel, "../output.txt"); err == nil {
		t.Fatal("expected error on path traversal blob name")
	}
	if _, _, err := rs.ReadOutput("../escape"); err == nil {
		t.Fatal("expected error on path traversal relDir")
	}

	// Pruning old runs keeps newest N.
	for seq := 2; seq <= 4; seq++ {
		if _, _, err := rs.WriteOutput(RunRelDir("rough-abc", seq), []byte("ok"), 100); err != nil {
			t.Fatal(err)
		}
	}
	if err := rs.PruneOldRuns("rough-abc", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base, "rough-abc", "run-1")); !os.IsNotExist(err) {
		t.Fatalf("expected run-1 pruned, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(base, "rough-abc", "run-4")); err != nil {
		t.Fatalf("expected run-4 kept, err=%v", err)
	}

	if err := rs.DeleteTaskResults("rough-abc"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base, "rough-abc")); !os.IsNotExist(err) {
		t.Fatalf("expected task dir removed, err=%v", err)
	}
}
