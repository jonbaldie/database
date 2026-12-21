package main

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/jonbaldie/database/internal/buildinfo"
	"github.com/jonbaldie/database/internal/catalog"
	"github.com/jonbaldie/database/internal/instance"
)

const (
	backupManifestPath = "backup.json"
	backupSchema       = "database.backup/v1"
)

var maxBackupExtractBytes int64 = 16 << 30

type backupManifest struct {
	Schema            string       `json:"schema"`
	BackupVersion     string       `json:"backup_version"`
	DataCompatibility string       `json:"data_compatibility"`
	DataVersion       string       `json:"data_version,omitempty"`
	SourceInstanceID  string       `json:"source_instance_id"`
	CreatedAt         string       `json:"created_at"`
	Complete          bool         `json:"complete"`
	Files             []backupFile `json:"files"`
}

type backupFile struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type backupArchive struct {
	manifest  backupManifest
	files     map[string]storedBackupFile
	directory string
}

type storedBackupFile struct {
	path   string
	size   int64
	sha256 string
}

type sourceBackupFile struct {
	backupFile
	source string
}

type backupArtifactError struct {
	err error
}

func (e *backupArtifactError) Error() string { return e.err.Error() }

func (e *backupArtifactError) Unwrap() error { return e.err }

type restoreDestinationError struct {
	message string
}

func (e *restoreDestinationError) Error() string { return e.message }

type restoreCleanupError struct {
	err error
}

func (e *restoreCleanupError) Error() string { return e.err.Error() }

func (e *restoreCleanupError) Unwrap() error { return e.err }

func backupReadError(err error) error {
	if err == nil || isFilesystemError(err) {
		return err
	}
	var artifact *backupArtifactError
	if errors.As(err, &artifact) {
		return err
	}
	return &backupArtifactError{err: err}
}

func isFilesystemError(err error) bool {
	var pathErr *os.PathError
	return errors.As(err, &pathErr)
}

func destinationNotEmpty() error {
	return &restoreDestinationError{message: "restore destination must be new or empty"}
}

func backupRestoreCommand(args []string, stdout, stderr io.Writer) int {
	operation := operatorName(args)
	output, filtered, err := parseCommandOutput(args)
	if err != nil {
		return newOperationReporter(operation, commandOutput{result: "json", progress: "none"}, stdout, stderr).failure("invalid_input", "", err.Error(), nil)
	}
	// Keep the original machine-readable output for callers that did not opt
	// into the v1 human default. Explicit --result always wins.
	if !output.resultSet && !output.formatSet && !output.progressSet {
		output.result = "json"
		output.legacy = true
	}
	reporter := newOperationReporter(operation, output, stdout, stderr)
	details, err, exitClass := executeBackupRestore(filtered, reporter)
	if err != nil {
		if legacyInvalidArtifact(reporter, operation, exitClass) {
			exitClass = "operation_failed"
		}
		return reporter.failure(exitClass, "", err.Error(), details)
	}
	return reporter.success(details)
}

func legacyInvalidArtifact(reporter *operationReporter, operation, exitClass string) bool {
	if !reporter.output.legacy || exitClass != "invalid_artifact" {
		return false
	}
	return operation == "restore" || strings.HasPrefix(operation, "backup inspect")
}

func executeBackupRestore(args []string, reporter *operationReporter) (map[string]any, error, string) {
	if len(args) == 0 {
		return nil, errors.New("backup or restore requires an operation"), "invalid_input"
	}
	if args[0] == "restore" {
		reportBackupRestoreProgress(reporter, "restore")
		details, err, exitClass := restoreCommand(args[1:])
		return details, err, exitClass
	}
	details, err, exitClass := backupCommand(args[1:], reporter)
	if err != nil && len(args) > 1 && args[1] == "inspect" && exitClass == "operation_failed" {
		exitClass = "invalid_artifact"
	}
	return details, err, exitClass
}

func reportBackupRestoreProgress(reporter *operationReporter, operation string) {
	progress := map[string][]string{
		"backup inspect": {"reading", "validating"},
		"restore":        {"preflight", "restoring", "validating"},
	}[operation]
	for _, phase := range progress {
		reporter.progress(phase)
	}
}

