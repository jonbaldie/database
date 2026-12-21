package main

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jonbaldie/database/internal/catalog"
	"github.com/jonbaldie/database/internal/instance"
)

func TestBackupRestoreStreamsBeyondMemoryLimit(t *testing.T) {
	if os.Getenv("DATABASE_STREAM_BACKUP_HELPER") == "1" {
		runStreamingBackupHelper(t, os.Getenv("DATABASE_STREAM_BACKUP_ROOT"))
		return
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	command := exec.Command(executable, "-test.run=^TestBackupRestoreStreamsBeyondMemoryLimit$", "-test.v")
	command.Env = append(os.Environ(),
		"DATABASE_STREAM_BACKUP_HELPER=1",
		"DATABASE_STREAM_BACKUP_ROOT="+root,
		"GOMEMLIMIT=32MiB",
	)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("capped-memory helper failed: %v\n%s", err, output)
	}
}

func runStreamingBackupHelper(t *testing.T, root string) {
	t.Helper()
	const payloadSize = int64(96 * 1024 * 1024)
	source := filepath.Join(root, "source")
	if err := os.MkdirAll(source, 0o700); err != nil {
		t.Fatal(err)
	}
	writeInstanceFixture(t, source)
	payload := filepath.Join(source, "payload.bin")
	if err := os.WriteFile(payload, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(payload, payloadSize); err != nil {
		t.Fatal(err)
	}
	var peak atomic.Uint64
	done := make(chan struct{})
	go sampleHeapPeak(done, &peak)
	archive := filepath.Join(root, "instance.tar")
	if err := createBackup(source, archive); err != nil {
		close(done)
		t.Fatal(err)
	}
	destination := filepath.Join(root, "restored")
	if _, err := restoreBackup(archive, destination); err != nil {
		close(done)
		t.Fatal(err)
	}
	close(done)
	if info, err := os.Stat(filepath.Join(destination, "payload.bin")); err != nil || info.Size() != payloadSize {
		t.Fatalf("restored payload: info=%v err=%v", info, err)
	}
	if used := peak.Load(); used > 64*1024*1024 {
		t.Fatalf("peak heap = %d bytes, want at most 64 MiB", used)
	}
}

func sampleHeapPeak(done <-chan struct{}, peak *atomic.Uint64) {
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	for {
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		for current := peak.Load(); stats.HeapAlloc > current && !peak.CompareAndSwap(current, stats.HeapAlloc); current = peak.Load() {
		}
		select {
		case <-done:
			return
		case <-ticker.C:
		}
	}
}

func TestBackupRestoreWorkflowCreatesAndRestoresCompleteArtifactWithTerminalConfirmation(t *testing.T) {
	source := t.TempDir()
	writeBackupFixture(t, filepath.Join(source, "nested", "record.txt"), "preserved")
	writeInstanceFixture(t, source)
	writeBackupFixture(t, filepath.Join(source, ".database-state"), "running\n")
	archive := filepath.Join(t.TempDir(), "instance.tar")
	if err := createBackup(source, archive); err != nil {
		t.Fatalf("create offline fixture backup: %v", err)
	}
	assertOperatorSuccess(t, []string{"backup", "inspect", "--backup", archive}, "backup inspect")

	destination := filepath.Join(t.TempDir(), "restored")
	assertOperatorSuccess(t, []string{"restore", "--backup", archive, "--data-directory", destination}, "restore")
	contents, err := os.ReadFile(filepath.Join(destination, "nested", "record.txt"))
	if err != nil {
		t.Fatalf("read restored artifact: %v", err)
	}
	if got := string(contents); got != "preserved" {
		t.Fatalf("restored contents = %q, want preserved", got)
	}
	if _, err := os.Stat(filepath.Join(destination, ".database-state")); !os.IsNotExist(err) {
		t.Fatalf("restored runtime state marker: %v", err)
	}
	sourceMetadata, err := instance.Load(source)
	if err != nil {
		t.Fatalf("load source metadata: %v", err)
	}
	restoredMetadata, err := instance.Load(destination)
	if err != nil {
		t.Fatalf("load restored metadata: %v", err)
	}
	if restoredMetadata.InstanceID == sourceMetadata.InstanceID || restoredMetadata.SourceInstanceID != sourceMetadata.InstanceID || restoredMetadata.State != "stopped" {
		t.Fatalf("restored identity = %#v, source = %#v", restoredMetadata, sourceMetadata)
	}
}

func TestRestoreClassifiesUnusableBackupAsInvalidArtifact(t *testing.T) {
	source := t.TempDir()
	writeBackupFixture(t, filepath.Join(source, "record.txt"), "preserved")
	writeInstanceFixture(t, source)
	archive := filepath.Join(t.TempDir(), "instance.tar")
	if err := createBackup(source, archive); err != nil {
		t.Fatalf("create offline fixture backup: %v", err)
	}
	good, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name    string
		content []byte
	}{
		{name: "truncated", content: good[:100]},
		{name: "empty", content: nil},
		{name: "garbage", content: []byte("not-a-tar")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			backup := filepath.Join(t.TempDir(), tc.name+".tar")
			if err := os.WriteFile(backup, tc.content, 0o600); err != nil {
				t.Fatal(err)
			}
			destination := filepath.Join(t.TempDir(), "restored")
			args := []string{"restore", "--backup", backup, "--data-directory", destination, "--result=json"}
			result, code := operatorResultForTest(t, args)
			if code != 5 || result["exit_class"] != "invalid_artifact" {
				t.Fatalf("restore = %#v code=%d, want invalid_artifact/5", result, code)
			}
			inspect, inspectCode := operatorResultForTest(t, []string{"backup", "inspect", "--backup", backup, "--result=json"})
			if inspectCode != 5 || diagnosticCode(t, result) != diagnosticCode(t, inspect) {
				t.Fatalf("restore diagnostic %q, inspect %#v code=%d", diagnosticCode(t, result), inspect, inspectCode)
			}
			assertRestoreFailureFacts(t, result, false, false, "not_created")
			if _, err := os.Stat(destination); !os.IsNotExist(err) {
				t.Fatalf("target after unusable restore: %v", err)
			}
		})
	}
}

