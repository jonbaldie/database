package storage

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"
)

func setupIssue649Directory(t *testing.T, withCheckpoint bool) (string, int64) {
	t.Helper()
	directory := t.TempDir()
	engine := openCheckpointTestEngine(t, directory)
	insertCheckpointTestRow(t, engine, 1)
	if withCheckpoint {
		if err := engine.Checkpoint(); err != nil {
			t.Fatal(err)
		}
		insertCheckpointTestRow(t, engine, 2)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(rowsWalPath(directory))
	if err != nil {
		t.Fatal(err)
	}
	return directory, info.Size()
}

func appendRawWALBytes(t *testing.T, directory string, data []byte) {
	t.Helper()
	file, err := os.OpenFile(rowsWalPath(directory), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		t.Fatal(err)
	}
}

func assertIssue649RecoveredAndWritable(t *testing.T, directory string, wantTruncatedSize int64, wantRows int) {
	t.Helper()
	reopened, err := Open(directory)
	if err != nil {
		t.Fatalf("Open failed on torn WAL tail: %v", err)
	}
	if got := reopened.RowCount("app", "items"); got != wantRows {
		_ = reopened.Close()
		t.Fatalf("recovered row count = %d, want %d", got, wantRows)
	}
	info, err := os.Stat(rowsWalPath(directory))
	if err != nil {
		_ = reopened.Close()
		t.Fatal(err)
	}
	if info.Size() != wantTruncatedSize {
		_ = reopened.Close()
		t.Fatalf("WAL size after truncation = %d, want %d", info.Size(), wantTruncatedSize)
	}
	insertCheckpointTestRow(t, reopened, 99)
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	final, err := Open(directory)
	if err != nil {
		t.Fatalf("reopen after post-recovery commit failed: %v", err)
	}
	defer final.Close()
	if got := final.RowCount("app", "items"); got != wantRows+1 {
		t.Fatalf("row count after post-recovery commit = %d, want %d", got, wantRows+1)
	}
	if row, ok := final.LookupPrimary("app", "items", "99"); !ok || row[0] != "99" {
		t.Fatalf("post-recovery row missing: (%v, %v)", row, ok)
	}
}

func TestIssue649TornWALTailRecoversAndTruncates(t *testing.T) {
	validPayload := encodePayload(walInsert, "app", "items", []string{"50"})
	corruptedTail := make([]byte, 8+len(validPayload))
	binary.LittleEndian.PutUint32(corruptedTail[0:4], uint32(len(validPayload)))
	binary.LittleEndian.PutUint32(corruptedTail[4:8], 0xdeadbeef)
	copy(corruptedTail[8:], validPayload)

	partialPayload := make([]byte, 8+len(validPayload)/2)
	binary.LittleEndian.PutUint32(partialPayload[0:4], uint32(len(validPayload)))
	binary.LittleEndian.PutUint32(partialPayload[4:8], 0x12345678)
	copy(partialPayload[8:], validPayload[:len(validPayload)/2])

	cases := map[string][]byte{
		"one_byte_tail":        {0x01},
		"short_length":         {0x01, 0x02, 0x03},
		"short_checksum":       {0x10, 0x00, 0x00, 0x00, 0xaa, 0xbb},
		"short_payload":        partialPayload,
		"corrupt_tail_crc":     corruptedTail,
		"zero_header_at_eof":   make([]byte, 8),
		"zero_filled_tail_64b": make([]byte, 64),
		"oversized_tail_bytes": {0xff, 0xff, 0xff, 0x7f, 0x00, 0x00, 0x00, 0x00, 0x01},
	}

	for _, withCheckpoint := range []bool{false, true} {
		mode := "without_checkpoint"
		wantRows := 1
		if withCheckpoint {
			mode = "with_checkpoint"
			wantRows = 2
		}
		for name, tail := range cases {
			t.Run(mode+"/"+name, func(t *testing.T) {
				directory, committedSize := setupIssue649Directory(t, withCheckpoint)
				appendRawWALBytes(t, directory, tail)
				assertIssue649RecoveredAndWritable(t, directory, committedSize, wantRows)
			})
		}
	}
}

func TestIssue649TornTailImmediatelyAfterWALHeaderPreservesHeader(t *testing.T) {
	directory := t.TempDir()
	engine := openCheckpointTestEngine(t, directory)
	insertCheckpointTestRow(t, engine, 1)
	if err := engine.Checkpoint(); err != nil {
		t.Fatal(err)
	}
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(rowsWalPath(directory))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != walHeaderSize {
		t.Fatalf("fresh post-checkpoint WAL size = %d, want %d", info.Size(), walHeaderSize)
	}
	appendRawWALBytes(t, directory, []byte{0x01, 0x02, 0x03, 0x04, 0x05, 0x06})
	assertIssue649RecoveredAndWritable(t, directory, walHeaderSize, 1)
}

func TestIssue649TornTailInsideUncommittedTransactionTruncatesToCommittedBoundary(t *testing.T) {
	directory, committedSize := setupIssue649Directory(t, true)
	appendWALTestPayload(t, directory, encodePayload(walBegin, "", "", nil))
	appendWALTestPayload(t, directory, encodePayload(walInsert, "app", "items", []string{"uncommitted"}))
	appendRawWALBytes(t, directory, []byte{0x12, 0x00, 0x00, 0x00, 0xaa, 0xbb})
	assertIssue649RecoveredAndWritable(t, directory, committedSize, 2)
}

func TestIssue649VerifyDoesNotMutateTornWAL(t *testing.T) {
	directory, committedSize := setupIssue649Directory(t, false)
	tail := []byte{0x10, 0x00, 0x00, 0x00, 0xaa, 0xbb}
	appendRawWALBytes(t, directory, tail)
	wantSize := committedSize + int64(len(tail))

	if err := Verify(directory); err != nil {
		t.Fatalf("Verify failed on torn tail: %v", err)
	}
	info, err := os.Stat(rowsWalPath(directory))
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != wantSize {
		t.Fatalf("Verify mutated WAL size to %d, want unchanged %d", info.Size(), wantSize)
	}
}

func TestIssue649DamagedRecordLengthBeforeCommittedTransactionsFailsWithoutTruncating(t *testing.T) {
	for _, tc := range []struct {
		name          string
		damagedLength func(walLen int) uint32
	}{
		{name: "exceeds_eof", damagedLength: func(walLen int) uint32 { return uint32(walLen + 100) }},
		{name: "exact_eof", damagedLength: func(walLen int) uint32 { return uint32(walLen - walRecordHeaderSize) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			engine := openCheckpointTestEngine(t, directory)
			insertCheckpointTestRow(t, engine, 1)
			insertCheckpointTestRow(t, engine, 2)
			if err := engine.Close(); err != nil {
				t.Fatal(err)
			}
			walPath := rowsWalPath(directory)
			original, err := os.ReadFile(walPath)
			if err != nil {
				t.Fatal(err)
			}
			damaged := append([]byte(nil), original...)
			binary.LittleEndian.PutUint32(damaged[0:4], tc.damagedLength(len(original)))
			if err := os.WriteFile(walPath, damaged, 0o600); err != nil {
				t.Fatal(err)
			}

			reopened, err := Open(directory)
			if reopened != nil {
				_ = reopened.Close()
				t.Fatal("Open succeeded despite damaged length before committed transactions")
			}
			if err == nil {
				t.Fatal("expected error when record length before committed transactions is damaged")
			}
			after, err := os.ReadFile(walPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, damaged) {
				t.Fatalf("Open modified damaged WAL: got %d bytes, want %d bytes", len(after), len(damaged))
			}
		})
	}
}

func TestIssue649DamagedLegacyRecordLengthBeforeValidRecordFailsWithoutTruncating(t *testing.T) {
	for _, tc := range []struct {
		name          string
		firstValue    string
		damagedLength func(walLen int) uint32
	}{
		{name: "exceeds_eof", firstValue: "a", damagedLength: func(walLen int) uint32 { return uint32(walLen + 100) }},
		{name: "exact_eof", firstValue: "a", damagedLength: func(walLen int) uint32 { return uint32(walLen - walRecordHeaderSize) }},
		{name: "exceeds_eof_past_chunk_boundary", firstValue: string(bytes.Repeat([]byte("x"), walRecoveryScanChunk+100)), damagedLength: func(walLen int) uint32 { return uint32(walLen + 100) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := newWALReplayDirectory(t)
			appendWALTestPayload(t, directory, append([]byte{walInsert}, []byte("app\x00items\x00"+tc.firstValue)...))
			appendWALTestPayload(t, directory, append([]byte{walInsert}, []byte("app\x00items\x00b")...))

			walPath := rowsWalPath(directory)
			original, err := os.ReadFile(walPath)
			if err != nil {
				t.Fatal(err)
			}
			damaged := append([]byte(nil), original...)
			binary.LittleEndian.PutUint32(damaged[0:4], tc.damagedLength(len(original)))
			if err := os.WriteFile(walPath, damaged, 0o600); err != nil {
				t.Fatal(err)
			}

			reopened, err := Open(directory)
			if reopened != nil {
				_ = reopened.Close()
				t.Fatal("Open succeeded despite damaged legacy record length")
			}
			if err == nil {
				t.Fatal("expected error when legacy record length before valid record is damaged")
			}
			after, err := os.ReadFile(walPath)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, damaged) {
				t.Fatalf("Open modified damaged legacy WAL: got %d bytes, want %d bytes", len(after), len(damaged))
			}
		})
	}
}