func backupCommand(args []string, reporter *operationReporter) (map[string]any, error, string) {
	if len(args) == 0 {
		return nil, errors.New("backup requires create or inspect"), "invalid_input"
	}
	if args[0] == "create" {
		return backupCreateCommand(args[1:], reporter)
	}
	if args[0] == "inspect" {
		reportBackupRestoreProgress(reporter, "backup inspect")
		details, err, exitClass := backupInspectCommand(args[1:])
		return details, err, exitClass
	}
	return nil, fmt.Errorf("unsupported backup operation %q", args[0]), "invalid_input"
}

func backupCreateCommand(args []string, reporter *operationReporter) (map[string]any, error, string) {
	request, remaining, err := parseOnlineConnectionRequest(args)
	if err != nil {
		return nil, err, "invalid_input"
	}
	options, err := operatorOptions(remaining, "--output")
	if err != nil {
		return nil, err, "invalid_input"
	}
	if options["--output"] == "" {
		return nil, errors.New("backup create requires --output"), "invalid_input"
	}
	return createOnlineBackup(request, options["--output"], reporter)
}

func backupInspectCommand(args []string) (map[string]any, error, string) {
	options, err := operatorOptions(args, "--input", "--backup")
	if err != nil {
		return nil, err, "invalid_input"
	}
	if options["--input"] != "" && options["--backup"] != "" {
		return nil, errors.New("backup inspect input may be specified once"), "invalid_input"
	}
	if options["--input"] == "" {
		options["--input"] = options["--backup"]
	}
	if options["--input"] == "" {
		return nil, errors.New("backup inspect requires --backup"), "invalid_input"
	}
	details, err := inspectBackup(options["--input"])
	if err != nil {
		return nil, err, "operation_failed"
	}
	return details, nil, "success"
}

func restoreCommand(args []string) (map[string]any, error, string) {
	options, err := operatorOptions(args, "--input", "--backup", "--data-dir", "--data-directory")
	if err != nil {
		return nil, err, "invalid_input"
	}
	if err := normalizeRestoreOptions(options); err != nil {
		return nil, err, "invalid_input"
	}
	directory := options["--data-dir"]
	details, err := restoreBackup(options["--input"], directory)
	if err != nil {
		return restoreFailureDetails(directory, err), err, restoreExitClass(err)
	}
	return details, nil, "success"
}

func restoreExitClass(err error) string {
	var destination *restoreDestinationError
	if errors.As(err, &destination) {
		return "precondition"
	}
	var artifact *backupArtifactError
	if errors.As(err, &artifact) {
		return "invalid_artifact"
	}
	return "operation_failed"
}

func restoreFailureDetails(directory string, err error) map[string]any {
	var cleanup *restoreCleanupError
	return map[string]any{
		"cleanup_required": errors.As(err, &cleanup),
		"output_usable":    false,
		"target_state":     restoreTargetState(directory),
	}
}

func restoreTargetState(directory string) string {
	if directory == "" {
		return "not_created"
	}
	if _, err := os.Stat(directory); errors.Is(err, os.ErrNotExist) {
		return "not_created"
	}
	return "left_unchanged"
}

func normalizeRestoreOptions(options map[string]string) error {
	if options["--input"] != "" && options["--backup"] != "" {
		return errors.New("restore backup may be specified once")
	}
	if options["--data-dir"] != "" && options["--data-directory"] != "" {
		return errors.New("restore data directory may be specified once")
	}
	if options["--input"] == "" {
		options["--input"] = options["--backup"]
	}
	if options["--data-dir"] == "" {
		options["--data-dir"] = options["--data-directory"]
	}
	if options["--input"] == "" || options["--data-dir"] == "" {
		return errors.New("restore requires --input and --data-dir")
	}
	return nil
}

func createBackup(directory, output string) error {
	if err := verifyBackupSource(directory); err != nil {
		return err
	}
	if err := rejectPathOverlap(directory, output); err != nil {
		return err
	}
	files, metadata, err := captureBackupSource(directory)
	if err != nil {
		return err
	}
	manifest := makeSourceBackupManifest(metadata, files)
	return writeSourceBackupArchive(output, manifest, files)
}

func verifyBackupSource(directory string) error {
	if directory == "" {
		return errors.New("backup create requires --data-dir and --output")
	}
	info, err := os.Stat(directory)
	if err != nil || !info.IsDir() {
		return errors.New("data directory does not exist")
	}
	return nil
}