func TestRestorePreconditionReportsFailureFacts(t *testing.T) {
	source := t.TempDir()
	writeBackupFixture(t, filepath.Join(source, "record.txt"), "preserved")
	writeInstanceFixture(t, source)
	archive := filepath.Join(t.TempDir(), "instance.tar")
	if err := createBackup(source, archive); err != nil {
		t.Fatalf("create offline fixture backup: %v", err)
	}
	destination := t.TempDir()
	writeBackupFixture(t, filepath.Join(destination, "existing.txt"), "existing")
	result, code := operatorResultForTest(t, []string{"restore", "--backup", archive, "--data-directory", destination, "--result=json"})
	if code != 3 || result["exit_class"] != "precondition" {
		t.Fatalf("precondition restore = %#v code=%d", result, code)
	}
	assertRestoreFailureFacts(t, result, false, false, "left_unchanged")
	contents, err := os.ReadFile(filepath.Join(destination, "existing.txt"))
	if err != nil || string(contents) != "existing" {
		t.Fatalf("precondition target changed: %q %v", contents, err)
	}
}

func assertRestoreFailureFacts(t *testing.T, result map[string]any, cleanupRequired, outputUsable bool, targetState string) {
	t.Helper()
	details, ok := result["details"].(map[string]any)
	if !ok {
		t.Fatalf("details = %#v", result["details"])
	}
	if details["cleanup_required"] != cleanupRequired || details["output_usable"] != outputUsable || details["target_state"] != targetState {
		t.Fatalf("failure facts = %#v", details)
	}
}

func diagnosticCode(t *testing.T, result map[string]any) string {
	t.Helper()
	diagnostics, ok := result["diagnostics"].([]any)
	if !ok || len(diagnostics) == 0 {
		t.Fatalf("diagnostics = %#v", result["diagnostics"])
	}
	record, ok := diagnostics[0].(map[string]any)
	if !ok {
		t.Fatalf("diagnostic = %#v", diagnostics[0])
	}
	code, _ := record["code"].(string)
	return code
}

