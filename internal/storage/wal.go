package storage

import (
	"bufio"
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
	walRecordEOF walRecordStatus = iota
	walRecordTornTail
	walRecordOK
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

type walReplayResult struct {
	truncateOffset int64
	needsTruncate  bool
}

type walRecordRead struct {
	payload  []byte
	consumed int64
	status   walRecordStatus
}

func (e *Engine) replayWAL() error {
	if e.closed {
		return errClosed
	}
	file, err := os.Open(rowsWalPath(e.directory))
	if errorsIsNotExist(err) {
		if e.checkpoint.loaded {
			return fmt.Errorf("WAL is missing after checkpoint")
		}
		e.walGeneration = 0
		e.walHeaderSize = 0
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	return e.replayWALFile(file)
}

func (e *Engine) replayWALFile(file *os.File) error {
	generation, headerSize, err := inspectWALHeader(file)
	if err != nil {
		return err
	}
	e.walGeneration = generation
	e.walHeaderSize = headerSize
	start, err := e.walReplayStart(generation, headerSize)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if start < headerSize || start > info.Size() {
		return fmt.Errorf("checkpoint WAL offset %d is outside WAL size %d", start, info.Size())
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return err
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

func (e *Engine) replayWALRecords(file *os.File, start, fileSize int64) error {
	var pending *pendingWALTransaction
	offset := start
	committedEnd := start
	for {
		rec, err := readWALRecord(file, offset, fileSize-offset)
		if err != nil {
			return err
		}
		if rec.status == walRecordTornTail {
			e.walReplay = walReplayResult{truncateOffset: committedEnd, needsTruncate: true}
			return nil
		}
		if rec.status == walRecordEOF {
			if pending != nil {
				e.walReplay = walReplayResult{truncateOffset: committedEnd, needsTruncate: true}
			}
			return nil
		}
		offset += rec.consumed
		pending, err = e.applyWALRecord(pending, rec.payload)
		if err != nil {
			return err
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

func readWALRecord(file *os.File, recordOffset, remaining int64) (walRecordRead, error) {
	if remaining == 0 {
		return walRecordRead{}, nil
	}
	if remaining < walRecordHeaderSize {
		return walRecordRead{status: walRecordTornTail}, nil
	}
	var header [walRecordHeaderSize]byte
	if _, err := io.ReadFull(file, header[:]); err != nil {
		return walRecordRead{}, err
	}
	payloadSize := int64(binary.LittleEndian.Uint32(header[:]))
	checksum := binary.LittleEndian.Uint32(header[4:])
	payloadStart := recordOffset + walRecordHeaderSize
	trailing := remaining - walRecordHeaderSize
	if payloadSize > trailing {
		return handleShortWALPayload(file, payloadStart, trailing)
	}
	if payloadSize == 0 {
		return handleZeroLengthWALRecord(file, checksum, trailing)
	}
	return readWALPayload(file, payloadStart, payloadSize, checksum, trailing)
}

func handleShortWALPayload(file *os.File, tailStart, trailing int64) (walRecordRead, error) {
	hasValid, err := walTailHasValidRecord(file, tailStart, trailing, walRecoveryScanChunk)
	if err != nil {
		return walRecordRead{}, err
	}
	if hasValid {
		return walRecordRead{}, fmt.Errorf("corrupt WAL record before valid WAL data")
	}
	return walRecordRead{status: walRecordTornTail}, nil
}

const walRecoveryScanChunk = 65536

func walTailHasValidRecord(file *os.File, startOffset, remaining, chunkSize int64) (bool, error) {
	end := startOffset + remaining
	buffer := make([]byte, chunkSize+walRecordHeaderSize)
	for chunkStart := startOffset; chunkStart+walRecordHeaderSize < end; chunkStart += chunkSize {
		readSize := min(int64(len(buffer)), end-chunkStart)
		if _, err := io.ReadFull(io.NewSectionReader(file, chunkStart, readSize), buffer[:readSize]); err != nil {
			return false, err
		}
		scanLimit := min(chunkSize, readSize-walRecordHeaderSize)
		for i := int64(0); i < scanLimit; i++ {
			found, err := validWALRecordInFile(file, chunkStart+i, end, buffer[i:])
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
	length := int64(binary.LittleEndian.Uint32(available))
	payloadStart := offset + walRecordHeaderSize
	if payloadStart+length > end {
		return false, nil
	}
	return validWALPayloadSection(file, payloadStart, length, binary.LittleEndian.Uint32(available[4:]))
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

func handleZeroLengthWALRecord(file *os.File, checksum uint32, trailing int64) (walRecordRead, error) {
	if checksum == 0 && trailingZeroTail(file, trailing) {
		return walRecordRead{status: walRecordTornTail}, nil
	}
	return walRecordRead{}, io.ErrUnexpectedEOF
}

func trailingZeroTail(file *os.File, remaining int64) bool {
	reader := bufio.NewReader(io.LimitReader(file, remaining))
	for range remaining {
		value, err := reader.ReadByte()
		if err != nil || value != 0 {
			return false
		}
	}
	return true
}

func readWALPayload(file *os.File, payloadStart, payloadSize int64, checksum uint32, maxPayload int64) (walRecordRead, error) {
	payload := make([]byte, payloadSize)
	if _, err := io.ReadFull(file, payload); err != nil {
		return walRecordRead{}, err
	}
	if crc32.ChecksumIEEE(payload) != checksum {
		if payloadSize == maxPayload {
			return handleShortWALPayload(file, payloadStart, payloadSize)
		}
		return walRecordRead{}, fmt.Errorf("corrupt WAL record checksum")
	}
	return walRecordRead{payload: payload, consumed: walRecordHeaderSize + payloadSize, status: walRecordOK}, nil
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