func captureBackupSource(directory string) ([]sourceBackupFile, instance.Metadata, error) {
	metadata, err := instance.Load(directory)
	if err != nil {
		return nil, instance.Metadata{}, fmt.Errorf("invalid source instance: %w", err)
	}
	if _, err := os.Stat(filepath.Join(directory, "catalog.json")); err != nil {
		return nil, instance.Metadata{}, fmt.Errorf("invalid source catalog: %w", err)
	}
	if err := catalog.Verify(directory); err != nil {
		return nil, instance.Metadata{}, fmt.Errorf("invalid source catalog: %w", err)
	}
	files, err := readSourceFiles(directory)
	if err != nil {
		return nil, instance.Metadata{}, err
	}
	paths := make(map[string]bool, len(files))
	for _, file := range files {
		paths[file.Path] = true
	}
	if !paths["instance.json"] {
		return nil, instance.Metadata{}, errors.New("source instance metadata is missing")
	}
	if !paths["catalog.json"] {
		return nil, instance.Metadata{}, errors.New("source catalog is missing")
	}
	return files, metadata, nil
}

func readSourceFiles(directory string) ([]sourceBackupFile, error) {
	collector := sourceFileCollector{directory: directory}
	err := filepath.Walk(directory, collector.visit)
	return collector.files, err
}

type sourceFileCollector struct {
	directory string
	files     []sourceBackupFile
}

func (collector *sourceFileCollector) visit(path string, info os.FileInfo, walkErr error) error {
	if walkErr != nil {
		return walkErr
	}
	if path == collector.directory {
		return nil
	}
	relative, err := filepath.Rel(collector.directory, path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		if runtimeSourcePath(filepath.ToSlash(relative)) {
			return filepath.SkipDir
		}
		return nil
	}
	return collector.capture(relative, path, info)
}

func (collector *sourceFileCollector) capture(relative, path string, info os.FileInfo) error {
	relative = filepath.ToSlash(relative)
	if runtimeSourcePath(relative) {
		return nil
	}
	if relative == backupManifestPath {
		return errors.New("source entry uses a reserved backup path")
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return fmt.Errorf("unsupported source entry %q", relative)
	}
	digest, err := hashBackupFile(path)
	if err != nil {
		return err
	}
	collector.files = append(collector.files, sourceBackupFile{
		backupFile: backupFile{Path: relative, Size: info.Size(), SHA256: digest},
		source:     path,
	})
	return nil
}