func TestRestoreRejectsNonEmptyDestination(t *testing.T) {
	source := t.TempDir()
	writeBackupFixture(t, filepath.Join(source, "record.txt"), "preserved")
	writeInstanceFixture(t, source)
	archive := filepath.Join(t.TempDir(), "instance.tar")
	if err := createBackup(source, archive); err != nil {
		t.Fatalf("create offline fixture backup: %v", err)
	}

	destination := t.TempDir()
	writeBackupFixture(t, filepath.Join(destination, "existing.txt"), "existing")
	assertOperatorFailure(t, []string{"restore", "--backup", archive, "--data-directory", destination}, "restore", "precondition", 3)
}

func TestBackupInspectRejectsInvalidArtifact(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "invalid.tar")
	writeBackupFixture(t, archive, "not a tar archive")

	assertOperatorFailure(t, []string{"backup", "inspect", "--backup", archive}, "backup inspect", "operation_failed", 1)
}

func TestBackupCreateAcceptsOnlineConnectionInputs(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "instance.tar")
	passwordFile := filepath.Join(t.TempDir(), "password")
	writeBackupFixture(t, passwordFile, "online-backup-secret")

	result, code := operatorResultForTest(t, []string{
		"backup", "create",
		"--address=127.0.0.1:1",
		"--account=admin",
		"--password-file", passwordFile,
		"--output", archive,
		"--result=json",
	})
	if result["exit_class"] == "invalid_input" {
		t.Fatalf("online backup inputs rejected as invalid_input: %#v", result)
	}
	if code != 4 || result["exit_class"] != "access" {
		t.Fatalf("unreachable address result = %#v code=%d, want access/4", result, code)
	}
	if _, err := os.Stat(archive); !os.IsNotExist(err) {
		t.Fatalf("failed online backup created artifact: %v", err)
	}
}

func TestBackupCreateRejectsOfflineDataDirectoryInput(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "instance.tar")
	source := t.TempDir()
	writeInstanceFixture(t, source)

	assertOperatorFailure(t, []string{
		"backup", "create",
		"--data-dir", source,
		"--output", archive,
		"--result=json",
	}, "backup create", "invalid_input", 2)
}

func TestBackupCreateRejectsExistingOutput(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "instance.tar")
	writeBackupFixture(t, archive, "existing")
	passwordFile := filepath.Join(t.TempDir(), "password")
	writeBackupFixture(t, passwordFile, "online-backup-secret")
	assertOperatorFailure(t, []string{
		"backup", "create",
		"--address=127.0.0.1:1",
		"--account=admin",
		"--password-file", passwordFile,
		"--output", archive,
		"--result=json",
	}, "backup create", "precondition", 3)
}

func TestBackupCreateRejectsMissingAccount(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "instance.tar")
	passwordFile := filepath.Join(t.TempDir(), "password")
	writeBackupFixture(t, passwordFile, "online-backup-secret")
	assertOperatorFailure(t, []string{
		"backup", "create",
		"--address=127.0.0.1:3306",
		"--password-file", passwordFile,
		"--output", archive,
		"--result=json",
	}, "backup create", "invalid_input", 2)
}

func TestRestoreRejectsUnsafeArtifact(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "unsafe.tar")
	writeUnsafeArchive(t, archive)

	assertOperatorFailure(t, []string{"restore", "--backup", archive, "--data-directory", filepath.Join(t.TempDir(), "restored")}, "restore", "operation_failed", 1)
}

