package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOutputAccumulatorSurvivesUnwritableTempDir guards Pi 1.6.1 #10585:
// when /tmp is full or unwritable, OutputAccumulator must keep the truncated
// tail output without crashing or exposing a broken FullOutputPath.
func TestOutputAccumulatorSurvivesUnwritableTempDir(t *testing.T) {
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMPDIR", blocker)

	acc := newOutputAccumulator(5, 64, "test-unwritable")
	chunk := []byte(strings.Repeat("line of output\n", 20))
	if err := acc.Append(chunk); err != nil {
		t.Fatalf("Append: %v", err)
	}
	acc.Finish()

	snap := acc.Snapshot(true)
	if !snap.Truncation.Truncated {
		t.Fatalf("expected truncated snapshot")
	}
	if snap.FullOutputPath != "" {
		t.Fatalf("expected empty FullOutputPath when temp dir is unwritable, got %q", snap.FullOutputPath)
	}
	if !strings.Contains(snap.Content, "line of output") {
		t.Fatalf("expected truncated tail output to be preserved, got %q", snap.Content)
	}
}

// TestOutputAccumulatorCapsTempFileSize guards Pi-Bolt 1.4.0:
// writeTempBytes stops writing once maxTempFileBytes is reached so runaway
// command output cannot fill /tmp.
func TestOutputAccumulatorCapsTempFileSize(t *testing.T) {
	acc := newOutputAccumulator(5, 32, "test-cap")
	defer func() {
		_ = acc.CloseTempFile()
		if acc.tempFilePath != "" {
			_ = os.Remove(acc.tempFilePath)
		}
	}()

	if err := acc.Append([]byte(strings.Repeat("a", 64))); err != nil {
		t.Fatal(err)
	}
	acc.mu.Lock()
	acc.tempFileBytes = maxTempFileBytes - 10
	acc.writeTempBytes([]byte("0123456789EXTRA_DROPPED"))
	capped := acc.tempFileCapped
	written := acc.tempFileBytes
	acc.mu.Unlock()

	if !capped {
		t.Fatalf("expected tempFileCapped to become true at maxTempFileBytes")
	}
	if written != maxTempFileBytes {
		t.Fatalf("tempFileBytes = %d, want %d", written, maxTempFileBytes)
	}
}

// TestOutputAccumulatorMidStreamWriteErrorClearsTempFile guards M1.6:
// on a mid-stream write failure (e.g. ENOSPC), the partial temp file is removed
// and tempFilePath is cleared so Snapshot/ReadFullOutput never lie about a truncated file.
func TestOutputAccumulatorMidStreamWriteErrorClearsTempFile(t *testing.T) {
	acc := newOutputAccumulator(5, 32, "test-midstream-err")
	if err := acc.Append([]byte(strings.Repeat("line\n", 20))); err != nil {
		t.Fatal(err)
	}
	acc.mu.Lock()
	partialPath := acc.tempFilePath
	if partialPath == "" || acc.tempFile == nil {
		acc.mu.Unlock()
		t.Fatal("expected temp file to be opened")
	}
	// Close underlying fd to force a write/flush error on subsequent chunks.
	_ = acc.tempFile.Close()
	acc.writeTempBytes([]byte(strings.Repeat("x", 8192)))
	acc.mu.Unlock()

	acc.Finish()
	snap := acc.Snapshot(true)
	if snap.FullOutputPath != "" {
		t.Fatalf("FullOutputPath = %q, want empty after mid-stream write error", snap.FullOutputPath)
	}
	if _, err := os.Stat(partialPath); !os.IsNotExist(err) {
		t.Fatalf("expected partial temp file %q to be removed, stat err=%v", partialPath, err)
	}
	full, err := acc.ReadFullOutput(1024)
	if err != nil {
		t.Fatalf("ReadFullOutput after mid-stream error failed: %v", err)
	}
	_ = full
	text, _ := formatShellOutput(snap, acc.LastLineBytes(), "")
	if !strings.Contains(text, "Full output unavailable") {
		t.Fatalf("expected notice to say Full output unavailable, got %q", text)
	}
}

// TestFormatShellOutputSurfacesTempFileCapped guards M1.6:
// when a command hits the 256 MiB temp-file cap, the truncation notice says so.
func TestFormatShellOutputSurfacesTempFileCapped(t *testing.T) {
	snap := OutputSnapshot{
		Content:        "tail",
		FullOutputPath: "/tmp/capped.log",
		TempFileCapped: true,
		Truncation: TruncationResult{
			Truncated:   true,
			TruncatedBy: "bytes",
			TotalLines:  100,
			OutputLines: 10,
			MaxBytes:    shellMaxBytes,
		},
	}
	text, _ := formatShellOutput(snap, 4, "")
	if !strings.Contains(text, "Full output: /tmp/capped.log (capped at 256MB)") {
		t.Fatalf("expected capped notice, got %q", text)
	}
}