func hashBackupFile(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.CopyBuffer(hash, file, make([]byte, 64*1024)); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func runtimeSourcePath(path string) bool {
	base := filepath.Base(path)
	return base == ".running.lock" || base == ".database-state" || base == ".database-initializing" || base == instance.UpgradeIncompleteMarker || strings.HasPrefix(base, ".catalog-") && strings.HasSuffix(base, ".tmp")
}

func effectiveDataVersion(metadata instance.Metadata) string {
	if metadata.DataVersion == "" {
		return instance.CurrentDataVersion
	}
	return metadata.DataVersion
}

func makeBackupManifest(metadata instance.Metadata, files map[string][]byte) backupManifest {
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	entries := make([]backupFile, 0, len(paths))
	for _, path := range paths {
		contents := files[path]
		digest := sha256.Sum256(contents)
		entries = append(entries, backupFile{Path: path, Size: int64(len(contents)), SHA256: hex.EncodeToString(digest[:])})
	}
	return newBackupManifest(metadata, entries)
}

func makeSourceBackupManifest(metadata instance.Metadata, files []sourceBackupFile) backupManifest {
	entries := make([]backupFile, len(files))
	for index, file := range files {
		entries[index] = file.backupFile
	}
	sort.Slice(entries, func(left, right int) bool { return entries[left].Path < entries[right].Path })
	return newBackupManifest(metadata, entries)
}

func newBackupManifest(metadata instance.Metadata, entries []backupFile) backupManifest {
	info := buildinfo.Current()
	return backupManifest{Schema: backupSchema, BackupVersion: info.BackupCompatibility,
		DataCompatibility: info.DataCompatibility, DataVersion: effectiveDataVersion(metadata), SourceInstanceID: metadata.InstanceID,
		CreatedAt: time.Now().UTC().Format(time.RFC3339Nano), Complete: true, Files: entries}
}

func writeBackupArchive(output string, manifest backupManifest, files map[string][]byte) error {
	return writeTemporaryBackupArchive(output, func(file *os.File) error {
		return writeBackupEntries(file, manifest, files)
	})
}

func writeSourceBackupArchive(output string, manifest backupManifest, files []sourceBackupFile) error {
	return writeTemporaryBackupArchive(output, func(file *os.File) error {
		return writeSourceBackupEntries(file, manifest, files)
	})
}

func writeTemporaryBackupArchive(output string, write func(*os.File) error) error {
	temporary, err := os.CreateTemp(filepath.Dir(output), ".database-backup-*")
	if err != nil {
		return err
	}
	if err := write(temporary); err != nil {
		return failTemporaryArchive(temporary, err)
	}
	if err := syncTemporaryArchive(temporary); err != nil {
		return failTemporaryArchive(temporary, err)
	}
	if err := temporary.Close(); err != nil {
		_ = os.Remove(temporary.Name())
		return err
	}
	if err := os.Rename(temporary.Name(), output); err != nil {
		_ = os.Remove(temporary.Name())
		return err
	}
	return nil
}

func writeSourceBackupEntries(file *os.File, manifest backupManifest, files []sourceBackupFile) error {
	archive := tar.NewWriter(file)
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		_ = archive.Close()
		return err
	}
	if err := writeArchiveFile(archive, backupManifestPath, manifestBytes); err != nil {
		_ = archive.Close()
		return err
	}
	ordered := append([]sourceBackupFile(nil), files...)
	sort.Slice(ordered, func(left, right int) bool { return ordered[left].Path < ordered[right].Path })
	buffer := make([]byte, 64*1024)
	for _, entry := range ordered {
		if err := writeSourceArchiveFile(archive, entry, buffer); err != nil {
			_ = archive.Close()
			return err
		}
	}
	return archive.Close()
}

func writeSourceArchiveFile(archive *tar.Writer, entry sourceBackupFile, buffer []byte) error {
	file, err := os.Open(entry.source)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := archive.WriteHeader(&tar.Header{Name: entry.Path, Mode: 0o600, Size: entry.Size}); err != nil {
		return err
	}
	hash := sha256.New()
	written, err := io.CopyBuffer(io.MultiWriter(archive, hash), file, buffer)
	if err != nil {
		return err
	}
	if written != entry.Size || hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
		return fmt.Errorf("source file changed during backup: %s", entry.Path)
	}
	return nil
}

func writeBackupEntries(file *os.File, manifest backupManifest, files map[string][]byte) error {
	archive := tar.NewWriter(file)
	manifestBytes, err := json.Marshal(manifest)
	if err != nil {
		_ = archive.Close()
		return err
	}
	if err := writeArchiveFile(archive, backupManifestPath, manifestBytes); err != nil {
		_ = archive.Close()
		return err
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		if err := writeArchiveFile(archive, path, files[path]); err != nil {
			_ = archive.Close()
			return err
		}
	}
	return archive.Close()
}

func syncTemporaryArchive(file *os.File) error {
	return file.Sync()
}

func closeTemporaryArchive(file *os.File) error {
	name := file.Name()
	closeErr := file.Close()
	removeErr := os.Remove(name)
	if closeErr != nil {
		return closeErr
	}
	return removeErr
}

func failTemporaryArchive(file *os.File, primary error) error {
	_ = closeTemporaryArchive(file)
	return primary
}

func writeArchiveFile(archive *tar.Writer, path string, contents []byte) error {
	if err := archive.WriteHeader(&tar.Header{Name: path, Mode: 0o600, Size: int64(len(contents))}); err != nil {
		return err
	}
	_, err := archive.Write(contents)
	return err
}

func rejectPathOverlap(source, target string) error {
	sourcePath, err := filepath.Abs(source)
	if err != nil {
		return err
	}
	targetPath, err := filepath.Abs(target)
	if err != nil {
		return err
	}
	relative, err := filepath.Rel(sourcePath, targetPath)
	if err != nil {
		return err
	}
	if relative == "." || relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return errors.New("backup output must be outside the source directory")
	}
	return nil
}