func TestRestorePathContainment(t *testing.T) {
	baseDir := t.TempDir()
	rejected := []string{"..", "x/../..", "a/../..", "../a", "/abs", ".", ""}
	accepted := []struct {
		name string
		want string
	}{
		{name: "a/b", want: filepath.Join("a", "b")},
		{name: "a/./b", want: filepath.Join("a", "b")},
		{name: "..foo", want: "..foo"},
	}

	for _, dirCase := range []struct {
		label string
		dir   string
	}{
		{label: "non-empty-dir", dir: baseDir},
		{label: "empty-dir", dir: ""},
		{label: "root-dir", dir: string(filepath.Separator)},
	} {
		t.Run(dirCase.label, func(t *testing.T) {
			for _, name := range rejected {
				got, err := restorePath(dirCase.dir, name)
				if err == nil || err.Error() != "unsafe backup path" || got != "" {
					t.Fatalf("restorePath(%q, %q) = (%q, %v), want (\"\", unsafe backup path)", dirCase.dir, name, got, err)
				}
			}
			for _, tc := range accepted {
				want := tc.want
				if dirCase.dir != "" {
					want = filepath.Join(dirCase.dir, tc.want)
				}
				got, err := restorePath(dirCase.dir, tc.name)
				if err != nil || got != want {
					t.Fatalf("restorePath(%q, %q) = (%q, %v), want (%q, nil)", dirCase.dir, tc.name, got, err, want)
				}
			}
		})
	}

	if got, err := restorePath("..", ".."); err == nil || err.Error() != "unsafe backup path" || got != "" {
		t.Fatalf("restorePath(\"..\", \"..\") = (%q, %v), want (\"\", unsafe backup path)", got, err)
	}
}

func TestRestoreAndInspectRejectParentDirectoryEntries(t *testing.T) {
	source := t.TempDir()
	writeBackupFixture(t, filepath.Join(source, "record.txt"), "preserved")
	writeInstanceFixture(t, source)
	validArchive := filepath.Join(t.TempDir(), "valid.tar")
	if err := createBackup(source, validArchive); err != nil {
		t.Fatalf("create valid backup: %v", err)
	}

	cases := []struct {
		name   string
		header *tar.Header
		body   []byte
	}{
		{
			name:   "regular-file-parent",
			header: &tar.Header{Name: "..", Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len("outside"))},
			body:   []byte("outside"),
		},
		{
			name:   "directory-parent",
			header: &tar.Header{Name: "..", Typeflag: tar.TypeDir, Mode: 0o700},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			archive := filepath.Join(t.TempDir(), tc.name+".tar")
			writeArchiveWithLeadingEntry(t, archive, tc.header, tc.body, validArchive)

			tempRoot := t.TempDir()
			t.Setenv("TMPDIR", tempRoot)
			destParent := t.TempDir()
			destination := filepath.Join(destParent, "restored")

			restoreResult, restoreCode := operatorResultForTest(t, []string{
				"restore", "--backup", archive, "--data-directory", destination, "--result=json",
			})
			if restoreCode != 5 || restoreResult["exit_class"] != "invalid_artifact" {
				t.Fatalf("restore = (code=%d, result=%#v), want code=5 invalid_artifact", restoreCode, restoreResult)
			}
			restoreDiag, _ := restoreResult["diagnostic"].(string)
			if restoreDiag != "unsafe backup path" {
				t.Fatalf("restore diagnostic = %q, want %q", restoreDiag, "unsafe backup path")
			}
			if strings.Contains(restoreDiag, tempRoot) || strings.Contains(restoreDiag, ".database-backup-read-") || strings.Contains(restoreDiag, ".database-restore-") {
				t.Fatalf("restore diagnostic leaked staging path: %q", restoreDiag)
			}
			if entries, err := os.ReadDir(destParent); err != nil || len(entries) != 0 {
				t.Fatalf("destination parent after rejected restore: entries=%v err=%v", entries, err)
			}
			if entries, err := os.ReadDir(tempRoot); err != nil || len(entries) != 0 {
				t.Fatalf("temp root after rejected restore: entries=%v err=%v", entries, err)
			}

			inspectResult, inspectCode := operatorResultForTest(t, []string{
				"backup", "inspect", "--backup", archive, "--result=json",
			})
			if inspectCode != 5 || inspectResult["exit_class"] != "invalid_artifact" {
				t.Fatalf("backup inspect = (code=%d, result=%#v), want code=5 invalid_artifact", inspectCode, inspectResult)
			}
			if inspectDiag, _ := inspectResult["diagnostic"].(string); inspectDiag != "unsafe backup path" {
				t.Fatalf("backup inspect diagnostic = %q, want %q", inspectDiag, "unsafe backup path")
			}

			upgradeResult, upgradeCode := operatorResultForTest(t, []string{
				"upgrade", "--data-directory", source, "--backup", archive, "--target-version", "0.1.1", "--yes", "--result=json",
			})
			if upgradeCode != 3 || upgradeResult["exit_class"] != "precondition" {
				t.Fatalf("upgrade = (code=%d, result=%#v), want code=3 precondition", upgradeCode, upgradeResult)
			}
			upgradeDiag, _ := upgradeResult["diagnostic"].(string)
			if upgradeDiag != "invalid matching backup: unsafe backup path" {
				t.Fatalf("upgrade diagnostic = %q, want %q", upgradeDiag, "invalid matching backup: unsafe backup path")
			}
		})
	}
}

