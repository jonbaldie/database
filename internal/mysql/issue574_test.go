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

func TestWireUnsignedLongBinaryResult(t *testing.T) {
	db := openIssue448TestDB(t)
	for _, query := range []string{
		"CREATE DATABASE trial",
		"USE trial",
		"CREATE TABLE u (v INT UNSIGNED)",
		"INSERT INTO u VALUES (3000000000), (4294967295), (0)",
	} {
		if _, err := db.Exec(query); err != nil {
			t.Fatalf("%s: %v", query, err)
		}
	}
	stmt, err := db.Prepare("SELECT v FROM u ORDER BY v")
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	defer stmt.Close()
	rows, err := stmt.Query()
	if err != nil {
		t.Fatalf("prepared query: %v", err)
	}
	defer rows.Close()
	var got []uint64
	for rows.Next() {
		var v uint64
		if err := rows.Scan(&v); err != nil {
			t.Fatalf("scan: %v", err)
		}
		got = append(got, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	want := []uint64{0, 3000000000, 4294967295}
	if len(got) != len(want) {
		t.Fatalf("wire values = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("wire values = %v, want %v", got, want)
		}
	}
}

func TestValidateBinaryValueHonoursUnsignedLong(t *testing.T) {
	unsigned := columnMetadata{typ: mysqlTypeLong, flags: mysqlUnsignedFlag}
	if err := validateBinaryValue("3000000000", unsigned); err != nil {
		t.Fatalf("unsigned LONG validate: %v", err)
	}
	if err := validateBinaryValue("4294967295", unsigned); err != nil {
		t.Fatalf("unsigned LONG max validate: %v", err)
	}
	signed := columnMetadata{typ: mysqlTypeLong}
	if err := validateBinaryValue("3000000000", signed); err == nil {
		t.Fatal("signed LONG validate accepted out-of-range value")
	}
	if err := validateBinaryValue("-2147483648", signed); err != nil {
		t.Fatalf("signed LONG min validate: %v", err)
	}
}
