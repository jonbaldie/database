package main

import (
	"archive/tar"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func totalBackupTarPayloadBytes(t *testing.T, archivePath string) int64 {
	t.Helper()
	file, err := os.Open(archivePath)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	reader := tar.NewReader(file)
	var total int64
	for {
		header, err := reader.Next()
		if err == io.EOF {
			return total
		}
		if err != nil {
			t.Fatal(err)
		}
		if header.FileInfo().Mode().IsRegular() {
			total += header.Size
		}
	}
}

func TestIssue651BackupArchiveEnforcesTotalExtractedSizeLimit(t *testing.T) {
	source := t.TempDir()
	writeInstanceFixture(t, source)
	archivePath := filepath.Join(t.TempDir(), "valid.tar")
	if err := createBackup(source, archivePath); err != nil {
		t.Fatalf("create valid backup: %v", err)
	}
	exactTotal := totalBackupTarPayloadBytes(t, archivePath)
	if exactTotal <= 0 {
		t.Fatalf("unexpected total tar payload bytes: %d", exactTotal)
	}

	previousLimit := maxBackupExtractBytes
	t.Cleanup(func() { maxBackupExtractBytes = previousLimit })

	// Exact limit (including manifest) must succeed.
	maxBackupExtractBytes = exactTotal
	okArchive, err := loadBackupArchive(archivePath)
	if err != nil {
		t.Fatalf("loadBackupArchive at exact limit (%d) failed: %v", exactTotal, err)
	}
	if err := okArchive.Close(); err != nil {
		t.Fatal(err)
	}

	// One byte below total (including manifest) must reject with size error.
	maxBackupExtractBytes = exactTotal - 1
	if _, err := loadBackupArchive(archivePath); err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
		t.Fatalf("loadBackupArchive 1 byte below limit err = %v, want size limit error", err)
	}

	destination := filepath.Join(t.TempDir(), "restored")
	result, code := operatorResultForTest(t, []string{
		"restore", "--backup", archivePath, "--data-directory", destination, "--result=json",
	})
	if code != 5 || result["exit_class"] != "invalid_artifact" {
		t.Fatalf("oversized restore = (code=%d, result=%#v), want code=5 invalid_artifact", code, result)
	}
	if _, err := os.Stat(destination); !os.IsNotExist(err) {
		t.Fatalf("oversized restore created target directory: %v", err)
	}
}
