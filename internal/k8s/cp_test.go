package k8s

import (
	"archive/tar"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTarRoundTripAndPathTraversalGuard(t *testing.T) {
	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "hello.txt")
	if err := os.WriteFile(srcFile, []byte("hello ku"), 0o600); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := tarFromLocal(srcFile, &buf); err != nil {
		t.Fatalf("tarFromLocal: %v", err)
	}

	dstDir := t.TempDir()
	dstFile := filepath.Join(dstDir, "copied.txt")
	if err := untarToLocal(&buf, "hello.txt", dstFile); err != nil {
		t.Fatalf("untarToLocal: %v", err)
	}
	got, err := os.ReadFile(dstFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello ku" {
		t.Fatalf("copied content = %q, want %q", string(got), "hello ku")
	}

	// Verify zip-slip / path traversal entry is rejected.
	var bad bytes.Buffer
	tw := tar.NewWriter(&bad)
	_ = tw.WriteHeader(&tar.Header{Name: "../escape.txt", Mode: 0o600, Size: 3})
	_, _ = tw.Write([]byte("bad"))
	_ = tw.Close()

	err = untarToLocal(&bad, "escape.txt", filepath.Join(t.TempDir(), "out"))
	if err == nil || !strings.Contains(err.Error(), "unsafe tar entry") {
		t.Fatalf("expected unsafe tar entry error, got %v", err)
	}
}