func inspectBackup(input string) (map[string]any, error) {
	archive, err := loadBackupArchive(input)
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	dataVer := archive.manifest.DataVersion
	if dataVer == "" {
		dataVer = instance.CurrentDataVersion
	}
	details := map[string]any{
		"completeness":       archive.manifest.Complete,
		"complete":           archive.manifest.Complete,
		"integrity":          "valid",
		"source_instance_id": archive.manifest.SourceInstanceID,
		"data_version":       dataVer,
		"source_version":     dataVer,
		"created_at":         archive.manifest.CreatedAt,
		"compatibility":      archive.manifest.DataCompatibility,
		"data_compatibility": archive.manifest.DataCompatibility,
		"backup_version":     archive.manifest.BackupVersion,
	}
	return details, nil
}

func loadBackupArchive(input string) (backupArchive, error) {
	file, err := os.Open(input)
	if err != nil {
		return backupArchive{}, err
	}
	defer file.Close()
	directory, err := os.MkdirTemp("", ".database-backup-read-*")
	if err != nil {
		return backupArchive{}, err
	}
	manifest, files, err := readBackupEntries(tar.NewReader(file), directory)
	if err != nil {
		_ = os.RemoveAll(directory)
		return backupArchive{}, err
	}
	if err := validateBackupArchive(manifest, files); err != nil {
		_ = os.RemoveAll(directory)
		return backupArchive{}, backupReadError(err)
	}
	return backupArchive{manifest: manifest, files: files, directory: directory}, nil
}

func (archive backupArchive) Close() error {
	if archive.directory == "" {
		return nil
	}
	return os.RemoveAll(archive.directory)
}

func readBackupEntries(archive *tar.Reader, directory string) (backupManifest, map[string]storedBackupFile, error) {
	reader := backupEntryReader{
		archive: archive, directory: directory,
		files: make(map[string]storedBackupFile), seen: make(map[string]bool),
		buffer: make([]byte, 64*1024),
	}
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return reader.result()
		}
		if err != nil {
			return backupManifest{}, nil, backupReadError(errors.New("invalid backup archive"))
		}
		if err := reader.read(header); err != nil {
			return backupManifest{}, nil, backupReadError(err)
		}
	}
}

type backupEntryReader struct {
	archive        *tar.Reader
	directory      string
	files          map[string]storedBackupFile
	seen           map[string]bool
	manifest       backupManifest
	manifestFound  bool
	extractedBytes int64
	buffer         []byte
}

func (reader *backupEntryReader) reserveBytes(size int64) error {
	if size > maxBackupExtractBytes-reader.extractedBytes {
		return errors.New("backup archive exceeds maximum size")
	}
	reader.extractedBytes += size
	return nil
}

func (reader *backupEntryReader) result() (backupManifest, map[string]storedBackupFile, error) {
	if !reader.manifestFound {
		return backupManifest{}, nil, backupReadError(errors.New("backup manifest is missing"))
	}
	return reader.manifest, reader.files, nil
}

func (reader *backupEntryReader) read(header *tar.Header) error {
	path, isDir, err := reader.validateHeader(header)
	if err != nil || isDir {
		return err
	}
	if path == backupManifestPath {
		return reader.readManifest(header.Size)
	}
	stored, err := extractBackupEntry(reader.archive, reader.directory, path, header.Size, reader.buffer)
	if err == nil {
		reader.files[path] = stored
	}
	return err
}

func (reader *backupEntryReader) validateHeader(header *tar.Header) (string, bool, error) {
	path, err := restorePath("", header.Name)
	if err != nil || path == "" {
		return "", false, errors.New("unsafe backup path")
	}
	if header.FileInfo().IsDir() {
		return "", true, nil
	}
	if !header.FileInfo().Mode().IsRegular() || header.Size < 0 {
		return "", false, errors.New("invalid backup archive entry")
	}
	if err := reader.reserveBytes(header.Size); err != nil {
		return "", false, err
	}
	if reader.seen[path] {
		return "", false, errors.New("duplicate backup archive entry")
	}
	reader.seen[path] = true
	return path, false, nil
}

func (reader *backupEntryReader) readManifest(size int64) error {
	if reader.manifestFound || decodeBackupManifest(reader.archive, size, &reader.manifest) != nil {
		return errors.New("invalid backup manifest")
	}
	reader.manifestFound = true
	return nil
}

