package storage

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
)

var walFileMagic = []byte("DBWAL001")

const (
	walHeaderSize       = int64(16)
	walRecordHeaderSize = 8
)

type walRecordStatus int

const (
	walRecordOK walRecordStatus = iota
	walRecordEOF
	walRecordTornTail
)

type walOperation struct {
	kind      byte
	namespace string
	table     string
	row       []string
}

type pendingWALTransaction struct {
	operations []walOperation
}

func (e *Engine) replayWAL() (int64, bool, error) {
	if e.closed {
		return 0, false, errClosed
	}
	file, err := os.Open(rowsWalPath(e.directory))
	if errorsIsNotExist(err) {
		if e.checkpoint.loaded {
			return 0, false, fmt.Errorf("WAL is missing after checkpoint")
		}
		e.walGeneration = 0
		e.walHeaderSize = 0
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	defer file.Close()
	return e.replayWALFile(file)
}

func (e *Engine) replayWALFile(file *os.File) (int64, bool, error) {
	generation, headerSize, err := inspectWALHeader(file)
	if err != nil {
		return 0, false, err
	}
	e.walGeneration = generation
	e.walHeaderSize = headerSize
	start, err := e.walReplayStart(generation, headerSize)
	if err != nil {
		return 0, false, err
	}
	info, err := file.Stat()
	if err != nil {
		return 0, false, err
	}
	if start < headerSize || start > info.Size() {
		return 0, false, fmt.Errorf("checkpoint WAL offset %d is outside WAL size %d", start, info.Size())
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return 0, false, err
	}
	return e.replayWALRecords(file, start, info.Size())
}

func (e *Engine) walReplayStart(generation uint64, headerSize int64) (int64, error) {
	if !e.checkpoint.loaded {
		return headerSize, nil
	}
	switch generation {
	case e.checkpoint.walGeneration:
		return e.checkpoint.walOffset, nil
	case e.checkpoint.walGeneration + 1:
		if headerSize == 0 {
			return 0, fmt.Errorf("checkpoint WAL generation has no header")
		}
		return headerSize, nil
	default:
		return 0, fmt.Errorf("WAL generation %d does not follow checkpoint generation %d", generation, e.checkpoint.walGeneration)
	}
}

func (e *Engine) replayWALRecords(file *os.File, start, fileSize int64) (int64, bool, error) {
	var pending *pendingWALTransaction
	offset := start
	committedEnd := start
	for {
		record, consumed, status, err := readWALRecord(file, offset, fileSize-offset)
		if err != nil {
			return 0, false, err
		}
		if status == walRecordTornTail {
			return committedEnd, true, nil
		}
		if status == walRecordEOF {
			return committedEnd, pending != nil, nil
		}
		offset += consumed
		pending, err = e.applyWALRecord(pending, record)
		if err != nil {
			return 0, false, err
		}
		if pending == nil {
			committedEnd = offset
		}
	}
}

func (e *Engine) applyWALRecord(pending *pendingWALTransaction, record []byte) (*pendingWALTransaction, error) {
	kind, namespace, name, row, err := decodePayload(record)
	if err != nil {
		return nil, err
	}
	switch kind {
	case walBegin:
		return &pendingWALTransaction{}, nil
	case walCommit:
		return nil, pending.commit(e)
	case walInsert, walUpdate, walClear, walDelete:
		operation := walOperation{kind: kind, namespace: namespace, table: name, row: row}
		return pending, pending.replayOperation(e, operation)
	default:
		return nil, fmt.Errorf("unknown WAL record kind %d", kind)
	}
}

func (pending *pendingWALTransaction) commit(engine *Engine) error {
	if pending == nil {
		return fmt.Errorf("WAL commit has no pending transaction")
	}
	for _, operation := range pending.operations {
		if err := engine.applyWALOperation(operation); err != nil {
			return err
		}
	}
	return nil
}

func (pending *pendingWALTransaction) replayOperation(engine *Engine, operation walOperation) error {
	if pending == nil {
		return engine.applyWALOperation(operation)
	}
	pending.operations = append(pending.operations, operation)
	return nil
}

func inspectWALHeader(file *os.File) (uint64, int64, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return 0, 0, err
	}
	magic := make([]byte, len(walFileMagic))
	if _, err := io.ReadFull(file, magic); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			if _, seekErr := file.Seek(0, io.SeekStart); seekErr != nil {
				return 0, 0, seekErr
			}
			return 0, 0, nil
		}
		return 0, 0, err
	}
	if !bytes.Equal(magic, walFileMagic) {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return 0, 0, err
		}
		return 0, 0, nil
	}
	var generation uint64
	if err := binary.Read(file, binary.LittleEndian, &generation); err != nil {
		return 0, 0, err
	}
	return generation, walHeaderSize, nil
}

