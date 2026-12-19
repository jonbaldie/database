package storage

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"io"
	"os"
	"strings"
	"testing"
)

func buildIssue651Checkpoint(body []byte, corruptDigest bool) []byte {
	digest := sha256.Sum256(body)
	if corruptDigest {
		digest[0] ^= 0xff
	}
	return append(append([]byte(nil), body...), digest[:]...)
}

func TestIssue651CheckpointVerifiesDigestBeforeDecodingBody(t *testing.T) {
	directory := t.TempDir()
	engine := openCheckpointTestEngine(t, directory)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}

	// Body has invalid magic AND a corrupt digest. Digest-first verification
	// must fail with a checksum mismatch before inspecting the body.
	raw := buildIssue651Checkpoint([]byte("NOTMAGIC0000000000000000"), true)
	if err := os.WriteFile(rowsGlobalCheckpointPath(directory), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(directory)
	if reopened != nil {
		_ = reopened.Close()
		t.Fatal("Open succeeded on checkpoint with invalid digest")
	}
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("Open error = %v, want checksum mismatch before body decode", err)
	}
}

func TestIssue651CheckpointWithValidDigestRejectsOversizedRowAllocations(t *testing.T) {
	cases := map[string]func(*bytes.Buffer){
		"oversized_column_count": func(buf *bytes.Buffer) {
			_ = binary.Write(buf, binary.LittleEndian, uint32(0xffffffff))
		},
		"oversized_value_length": func(buf *bytes.Buffer) {
			_ = binary.Write(buf, binary.LittleEndian, uint32(1))
			_ = binary.Write(buf, binary.LittleEndian, uint32(0xffffffff))
		},
		"oversized_row_count": func(buf *bytes.Buffer) {
			// Handled at rowCount header before row decode.
		},
	}
	for name, writeRowPayload := range cases {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			engine := openCheckpointTestEngine(t, directory)
			if err := engine.Close(); err != nil {
				t.Fatal(err)
			}
			var body bytes.Buffer
			body.Write(checkpointFileMagic)
			_ = binary.Write(&body, binary.LittleEndian, uint64(0))
			_ = binary.Write(&body, binary.LittleEndian, int64(0))
			_ = binary.Write(&body, binary.LittleEndian, uint32(1))
			_ = writeCheckpointString(&body, "app")
			_ = writeCheckpointString(&body, "items")
			if name == "oversized_row_count" {
				_ = binary.Write(&body, binary.LittleEndian, uint64(100))
			} else {
				_ = binary.Write(&body, binary.LittleEndian, uint64(1))
				writeRowPayload(&body)
			}

			raw := buildIssue651Checkpoint(body.Bytes(), false)
			if err := os.WriteFile(rowsGlobalCheckpointPath(directory), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			reopened, err := Open(directory)
			if reopened != nil {
				_ = reopened.Close()
				t.Fatalf("Open succeeded on crafted checkpoint (%s)", name)
			}
			if err == nil {
				t.Fatalf("expected error on crafted checkpoint (%s)", name)
			}
		})
	}
}