func decodeBackupManifest(archive io.Reader, size int64, manifest *backupManifest) error {
	decoder := json.NewDecoder(io.LimitReader(archive, size))
	if err := decoder.Decode(manifest); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("backup manifest has trailing data")
	}
	return nil
}

func extractBackupEntry(archive io.Reader, directory, path string, size int64, buffer []byte) (storedBackupFile, error) {
	target, err := restorePath(directory, path)
	if err != nil {
		return storedBackupFile{}, err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return storedBackupFile{}, err
	}
	file, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return storedBackupFile{}, err
	}
	hash := sha256.New()
	written, copyErr := io.CopyBuffer(io.MultiWriter(file, hash), archive, buffer)
	closeErr := file.Close()
	if copyErr != nil || written != size {
		return storedBackupFile{}, errors.New("invalid backup archive")
	}
	if closeErr != nil {
		return storedBackupFile{}, closeErr
	}
	return storedBackupFile{path: target, size: written, sha256: hex.EncodeToString(hash.Sum(nil))}, nil
}

func validateBackupArchive(manifest backupManifest, files map[string]storedBackupFile) error {
	if err := validateBackupManifest(manifest); err != nil {
		return err
	}
	seen, err := validateBackupFileEntries(manifest.Files, files)
	if err != nil {
		return err
	}
	if len(seen) != len(files) || !seen["instance.json"] || !seen["catalog.json"] {
		return errors.New("backup file set is incomplete")
	}
	return validateDurableBackupFiles(manifest.SourceInstanceID, manifest.DataVersion, files)
}

func validateBackupManifest(manifest backupManifest) error {
	if manifest.Schema != backupSchema || manifest.BackupVersion == "" || manifest.DataCompatibility == "" || manifest.SourceInstanceID == "" || !manifest.Complete {
		return errors.New("incomplete backup manifest")
	}
	if _, err := time.Parse(time.RFC3339Nano, manifest.CreatedAt); err != nil {
		return errors.New("invalid backup creation time")
	}
	return nil
}

func validateBackupFileEntries(entries []backupFile, files map[string]storedBackupFile) (map[string]bool, error) {
	seen := make(map[string]bool, len(entries))
	for _, entry := range entries {
		if entry.Path == "" || entry.Path == backupManifestPath || seen[entry.Path] || entry.Size < 0 {
			return nil, errors.New("invalid backup manifest files")
		}
		seen[entry.Path] = true
		file, ok := files[entry.Path]
		if !ok || file.size != entry.Size {
			return nil, errors.New("backup file set is incomplete")
		}
		if entry.SHA256 != file.sha256 {
			return nil, errors.New("backup file integrity check failed")
		}
	}
	return seen, nil
}

func validateDurableBackupFiles(sourceID, dataVersion string, files map[string]storedBackupFile) error {
	metadata, err := decodeBackupMetadataFile(files["instance.json"].path)
	if err != nil || metadata.Schema != "database.instance/v1" || metadata.InstanceID != sourceID || metadata.AdminAccount == "" {
		return errors.New("backup instance identity is invalid")
	}
	if dataVersion != "" && effectiveDataVersion(metadata) != dataVersion {
		return errors.New("backup data version is invalid")
	}
	if err := validateBackupCatalogFile(files["catalog.json"].path); err != nil {
		return errors.New("backup catalog is invalid")
	}
	return nil
}

func decodeBackupMetadataFile(path string) (instance.Metadata, error) {
	file, err := os.Open(path)
	if err != nil {
		return instance.Metadata{}, err
	}
	defer file.Close()
	var metadata instance.Metadata
	if err := json.NewDecoder(file).Decode(&metadata); err != nil {
		return instance.Metadata{}, err
	}
	return metadata, nil
}

func decodeBackupMetadata(contents []byte) (instance.Metadata, error) {
	var metadata instance.Metadata
	if err := json.Unmarshal(contents, &metadata); err != nil {
		return instance.Metadata{}, err
	}
	return metadata, nil
}

func validateBackupCatalog(contents []byte) error {
	var definition catalog.Definition
	if err := json.Unmarshal(contents, &definition); err != nil || definition.Namespaces == nil {
		return errors.New("invalid catalog")
	}
	return nil
}

func validateBackupCatalogFile(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return validateBackupCatalogReader(file)
}