func writeWALHeader(file *os.File, generation uint64) error {
	if _, err := file.Write(walFileMagic); err != nil {
		return err
	}
	return binary.Write(file, binary.LittleEndian, generation)
}

func readWALRecord(file *os.File, recordOffset, remaining int64) ([]byte, int64, walRecordStatus, error) {
	if remaining <= 0 {
		return nil, 0, walRecordEOF, nil
	}
	if remaining < walRecordHeaderSize {
		return nil, 0, walRecordTornTail, nil
	}
	var header [walRecordHeaderSize]byte
	if _, err := io.ReadFull(file, header[:]); err != nil {
		return nil, 0, walRecordEOF, err
	}
	length := binary.LittleEndian.Uint32(header[0:4])
	checksum := binary.LittleEndian.Uint32(header[4:8])
	payloadSize := int64(length)
	if payloadSize > remaining-walRecordHeaderSize {
		return handleShortWALPayload(file, recordOffset+walRecordHeaderSize, remaining-walRecordHeaderSize)
	}
	if payloadSize == 0 {
		return handleZeroLengthWALRecord(file, checksum, remaining-walRecordHeaderSize)
	}
	return readWALPayload(file, payloadSize, checksum, remaining-walRecordHeaderSize)
}

func handleShortWALPayload(file *os.File, tailStart, trailing int64) ([]byte, int64, walRecordStatus, error) {
	hasValid, err := walTailHasValidRecord(file, tailStart, trailing)
	if err != nil {
		return nil, 0, walRecordEOF, err
	}
	if hasValid {
		return nil, 0, walRecordEOF, fmt.Errorf("corrupt WAL record before valid WAL data")
	}
	return nil, 0, walRecordTornTail, nil
}

const walRecoveryScanChunk = 64 * 1024

func walTailHasValidRecord(file *os.File, startOffset, remaining int64) (bool, error) {
	end := startOffset + remaining
	buffer := make([]byte, walRecoveryScanChunk+walRecordHeaderSize+1)
	for chunkStart := startOffset; chunkStart+walRecordHeaderSize < end; chunkStart += walRecoveryScanChunk {
		readSize := min(int64(len(buffer)), end-chunkStart)
		if _, err := io.ReadFull(io.NewSectionReader(file, chunkStart, readSize), buffer[:readSize]); err != nil {
			return false, err
		}
		scanLimit := min(int64(walRecoveryScanChunk), readSize-walRecordHeaderSize)
		for i := int64(0); i < scanLimit; i++ {
			found, err := validWALRecordInFile(file, chunkStart+i, end, buffer[i:readSize])
			if err != nil {
				return false, err
			}
			if found {
				return true, nil
			}
		}
	}
	return false, nil
}

func validWALRecordInFile(file *os.File, offset, end int64, available []byte) (bool, error) {
	length := binary.LittleEndian.Uint32(available[0:4])
	payloadStart := offset + walRecordHeaderSize
	if length == 0 || payloadStart+int64(length) > end || !validWALPayloadLead(available[walRecordHeaderSize]) {
		return false, nil
	}
	checksum := binary.LittleEndian.Uint32(available[4:8])
	if int64(walRecordHeaderSize)+int64(length) <= int64(len(available)) {
		payload := available[walRecordHeaderSize : walRecordHeaderSize+int(length)]
		return validWALPayloadBytes(payload, checksum), nil
	}
	return validWALPayloadSection(file, payloadStart, int64(length), checksum)
}

func validWALPayloadBytes(payload []byte, checksum uint32) bool {
	if crc32.ChecksumIEEE(payload) != checksum {
		return false
	}
	_, _, _, _, err := decodePayload(payload)
	return err == nil
}