func TestIssue649ZeroLengthHeaderWithNonZeroChecksumOrTrailingBytesFails(t *testing.T) {
	cases := map[string][]byte{
		"nonzero_checksum": {0x00, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00},
		"nonzero_trailing": {0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x01},
	}
	for name, tail := range cases {
		t.Run(name, func(t *testing.T) {
			directory, _ := setupIssue649Directory(t, false)
			appendRawWALBytes(t, directory, tail)
			engine, err := Open(directory)
			if engine != nil {
				_ = engine.Close()
				t.Fatalf("Open succeeded on invalid zero-length record (%s)", name)
			}
			if err == nil {
				t.Fatalf("expected error on invalid zero-length record (%s)", name)
			}
		})
	}
}

func TestIssue649CleanUncommittedTransactionTruncatesToCommittedBoundary(t *testing.T) {
	directory, committedSize := setupIssue649Directory(t, false)
	appendWALTestPayload(t, directory, encodePayload(walBegin, "", "", nil))
	appendWALTestPayload(t, directory, encodePayload(walInsert, "app", "items", []string{"uncommitted"}))
	assertIssue649RecoveredAndWritable(t, directory, committedSize, 1)
}

func TestIssue649VerifyRejectsCorruptStateAndCleanOpenDoesNotTruncate(t *testing.T) {
	directory, _ := setupIssue649Directory(t, false)
	engine, err := loadEngineState(directory)
	if err != nil {
		t.Fatalf("loadEngineState on clean WAL: %v", err)
	}
	if engine == nil || engine.walReplay.needsTruncate || engine.walReplay.truncateOffset != 0 {
		t.Fatalf("clean WAL replay = %+v, want needsTruncate=false truncateOffset=0", engine.walReplay)
	}
	if err := os.WriteFile(rowsMetaPath(directory), []byte("bad\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Verify(directory); err == nil {
		t.Fatal("Verify succeeded on damaged tables.meta")
	}
}

func TestIssue649IOErrorsPropagateCleanly(t *testing.T) {
	closedFile, err := os.CreateTemp(t.TempDir(), "wal-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := closedFile.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := readWALRecord(closedFile, 0, 16); err == nil {
		t.Fatal("readWALRecord on closed file succeeded")
	}
	if _, err := handleShortWALPayload(closedFile, 0, 32); err == nil {
		t.Fatal("handleShortWALPayload on closed file succeeded")
	}
	if _, err := walTailHasValidRecord(closedFile, 0, 32, 16); err == nil {
		t.Fatal("walTailHasValidRecord on closed file succeeded")
	}
	if _, err := validWALPayloadSection(closedFile, 0, 16, 0); err == nil {
		t.Fatal("validWALPayloadSection on closed file succeeded")
	}
	if _, err := readWALPayload(closedFile, 0, 16, 0, 16); err == nil {
		t.Fatal("readWALPayload on closed file succeeded")
	}
	if err := truncateWALFile(closedFile, 0); err == nil {
		t.Fatal("truncateWALFile on closed file succeeded")
	}
	dir := t.TempDir()
	walPath := rowsWalPath(dir)
	if err := os.MkdirAll(rowsWalDirectory(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(walPath, []byte("short"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(walPath, 0o600) })
	if file, err := openWALFile(dir, walReplayResult{truncateOffset: 0, needsTruncate: true}); err == nil {
		_ = file.Close()
		t.Fatal("openWALFile succeeded on read-only WAL")
	}
}

func TestIssue649ChunkBoundaryScanDetectsRecordAcrossBoundary(t *testing.T) {
	directory := newWALReplayDirectory(t)
	appendWALTestPayload(t, directory, append([]byte{walInsert}, []byte("app\x00items\x00first")...))
	appendWALTestPayload(t, directory, append([]byte{walInsert}, []byte("app\x00items\x00second")...))

	file, err := os.Open(rowsWalPath(directory))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	found, err := walTailHasValidRecord(file, walRecordHeaderSize, info.Size()-walRecordHeaderSize, 8)
	if err != nil || !found {
		t.Fatalf("walTailHasValidRecord across 8-byte chunks = (%t, %v), want (true, nil)", found, err)
	}
}

func TestIssue649MidLogCorruptionStillFailsOpen(t *testing.T) {
	directory, _ := setupIssue649Directory(t, false)
	validPayload := encodePayload(walInsert, "app", "items", []string{"50"})
	corrupted := make([]byte, 8+len(validPayload))
	binary.LittleEndian.PutUint32(corrupted[0:4], uint32(len(validPayload)))
	binary.LittleEndian.PutUint32(corrupted[4:8], 0xdeadbeef)
	copy(corrupted[8:], validPayload)
	appendRawWALBytes(t, directory, corrupted)
	appendWALTestPayload(t, directory, encodePayload(walBegin, "", "", nil))
	appendWALTestPayload(t, directory, encodePayload(walInsert, "app", "items", []string{"51"}))
	appendWALTestPayload(t, directory, encodePayload(walCommit, "", "", nil))

	engine, err := Open(directory)
	if engine != nil {
		_ = engine.Close()
		t.Fatal("Open succeeded despite mid-log CRC corruption")
	}
	if err == nil {
		t.Fatal("expected error on mid-log CRC corruption")
	}
}