func validateBackupCatalogReader(reader io.Reader) error {
	decoder := json.NewDecoder(reader)
	if err := requireBackupJSONDelimiter(decoder, '{'); err != nil {
		return errors.New("invalid catalog")
	}
	namespaces, err := consumeBackupCatalogObject(decoder)
	if err != nil || !namespaces {
		return errors.New("invalid catalog")
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("invalid catalog")
	}
	return nil
}

func consumeBackupCatalogObject(decoder *json.Decoder) (bool, error) {
	namespaces := false
	for decoder.More() {
		name, err := readBackupJSONKey(decoder)
		if err != nil {
			return false, err
		}
		value, err := decoder.Token()
		if err != nil {
			return false, err
		}
		if name == "namespaces" {
			namespaces = value == json.Delim('{')
		}
		if err := consumeBackupJSONValue(decoder, value, 0); err != nil {
			return false, err
		}
	}
	return namespaces, requireBackupJSONDelimiter(decoder, '}')
}

func readBackupJSONKey(decoder *json.Decoder) (string, error) {
	key, err := decoder.Token()
	if err != nil {
		return "", err
	}
	name, ok := key.(string)
	if !ok {
		return "", errors.New("invalid JSON object key")
	}
	return name, nil
}

func requireBackupJSONDelimiter(decoder *json.Decoder, want json.Delim) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	if token != want {
		return errors.New("invalid JSON delimiter")
	}
	return nil
}

func consumeBackupJSONValue(decoder *json.Decoder, first json.Token, depth int) error {
	delimiter, structured := first.(json.Delim)
	if !structured {
		return nil
	}
	if depth >= 128 {
		return errors.New("JSON nesting is too deep")
	}
	switch delimiter {
	case '{':
		return consumeBackupJSONObject(decoder, depth+1)
	case '[':
		return consumeBackupJSONArray(decoder, depth+1)
	default:
		return errors.New("invalid JSON value")
	}
}

func consumeBackupJSONObject(decoder *json.Decoder, depth int) error {
	for decoder.More() {
		if _, err := readBackupJSONKey(decoder); err != nil {
			return err
		}
		if err := consumeNextBackupJSONValue(decoder, depth); err != nil {
			return err
		}
	}
	return requireBackupJSONDelimiter(decoder, '}')
}

func consumeBackupJSONArray(decoder *json.Decoder, depth int) error {
	for decoder.More() {
		if err := consumeNextBackupJSONValue(decoder, depth); err != nil {
			return err
		}
	}
	return requireBackupJSONDelimiter(decoder, ']')
}

func consumeNextBackupJSONValue(decoder *json.Decoder, depth int) error {
	value, err := decoder.Token()
	if err != nil {
		return err
	}
	return consumeBackupJSONValue(decoder, value, depth)
}

func restoreBackup(input, directory string) (map[string]any, error) {
	if err := validateRestoreRequest(input, directory); err != nil {
		return nil, err
	}
	archive, err := loadBackupArchive(input)
	if err != nil {
		return nil, err
	}
	defer archive.Close()
	restoredMeta, metadataBytes, err := prepareRestoredMetadata(archive.files["instance.json"].path)
	if err != nil {
		return nil, err
	}
	if err := applyRestoreStaging(directory, archive.files, metadataBytes, restoredMeta.LegacyPasswordHash); err != nil {
		return nil, err
	}
	details := map[string]any{
		"artifact_path":      filepath.Clean(input),
		"target_directory":   filepath.Clean(directory),
		"instance_id":        restoredMeta.InstanceID,
		"source_instance_id": restoredMeta.SourceInstanceID,
		"data_version":       effectiveDataVersion(restoredMeta),
		"state":              "stopped",
	}
	return details, nil
}

func prepareRestoredMetadata(path string) (instance.Metadata, []byte, error) {
	metadataContents, err := os.ReadFile(path)
	if err != nil {
		return instance.Metadata{}, nil, err
	}
	restoredMeta, err := restoredMetadata(metadataContents)
	if err != nil {
		return instance.Metadata{}, nil, err
	}
	metadataBytes, err := formatRestoredMetadata(restoredMeta)
	if err != nil {
		return instance.Metadata{}, nil, err
	}
	return restoredMeta, metadataBytes, nil
}

