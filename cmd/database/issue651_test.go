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
	if maxBackupExtractBytes != 16<<30 {
		t.Fatalf("default maxBackupExtractBytes = %d, want %d", maxBackupExtractBytes, int64(16<<30))
	}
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

func TestIssue651BackupEntryHeaderValidationCases(t *testing.T) {
	reader := backupEntryReader{seen: map[string]bool{}}

	if _, isDir, err := reader.validateHeader(&tar.Header{Name: "rows", Typeflag: tar.TypeDir, Mode: 0o700}); err != nil || !isDir {
		t.Fatalf("directory header = (isDir=%t, err=%v), want (true, nil)", isDir, err)
	}
	if _, _, err := reader.validateHeader(&tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Mode: 0o777, Linkname: "/etc/passwd"}); err == nil {
		t.Fatal("symlink header accepted")
	}
	if _, _, err := reader.validateHeader(&tar.Header{Name: "../escape", Typeflag: tar.TypeReg, Mode: 0o600, Size: 1}); err == nil {
		t.Fatal("unsafe path header accepted")
	}
	if path, isDir, err := reader.validateHeader(&tar.Header{Name: "a.txt", Typeflag: tar.TypeReg, Mode: 0o600, Size: 4}); err != nil || isDir || path != "a.txt" {
		t.Fatalf("first regular header = (%q, %t, %v), want (a.txt, false, nil)", path, isDir, err)
	}
	if _, _, err := reader.validateHeader(&tar.Header{Name: "a.txt", Typeflag: tar.TypeReg, Mode: 0o600, Size: 4}); err == nil {
		t.Fatal("duplicate header accepted")
	}
}