func TestRestoreRejectsMalformedArtifact(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "malformed.tar")
	writeBackupFixture(t, archive, "not a tar archive")

	assertOperatorFailure(t, []string{"restore", "--backup", archive, "--data-directory", filepath.Join(t.TempDir(), "restored")}, "restore", "operation_failed", 1)
}

func TestRestoreReportsExtractionFailure(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "conflicting.tar")
	writeExtractionFailureArchive(t, archive)
	destination := filepath.Join(t.TempDir(), "restored")

	assertOperatorFailure(t, []string{"restore", "--backup", archive, "--data-directory", destination}, "restore", "operation_failed", 1)
	if _, err := os.Stat(filepath.Join(destination, "entry")); !os.IsNotExist(err) {
		t.Fatalf("invalid restore left a usable entry: %v", err)
	}
}

func TestBackupWorkflowReportsDistinctTerminalOperationIdentities(t *testing.T) {
	source := t.TempDir()
	writeBackupFixture(t, filepath.Join(source, "record.txt"), "preserved")
	writeInstanceFixture(t, source)
	archive := filepath.Join(t.TempDir(), "instance.tar")
	if err := createBackup(source, archive); err != nil {
		t.Fatalf("create offline fixture backup: %v", err)
	}

	inspectFirst := assertOperatorSuccess(t, []string{"backup", "inspect", "--backup", archive}, "backup inspect")
	inspectSecond := assertOperatorSuccess(t, []string{"backup", "inspect", "--backup", archive}, "backup inspect")
	if inspectFirst["operation_id"] == inspectSecond["operation_id"] {
		t.Fatalf("workflow confirmations reused operation identity %q", inspectFirst["operation_id"])
	}
}

func TestRestoreMigratesLegacyEmptyCatalogAndRejectsWithoutCredential(t *testing.T) {
	legacySource := func(t *testing.T, withHash bool) (string, string) {
		source := t.TempDir()
		metadata := `{"schema":"database.instance/v1","instance_id":"source-instance","state":"stopped","admin_account":"admin"`
		if withHash {
			metadata += `,"password_hash":"legacy-hash"`
		}
		metadata += `}`
		writeBackupFixture(t, filepath.Join(source, "instance.json"), metadata)
		writeBackupFixture(t, filepath.Join(source, "catalog.json"), `{"namespaces":{}}`)
		archive := filepath.Join(t.TempDir(), "legacy.tar")
		if err := createBackup(source, archive); err != nil {
			t.Fatalf("create legacy fixture backup: %v", err)
		}
		return archive, archive
	}
	archive, _ := legacySource(t, true)
	destination := filepath.Join(t.TempDir(), "restored")
	assertOperatorSuccess(t, []string{"restore", "--backup", archive, "--data-directory", destination}, "restore")
	store, err := catalog.Open(destination)
	if err != nil {
		t.Fatalf("open restored catalog: %v", err)
	}
	admin, found := store.Account("admin")
	if !found || admin.PasswordHash != "legacy-hash" {
		t.Fatalf("restored administrator = %#v, found=%t; want migrated legacy credential", admin, found)
	}
	storedMetadata, err := os.ReadFile(filepath.Join(destination, "instance.json"))
	if err != nil || bytes.Contains(storedMetadata, []byte("password_hash")) {
		t.Fatalf("restored metadata retains legacy credential: %q, %v", storedMetadata, err)
	}

	broken, _ := legacySource(t, false)
	blocked := filepath.Join(t.TempDir(), "blocked")
	assertOperatorFailure(t, []string{"restore", "--backup", broken, "--data-directory", blocked}, "restore", "operation_failed", 1)
	if _, err := os.Stat(blocked); !os.IsNotExist(err) {
		t.Fatalf("failed restore created target: %v", err)
	}
}