func applyRestoreStaging(directory string, files map[string]storedBackupFile, metadataBytes []byte, legacyPasswordHash string) error {
	staging, existed, err := createRestoreStaging(directory)
	if err != nil {
		return err
	}
	if err := populateAndValidateRestore(staging, files, metadataBytes, legacyPasswordHash); err != nil {
		return discardRestoreStaging(staging, err)
	}
	if err := installRestoreStaging(staging, directory, existed); err != nil {
		return discardRestoreStaging(staging, err)
	}
	return nil
}

func validateRestoreRequest(input, directory string) error {
	if input == "" || directory == "" {
		return errors.New("restore requires --input and --data-dir")
	}
	return validateRestoreDestination(directory)
}

func formatRestoredMetadata(metadata instance.Metadata) ([]byte, error) {
	encoded, err := json.MarshalIndent(metadata, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(encoded, '\n'), nil
}

func restoredMetadata(contents []byte) (instance.Metadata, error) {
	var source instance.Metadata
	if err := json.Unmarshal(contents, &source); err != nil {
		return instance.Metadata{}, errors.New("invalid source instance metadata")
	}
	return instance.NewRestoredMetadata(source)
}

func validateRestoreDestination(directory string) error {
	info, err := os.Stat(directory)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return destinationNotEmpty()
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return err
	}
	if len(entries) != 0 {
		return destinationNotEmpty()
	}
	return nil
}

func discardRestoreStaging(staging string, cause error) error {
	if err := os.RemoveAll(staging); err != nil {
		return &restoreCleanupError{err: cause}
	}
	return cause
}

func createRestoreStaging(directory string) (string, bool, error) {
	_, err := os.Stat(directory)
	existed := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", false, err
	}
	parent := filepath.Dir(directory)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", false, err
	}
	staging, err := os.MkdirTemp(parent, ".database-restore-*")
	return staging, existed, err
}

func populateRestoreStaging(staging string, files map[string]storedBackupFile, metadata []byte) error {
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		restoredPath, err := restorePath(staging, path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(restoredPath), 0o700); err != nil {
			return err
		}
		if path == "instance.json" {
			if err := os.WriteFile(restoredPath, metadata, 0o600); err != nil {
				return err
			}
			continue
		}
		if err := copyStoredBackupFile(files[path].path, restoredPath); err != nil {
			return err
		}
	}
	return nil
}

func copyStoredBackupFile(source, target string) error {
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, copyErr := io.CopyBuffer(output, input, make([]byte, 64*1024))
	closeErr := output.Close()
	if copyErr != nil {
		return copyErr
	}
	return closeErr
}

func populateAndValidateRestore(staging string, files map[string]storedBackupFile, metadata []byte, legacyPasswordHash string) error {
	if err := populateRestoreStaging(staging, files, metadata); err != nil {
		return err
	}
	instanceMetadata, err := instance.Load(staging)
	if err != nil {
		return fmt.Errorf("restored instance validation failed: %w", err)
	}
	store, err := catalog.Open(staging)
	if err != nil {
		return fmt.Errorf("restored catalog validation failed: %w", err)
	}
	if len(store.Snapshot().Accounts) == 0 {
		if legacyPasswordHash == "" {
			return errors.New("restored catalog has no accounts or legacy administrator credential")
		}
		if _, err := store.MigrateInitialAdministrator(instanceMetadata.AdminAccount, legacyPasswordHash); err != nil {
			return fmt.Errorf("migrate restored initial administrator: %w", err)
		}
	}
	return nil
}

func installRestoreStaging(staging, directory string, existed bool) error {
	if !existed {
		return os.Rename(staging, directory)
	}
	entries, err := os.ReadDir(staging)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := os.Rename(filepath.Join(staging, entry.Name()), filepath.Join(directory, entry.Name())); err != nil {
			return err
		}
	}
	return os.Remove(staging)
}

func restorePath(directory, name string) (string, error) {
	cleanName := filepath.Clean(filepath.FromSlash(name))
	if !filepath.IsLocal(cleanName) {
		return "", errors.New("unsafe backup path")
	}
	target := filepath.Join(directory, cleanName)
	relative, err := filepath.Rel(directory, target)
	if err != nil || relative == "." || !filepath.IsLocal(relative) {
		return "", errors.New("unsafe backup path")
	}
	return target, nil
}