func validWALPayloadSection(file *os.File, start, length int64, checksum uint32) (bool, error) {
	hasher := crc32.NewIEEE()
	if _, err := io.Copy(hasher, io.NewSectionReader(file, start, length)); err != nil {
		return false, err
	}
	if hasher.Sum32() != checksum {
		return false, nil
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(io.NewSectionReader(file, start, length), payload); err != nil {
		return false, err
	}
	_, _, _, _, err := decodePayload(payload)
	return err == nil, nil
}

func bytesContainValidWALRecord(data []byte) bool {
	limit := len(data) - walRecordHeaderSize
	for offset := 0; offset < limit; offset++ {
		if validWALRecordAt(data, offset) {
			return true
		}
	}
	return false
}

func validWALRecordAt(data []byte, offset int) bool {
	length := binary.LittleEndian.Uint32(data[offset : offset+4])
	if length == 0 || int64(offset)+walRecordHeaderSize+int64(length) > int64(len(data)) {
		return false
	}
	payload := data[offset+walRecordHeaderSize : offset+walRecordHeaderSize+int(length)]
	if !validWALPayloadLead(payload[0]) {
		return false
	}
	return validWALPayloadBytes(payload, binary.LittleEndian.Uint32(data[offset+4:offset+8]))
}

func validWALPayloadLead(lead byte) bool {
	switch lead {
	case walPayloadMagic, walInsert, walUpdate, walClear, walDelete:
		return true
	default:
		return false
	}
}

func handleZeroLengthWALRecord(file *os.File, checksum uint32, trailing int64) ([]byte, int64, walRecordStatus, error) {
	if checksum == 0 && trailingZeroTail(file, trailing) {
		return nil, 0, walRecordTornTail, nil
	}
	return nil, 0, walRecordEOF, io.ErrUnexpectedEOF
}

func trailingZeroTail(file *os.File, remaining int64) bool {
	buffer := make([]byte, 4096)
	for remaining > 0 {
		chunk := int64(len(buffer))
		if remaining < chunk {
			chunk = remaining
		}
		if _, err := io.ReadFull(file, buffer[:chunk]); err != nil {
			return false
		}
		for _, value := range buffer[:chunk] {
			if value != 0 {
				return false
			}
		}
		remaining -= chunk
	}
	return true
}

func readWALPayload(file *os.File, payloadSize int64, checksum uint32, maxPayload int64) ([]byte, int64, walRecordStatus, error) {
	payload := make([]byte, payloadSize)
	if _, err := io.ReadFull(file, payload); err != nil {
		return nil, 0, walRecordEOF, err
	}
	if crc32.ChecksumIEEE(payload) != checksum {
		if payloadSize == maxPayload && !bytesContainValidWALRecord(payload) {
			return nil, 0, walRecordTornTail, nil
		}
		return nil, 0, walRecordEOF, fmt.Errorf("corrupt WAL record checksum")
	}
	return payload, walRecordHeaderSize + payloadSize, walRecordOK, nil
}

func (e *Engine) applyWALOperation(operation walOperation) error {
	current, ok := e.tables[tableKey(operation.namespace, operation.table)]
	if !ok {
		return errMissingTable
	}
	switch operation.kind {
	case walInsert:
		return current.appendRow(operation.row)
	case walUpdate:
		return applyWALUpdate(current, operation.row)
	case walClear:
		clearTable(current)
		return nil
	case walDelete:
		if len(operation.row) == 0 {
			return io.ErrUnexpectedEOF
		}
		return current.deletePrimary(operation.row[0])
	default:
		return io.ErrUnexpectedEOF
	}
}

func applyWALUpdate(current *table, row []string) error {
	if len(row) == len(current.columns)+1 {
		previousPrimary := row[0]
		nextRow := row[1:]
		position, ok := current.primaryIdx[previousPrimary]
		if !ok {
			return errMissingRow
		}
		return current.replaceRow(position, nextRow)
	}
	if err := current.validateRow(row); err != nil {
		return err
	}
	position, ok := current.primaryIdx[current.primaryKey(row)]
	if !ok {
		return current.appendRow(row)
	}
	return current.replaceRow(position, row)
}