func TestValidateBackupFilesAndMetadataBoundaries(t *testing.T) {
	writeInstance := func(t *testing.T, contents string) map[string]storedBackupFile {
		directory := t.TempDir()
		writeBackupFixture(t, filepath.Join(directory, "instance.json"), contents)
		writeBackupFixture(t, filepath.Join(directory, "catalog.json"), `{"namespaces":{}}`)
		return map[string]storedBackupFile{
			"instance.json": {path: filepath.Join(directory, "instance.json")},
			"catalog.json":  {path: filepath.Join(directory, "catalog.json")},
		}
	}
	valid := `{"schema":"database.instance/v1","instance_id":"source","state":"stopped","admin_account":"admin"}`
	if err := validateDurableBackupFiles("source", "", writeInstance(t, valid)); err != nil {
		t.Fatalf("valid backup files: %v", err)
	}
	for _, test := range []struct{ name, contents, sourceID string }{
		{"schema", `{"schema":"other","instance_id":"source","admin_account":"admin"}`, "source"},
		{"identity", `{"schema":"database.instance/v1","instance_id":"other","admin_account":"admin"}`, "source"},
		{"account", `{"schema":"database.instance/v1","instance_id":"source"}`, "source"},
		{"missing", "", "source"},
	} {
		t.Run(test.name, func(t *testing.T) {
			files := writeInstance(t, test.contents)
			if test.name == "missing" {
				if err := os.Remove(files["instance.json"].path); err != nil {
					t.Fatal(err)
				}
			}
			if err := validateDurableBackupFiles(test.sourceID, "", files); err == nil {
				t.Fatalf("validateDurableBackupFiles accepted %s", test.name)
			}
		})
	}
	current := instance.Metadata{InstanceID: "source", AdminAccount: "admin"}
	backup := instance.Metadata{InstanceID: "source", AdminAccount: "admin"}
	if err := validateBackupMetadata(backup, current, true); err != nil {
		t.Fatalf("matching backup metadata: %v", err)
	}
	for _, test := range []struct {
		name   string
		backup instance.Metadata
	}{
		{"identity", instance.Metadata{InstanceID: "other", AdminAccount: "admin"}},
		{"account", instance.Metadata{InstanceID: "source", AdminAccount: "other"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := validateBackupMetadata(test.backup, current, true); err == nil {
				t.Fatalf("validateBackupMetadata accepted different %s", test.name)
			}
		})
	}
}

func TestPopulateAndValidateRestoreBranches(t *testing.T) {
	staging := t.TempDir()
	catalogPath := filepath.Join(t.TempDir(), "catalog.json")
	writeBackupFixture(t, catalogPath, `{"namespaces":{}}`)
	files := map[string]storedBackupFile{"catalog.json": {path: catalogPath}, "instance.json": {}}
	valid := []byte(`{"schema":"database.instance/v1","instance_id":"source","state":"stopped","admin_account":"admin"}`)
	if err := populateAndValidateRestore(staging, files, []byte("{}"), ""); err == nil || !bytes.Contains([]byte(err.Error()), []byte("restored instance validation failed")) {
		t.Fatalf("invalid metadata error = %v", err)
	}
	writeBackupFixture(t, catalogPath, `{"namespaces":`)
	if err := populateAndValidateRestore(t.TempDir(), files, valid, ""); err == nil || !bytes.Contains([]byte(err.Error()), []byte("restored catalog validation failed")) {
		t.Fatalf("invalid catalog error = %v", err)
	}
	writeBackupFixture(t, catalogPath, `{"namespaces":{}}`)
	if err := populateAndValidateRestore(t.TempDir(), files, valid, ""); err == nil || !bytes.Contains([]byte(err.Error()), []byte("restored catalog has no accounts or legacy administrator credential")) {
		t.Fatalf("empty catalog without credential error = %v", err)
	}
	if err := populateAndValidateRestore(t.TempDir(), files, valid, "legacy-hash"); err != nil {
		t.Fatalf("legacy migration: %v", err)
	}
}

