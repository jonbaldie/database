package mysql

import (
	"encoding/binary"
	"testing"
)

func TestBinaryLongResultHonoursUnsigned(t *testing.T) {
	unsigned := columnMetadata{typ: mysqlTypeLong, flags: mysqlUnsignedFlag}
	encoded, err := encodeBinaryValue("3000000000", unsigned)
	if err != nil {
		t.Fatalf("unsigned LONG encode: %v", err)
	}
	if got := binary.LittleEndian.Uint32(encoded); got != 3000000000 {
		t.Fatalf("unsigned LONG decoded = %d, want 3000000000", got)
	}
	encoded, err = encodeBinaryValue("4294967295", unsigned)
	if err != nil {
		t.Fatalf("unsigned LONG max encode: %v", err)
	}
	if got := binary.LittleEndian.Uint32(encoded); got != 4294967295 {
		t.Fatalf("unsigned LONG max decoded = %d, want 4294967295", got)
	}
	signed := columnMetadata{typ: mysqlTypeLong}
	encoded, err = encodeBinaryValue("-1", signed)
	if err != nil {
		t.Fatalf("signed LONG encode: %v", err)
	}
	if got := binary.LittleEndian.Uint32(encoded); got != 4294967295 {
		t.Fatalf("signed LONG -1 decoded = %d, want 4294967295", got)
	}
}