func TestIssue651LegacyCheckpointValidAndOversized(t *testing.T) {
	validDir := t.TempDir()
	validEngine := openCheckpointTestEngine(t, validDir)
	if err := validEngine.Close(); err != nil {
		t.Fatal(err)
	}
	var validRaw bytes.Buffer
	if err := writeRow(&validRaw, []string{"42"}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rowsCheckpointPath(validDir, "app", "items"), validRaw.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := Open(validDir)
	if err != nil {
		t.Fatalf("Open valid legacy checkpoint: %v", err)
	}
	if row, ok := loaded.LookupPrimary("app", "items", "42"); !ok || row[0] != "42" {
		_ = loaded.Close()
		t.Fatalf("legacy checkpoint row = (%v, %v), want [42]", row, ok)
	}
	if err := loaded.Close(); err != nil {
		t.Fatal(err)
	}

	directory := t.TempDir()
	engine := openCheckpointTestEngine(t, directory)
	if err := engine.Close(); err != nil {
		t.Fatal(err)
	}
	var raw bytes.Buffer
	_ = binary.Write(&raw, binary.LittleEndian, uint32(0xffffffff))
	if err := os.WriteFile(rowsCheckpointPath(directory, "app", "items"), raw.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(directory)
	if reopened != nil {
		_ = reopened.Close()
		t.Fatal("Open succeeded on crafted legacy checkpoint")
	}
	if err == nil {
		t.Fatal("expected error on crafted legacy checkpoint")
	}
}

func TestIssue651ReadRowBoundsAgainstRemainingBytes(t *testing.T) {
	// Exact boundary: 1 empty column takes 4 bytes after count.
	var exactCount bytes.Buffer
	_ = binary.Write(&exactCount, binary.LittleEndian, uint32(1))
	_ = binary.Write(&exactCount, binary.LittleEndian, uint32(0))
	row, err := readRow(&io.LimitedReader{R: &exactCount, N: int64(exactCount.Len())})
	if err != nil || len(row) != 1 || row[0] != "" {
		t.Fatalf("readRow exact count boundary = (%v, %v), want ([], nil)", row, err)
	}

	// Just over count boundary: 2 columns declared with only 4 bytes left (4/4 = 1 < 2).
	var overCount bytes.Buffer
	_ = binary.Write(&overCount, binary.LittleEndian, uint32(2))
	_ = binary.Write(&overCount, binary.LittleEndian, uint32(0))
	if _, err := readRow(&io.LimitedReader{R: &overCount, N: int64(overCount.Len())}); err != io.ErrUnexpectedEOF {
		t.Fatalf("readRow over count boundary err = %v, want %v", err, io.ErrUnexpectedEOF)
	}

	// Exact value length boundary: 1 column of 3 bytes with exactly 3 bytes left.
	var exactLen bytes.Buffer
	_ = binary.Write(&exactLen, binary.LittleEndian, uint32(1))
	_ = binary.Write(&exactLen, binary.LittleEndian, uint32(3))
	exactLen.WriteString("abc")
	row, err = readRow(&io.LimitedReader{R: &exactLen, N: int64(exactLen.Len())})
	if err != nil || len(row) != 1 || row[0] != "abc" {
		t.Fatalf("readRow exact length boundary = (%v, %v), want ([abc], nil)", row, err)
	}

	// Just over value length boundary: 1 column declaring 4 bytes with only 3 left.
	var overLen bytes.Buffer
	_ = binary.Write(&overLen, binary.LittleEndian, uint32(1))
	_ = binary.Write(&overLen, binary.LittleEndian, uint32(4))
	overLen.WriteString("abc")
	if _, err := readRow(&io.LimitedReader{R: &overLen, N: int64(overLen.Len())}); err != io.ErrUnexpectedEOF {
		t.Fatalf("readRow over length boundary err = %v, want %v", err, io.ErrUnexpectedEOF)
	}
}

func TestIssue651CheckpointHeaderAndStringBounds(t *testing.T) {
	var badTableCount bytes.Buffer
	badTableCount.Write(checkpointFileMagic)
	_ = binary.Write(&badTableCount, binary.LittleEndian, uint64(0))
	_ = binary.Write(&badTableCount, binary.LittleEndian, int64(0))
	_ = binary.Write(&badTableCount, binary.LittleEndian, uint32(1))
	limitedTable := &io.LimitedReader{R: &badTableCount, N: int64(badTableCount.Len())}
	if _, _, err := readCheckpointHeader(limitedTable); err == nil || !strings.Contains(err.Error(), "table count") {
		t.Fatalf("readCheckpointHeader err = %v, want table count error", err)
	}

	var badString bytes.Buffer
	_ = binary.Write(&badString, binary.LittleEndian, uint32(5))
	badString.WriteString("abcd")
	limitedString := &io.LimitedReader{R: &badString, N: int64(badString.Len())}
	if _, err := readCheckpointString(limitedString); err == nil || !strings.Contains(err.Error(), "string length") {
		t.Fatalf("readCheckpointString err = %v, want string length error", err)
	}
	if limitedString.N != 4 {
		t.Fatalf("readCheckpointString consumed payload before length check: remaining=%d, want 4", limitedString.N)
	}

	var exactString bytes.Buffer
	_ = binary.Write(&exactString, binary.LittleEndian, uint32(4))
	exactString.WriteString("abcd")
	got, err := readCheckpointString(&io.LimitedReader{R: &exactString, N: int64(exactString.Len())})
	if err != nil || got != "abcd" {
		t.Fatalf("readCheckpointString exact boundary = (%q, %v), want (\"abcd\", nil)", got, err)
	}
}