func TestUpgradeWorkflowRequiresMatchingBackupAndCompletesForwardOnly(t *testing.T) {
	source := t.TempDir()
	writeBackupFixture(t, filepath.Join(source, "record.txt"), "preserved")
	writeInstanceFixture(t, source)
	archive := filepath.Join(t.TempDir(), "instance.tar")
	if err := createBackup(source, archive); err != nil {
		t.Fatalf("create offline fixture backup: %v", err)
	}

	assertOperatorSuccess(t, []string{"upgrade", "--data-directory", source, "--backup", archive, "--target-version", "0.1.1", "--yes"}, "upgrade")
	metadata, err := instance.Load(source)
	if err != nil {
		t.Fatal(err)
	}
	if metadata.DataVersion != "0.1.1" || metadata.State != "stopped" {
		t.Fatalf("upgraded metadata = %#v", metadata)
	}
	if _, err := os.Stat(filepath.Join(source, instance.UpgradeIncompleteMarker)); !os.IsNotExist(err) {
		t.Fatalf("upgrade marker remains: %v", err)
	}
}

func TestUpgradeRejectsChangedSourceAndUnsupportedWorkflows(t *testing.T) {
	source := t.TempDir()
	writeBackupFixture(t, filepath.Join(source, "record.txt"), "before")
	writeInstanceFixture(t, source)
	archive := filepath.Join(t.TempDir(), "instance.tar")
	if err := createBackup(source, archive); err != nil {
		t.Fatalf("create offline fixture backup: %v", err)
	}
	writeBackupFixture(t, filepath.Join(source, "record.txt"), "after")

	assertOperatorFailure(t, []string{"upgrade", "--data-directory", source, "--backup", archive, "--target-version", "0.1.1", "--yes"}, "upgrade", "precondition", 3)
	assertOperatorFailure(t, []string{"upgrade", "--data-directory", source, "--backup", archive, "--target-version", "0.1.1", "--yes", "--rolling"}, "upgrade", "precondition", 3)
	assertOperatorFailure(t, []string{"upgrade", "--data-directory", source, "--backup", archive, "--target-version", "0.1.1"}, "upgrade", "invalid_input", 2)
}

func TestUpgradeResumesOnlyTheMarkedTarget(t *testing.T) {
	source := t.TempDir()
	writeBackupFixture(t, filepath.Join(source, "record.txt"), "preserved")
	writeInstanceFixture(t, source)
	archive := filepath.Join(t.TempDir(), "instance.tar")
	if err := createBackup(source, archive); err != nil {
		t.Fatalf("create offline fixture backup: %v", err)
	}
	metadata, err := instance.Load(source)
	if err != nil {
		t.Fatal(err)
	}
	metadata.State = "upgrade-incomplete"
	metadataBytes, err := json.Marshal(metadata)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "instance.json"), metadataBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	marker := upgradeMarker{Schema: upgradeMarkerSchema, TargetVersion: "0.1.1", SourceInstanceID: metadata.InstanceID, StartedAt: "2026-07-31T00:00:00Z"}
	markerBytes, err := json.Marshal(marker)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, instance.UpgradeIncompleteMarker), markerBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	assertOperatorFailure(t, []string{"upgrade", "--data-directory", source, "--backup", archive, "--target-version", "0.1.2", "--yes"}, "upgrade", "precondition", 3)
	assertOperatorSuccess(t, []string{"upgrade", "--data-directory", source, "--backup", archive, "--target-version", "0.1.1", "--yes"}, "upgrade")
}

func assertOperatorSuccess(t *testing.T, args []string, operation string) map[string]any {
	t.Helper()
	result, code := operatorResultForTest(t, args)
	if code != 0 {
		t.Fatalf("%v exit code = %d, result = %#v", args, code, result)
	}
	if result["operation"] != operation || result["success"] != true || result["exit_class"] != "success" {
		t.Fatalf("%v result = %#v", args, result)
	}
	return result
}

func assertOperatorFailure(t *testing.T, args []string, operation, exitClass string, code int) {
	t.Helper()
	result, gotCode := operatorResultForTest(t, args)
	if gotCode != code {
		t.Fatalf("%v exit code = %d, want %d; result = %#v", args, gotCode, code, result)
	}
	if result["operation"] != operation || result["success"] != false || result["exit_class"] != exitClass {
		t.Fatalf("%v result = %#v", args, result)
	}
}

func operatorResultForTest(t *testing.T, args []string) (map[string]any, int) {
	t.Helper()
	var stdout bytes.Buffer
	code := run(args, &stdout, &bytes.Buffer{})
	var result map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatalf("%v result is not JSON: %v; output=%q", args, err, stdout.String())
	}
	if result["schema"] != "database.operator.result/v1" || result["operation_id"] == "" {
		t.Fatalf("%v lacks operation identity: %#v", args, result)
	}
	return result, code
}

func writeArchiveWithLeadingEntry(t *testing.T, path string, leading *tar.Header, body []byte, baseArchive string) {
	t.Helper()
	output, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	writer := tar.NewWriter(output)
	if err := writer.WriteHeader(leading); err != nil {
		t.Fatalf("write leading header: %v", err)
	}
	if len(body) > 0 {
		if _, err := writer.Write(body); err != nil {
			t.Fatalf("write leading body: %v", err)
		}
	}
	input, err := os.Open(baseArchive)
	if err != nil {
		t.Fatalf("open base archive: %v", err)
	}
	reader := tar.NewReader(input)
	for {
		header, err := reader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read base archive: %v", err)
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatalf("copy header: %v", err)
		}
		if _, err := io.Copy(writer, reader); err != nil {
			t.Fatalf("copy payload: %v", err)
		}
	}
	if err := input.Close(); err != nil {
		t.Fatalf("close base archive: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close tar writer: %v", err)
	}
	if err := output.Close(); err != nil {
		t.Fatalf("close archive file: %v", err)
	}
}

func writeUnsafeArchive(t *testing.T, path string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	archive := tar.NewWriter(file)
	if err := archive.WriteHeader(&tar.Header{Name: "../outside", Mode: 0o600, Size: int64(len("unsafe"))}); err != nil {
		t.Fatalf("write archive header: %v", err)
	}
	if _, err := archive.Write([]byte("unsafe")); err != nil {
		t.Fatalf("write archive contents: %v", err)
	}
	if err := archive.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close archive file: %v", err)
	}
}

func writeExtractionFailureArchive(t *testing.T, path string) {
	t.Helper()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("open archive: %v", err)
	}
	archive := tar.NewWriter(file)
	writeArchiveEntry(t, archive, "entry", "file")
	writeArchiveEntry(t, archive, "entry/nested", "conflict")
	if err := archive.Close(); err != nil {
		t.Fatalf("close archive: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("close archive file: %v", err)
	}
}

func writeArchiveEntry(t *testing.T, archive *tar.Writer, name, contents string) {
	t.Helper()
	if err := archive.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(contents))}); err != nil {
		t.Fatalf("write archive header: %v", err)
	}
	if _, err := archive.Write([]byte(contents)); err != nil {
		t.Fatalf("write archive contents: %v", err)
	}
}

func writeBackupFixture(t *testing.T, path, contents string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("make fixture directory: %v", err)
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}
}

func writeInstanceFixture(t *testing.T, directory string) {
	t.Helper()
	metadata := `{"schema":"database.instance/v1","instance_id":"source-instance","state":"stopped","admin_account":"admin"}`
	if err := os.WriteFile(filepath.Join(directory, "instance.json"), []byte(metadata), 0o600); err != nil {
		t.Fatalf("write instance metadata: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "catalog.json"), []byte(`{"namespaces":{},"accounts":{"admin":{"name":"admin","password_hash":"password-hash","grants":[{"privilege":"ACCOUNT_MANAGER"},{"privilege":"NAMESPACE_MANAGER"},{"privilege":"OPERATIONAL_OBSERVATION"},{"privilege":"OPERATIONAL_CONTROL"}]}}}`), 0o600); err != nil {
		t.Fatalf("write catalog: %v", err)
	}
}
