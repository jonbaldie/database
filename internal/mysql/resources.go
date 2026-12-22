package mysql

import (
	"errors"
	"sort"
	"strings"
	"sync"
	"time"
	"unsafe"
)

// ResourceUsage is the non-sensitive, server-wide evidence that diagnostics
// publishes. Current values fall when statements finish; peak and event
// counters are monotonic for the life of the server.
type ResourceUsage struct {
	ExecutionMemoryBytes      int64
	PeakExecutionMemoryBytes  int64
	TemporaryStorageBytes     int64
	PeakTemporaryStorageBytes int64
	SpillCount                int64
	SpillBytes                int64
	CancellationCount         int64
	TimeoutCount              int64
	MemoryExhaustionCount     int64
	TemporaryExhaustionCount  int64
}

type resourceLimits struct {
	memory    int64
	temporary int64
}

type resourceState struct {
	memory        int64
	peakMemory    int64
	temporary     int64
	peakTemporary int64
	spillCount    int64
	spillBytes    int64
}

// resourceManager owns server-wide resource ceilings that several concurrent
// statements share. A statement keeps its own usage in statementResources,
// then asks this manager to reserve the aggregate portion atomically.
type resourceManager struct {
	mu     sync.Mutex
	limits resourceLimits
	state  resourceState
	events resourceEvents
}

type resourceEvents struct {
	cancellations        int64
	timeouts             int64
	memoryExhaustions    int64
	temporaryExhaustions int64
}

func newResourceManager(config Config) *resourceManager {
	return &resourceManager{limits: resourceLimits{
		memory:    config.ResourceLimits.AggregateExecutionMemoryLimitBytes,
		temporary: config.ResourceLimits.AggregateTemporaryStorageLimitBytes,
	}}
}

func (m *resourceManager) reserveMemory(bytes int64) error {
	if bytes <= 0 || m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.limits.memory > 0 && m.state.memory+bytes > m.limits.memory {
		return aggregateExecutionMemoryLimitFailure()
	}
	m.state.memory += bytes
	if m.state.memory > m.state.peakMemory {
		m.state.peakMemory = m.state.memory
	}
	return nil
}

func (m *resourceManager) tryReserveMemory(bytes int64) bool {
	if bytes <= 0 || m == nil {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.limits.memory > 0 && m.state.memory+bytes > m.limits.memory {
		return false
	}
	m.state.memory += bytes
	if m.state.memory > m.state.peakMemory {
		m.state.peakMemory = m.state.memory
	}
	return true
}

func (m *resourceManager) releaseMemory(bytes int64) {
	if bytes <= 0 || m == nil {
		return
	}
	m.mu.Lock()
	m.state.memory -= bytes
	if m.state.memory < 0 {
		m.state.memory = 0
	}
	m.mu.Unlock()
}

func (m *resourceManager) reserveTemporary(bytes int64) error {
	if bytes <= 0 || m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.limits.temporary > 0 && m.state.temporary+bytes > m.limits.temporary {
		return aggregateTemporaryStorageLimitFailure()
	}
	m.state.temporary += bytes
	if m.state.temporary > m.state.peakTemporary {
		m.state.peakTemporary = m.state.temporary
	}
	return nil
}

func (m *resourceManager) releaseTemporary(bytes int64) {
	if bytes <= 0 || m == nil {
		return
	}
	m.mu.Lock()
	m.state.temporary -= bytes
	if m.state.temporary < 0 {
		m.state.temporary = 0
	}
	m.mu.Unlock()
}

func (m *resourceManager) recordSpill(bytes int64) {
	if m == nil || bytes <= 0 {
		return
	}
	m.mu.Lock()
	m.state.spillCount++
	m.state.spillBytes += bytes
	m.mu.Unlock()
}

func (m *resourceManager) recordFailure(kind string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	switch kind {
	case "statement_cancelled":
		m.events.cancellations++
	case "statement_timeout":
		m.events.timeouts++
	case "execution_memory_exhausted":
		m.events.memoryExhaustions++
	case "temporary_storage_exhausted":
		m.events.temporaryExhaustions++
	}
	m.mu.Unlock()
}

func (m *resourceManager) usage() ResourceUsage {
	if m == nil {
		return ResourceUsage{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return ResourceUsage{
		ExecutionMemoryBytes:      m.state.memory,
		PeakExecutionMemoryBytes:  m.state.peakMemory,
		TemporaryStorageBytes:     m.state.temporary,
		PeakTemporaryStorageBytes: m.state.peakTemporary,
		SpillCount:                m.state.spillCount,
		SpillBytes:                m.state.spillBytes,
		CancellationCount:         m.events.cancellations,
		TimeoutCount:              m.events.timeouts,
		MemoryExhaustionCount:     m.events.memoryExhaustions,
		TemporaryExhaustionCount:  m.events.temporaryExhaustions,
	}
}

// statementResources is the resource lifetime of one dispatched statement.
// It is created after command admission and is released before the next client
// command is accepted, so a failed statement cannot leak aggregate capacity.
type statementResources struct {
	mu         sync.Mutex
	manager    *resourceManager
	cancel     <-chan struct{}
	deadline   time.Time
	limits     resourceLimits
	state      resourceState
	spiller    func() error
	pendingRow *pendingJoinRow
	spans      stringSpanPool
	failure    string
	finalized  bool
}

const spanBlockMaxSize = 128

type stringSpan struct {
	base  *byte
	start uintptr
	end   uintptr
	count int
}

type spanBlock struct {
	spans []stringSpan
}

func (b spanBlock) lastEnd() uintptr {
	return b.spans[len(b.spans)-1].end
}

type stringSpanPool struct {
	blocks []spanBlock
}

type spanMerge struct {
	startBlock int
	startIdx   int
	endBlock   int
	endIdx     int
	merged     stringSpan
}

type pendingJoinRow struct {
	valuesPtr, lockPtr *string
	bytes              int64
	lockKey            string
	claimed            bool
}

func newStatementResources(manager *resourceManager, config Config, cancel <-chan struct{}) *statementResources {
	resources := &statementResources{
		manager: manager, cancel: cancel,
		limits: resourceLimits{memory: config.ResourceLimits.ExecutionMemoryLimitBytes, temporary: config.ResourceLimits.TemporaryStorageLimitBytes},
	}
	if config.ResourceLimits.StatementTimeout > 0 {
		resources.deadline = time.Now().Add(config.ResourceLimits.StatementTimeout)
	}
	return resources
}

func (r *statementResources) check() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.checkLocked()
}

func (r *statementResources) deadlineAt() time.Time {
	if r == nil {
		return time.Time{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.deadline
}

func (r *statementResources) checkLocked() error {
	if r.finalized {
		return nil
	}
	if r.cancel != nil {
		select {
		case <-r.cancel:
			return r.failLocked(queryCancelledFailure())
		default:
		}
	}
	if !r.deadline.IsZero() && !time.Now().Before(r.deadline) {
		return r.failLocked(statementTimeoutFailure())
	}
	return nil
}

func (r *statementResources) setSpiller(fn func() error) func() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	previous := r.spiller
	r.spiller = fn
	r.mu.Unlock()
	return previous
}

func (r *statementResources) trySpillForReservation(bytes int64) (bool, error) {
	r.mu.Lock()
	spiller := r.spiller
	r.mu.Unlock()
	if spiller == nil {
		return false, nil
	}
	if ok, err := tryReserveStatementMemory(r, bytes); err != nil || ok {
		return ok, err
	}
	return false, spiller()
}

func reserveStatementMemory(r *statementResources, bytes int64) error {
	if r == nil {
		return nil
	}
	if reserved, err := r.trySpillForReservation(bytes); err != nil || reserved {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkLocked(); err != nil {
		return err
	}
	if bytes <= 0 {
		return nil
	}
	return reserveStatementMemoryLocked(r, bytes)
}

func tryReserveStatementMemoryLocked(r *statementResources, bytes int64) (bool, error) {
	if err := r.checkLocked(); err != nil {
		return false, err
	}
	if bytes <= 0 {
		return true, nil
	}
	if r.limits.memory > 0 && r.state.memory+bytes > r.limits.memory {
		return false, nil
	}
	if !r.manager.tryReserveMemory(bytes) {
		return false, nil
	}
	r.state.memory += bytes
	if r.state.memory > r.state.peakMemory {
		r.state.peakMemory = r.state.memory
	}
	return true, nil
}

func tryReserveStatementMemory(r *statementResources, bytes int64) (bool, error) {
	if r == nil {
		return true, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return tryReserveStatementMemoryLocked(r, bytes)
}

func (r *statementResources) acquireString(s string) error {
	_, err := acquireStatementStringMode(r, s, true)
	return err
}

func (r *statementResources) tryAcquireString(s string) (bool, error) {
	return acquireStatementStringMode(r, s, false)
}

func (r *statementResources) releaseString(s string) {
	releaseStatementString(r, s)
}

func acquireStatementStringMode(r *statementResources, s string, allowSpill bool) (bool, error) {
	if r == nil || len(s) == 0 {
		return true, nil
	}
	ptr, want := unsafe.StringData(s), int64(len(s))
	r.mu.Lock()
	if ok, err := tryAcquireStatementStringLocked(r, ptr, want); err != nil || ok || !allowSpill {
		r.mu.Unlock()
		return ok, err
	}
	spiller := r.spiller
	r.mu.Unlock()
	if spiller != nil {
		if err := spiller(); err != nil {
			return false, err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return commitAcquireStatementStringLocked(r, ptr, want)
}

func stringSpanBounds(ptr *byte, want int64) (uintptr, uintptr) {
	start := uintptr(unsafe.Pointer(ptr))
	return start, start + uintptr(want)
}

func (p *stringSpanPool) findCovering(start, end uintptr) (int, int) {
	blockCount := len(p.blocks)
	blockIndex := sort.Search(blockCount, func(i int) bool { return p.blocks[i].lastEnd() > start })
	if blockIndex >= blockCount {
		return -1, -1
	}
	spans := p.blocks[blockIndex].spans
	spanIndex := sort.Search(len(spans), func(i int) bool { return spans[i].end > start })
	if spanIndex < len(spans) && spans[spanIndex].start <= start && end <= spans[spanIndex].end {
		return blockIndex, spanIndex
	}
	return -1, -1
}

func (p *stringSpanPool) planMerge(base *byte, start, end uintptr) (spanMerge, int64) {
	blockCount := len(p.blocks)
	startBlock := sort.Search(blockCount, func(i int) bool { return p.blocks[i].lastEnd() > start })
	if startBlock >= blockCount {
		return spanMerge{
			startBlock: blockCount, endBlock: blockCount,
			merged: stringSpan{base: base, start: start, end: end, count: 1},
		}, int64(end - start)
	}
	startIdx := sort.Search(len(p.blocks[startBlock].spans), func(i int) bool { return p.blocks[startBlock].spans[i].end > start })
	b, i := startBlock, startIdx
	newBase, newStart, newEnd := base, start, end
	var oldBytes int64
	oldCount := 0
	for b < blockCount {
		span := p.blocks[b].spans[i]
		if span.start >= end {
			break
		}
		if span.start < newStart {
			newBase, newStart = span.base, span.start
		}
		newEnd = max(newEnd, span.end)
		oldBytes += int64(span.end - span.start)
		oldCount += span.count
		i++
		if i == len(p.blocks[b].spans) {
			b++
			i = 0
		}
	}
	merged := stringSpan{base: newBase, start: newStart, end: newEnd, count: oldCount + 1}
	return spanMerge{startBlock: startBlock, startIdx: startIdx, endBlock: b, endIdx: i, merged: merged}, int64(newEnd-newStart) - oldBytes
}

func spliceSpans(spans []stringSpan, lo, hi int, merged stringSpan) []stringSpan {
	if hi == lo+1 {
		spans[lo] = merged
		return spans
	}
	if hi == lo {
		spans = append(spans, stringSpan{})
		copy(spans[lo+1:], spans[lo:])
		spans[lo] = merged
		return spans
	}
	spans[lo] = merged
	copy(spans[lo+1:], spans[hi:])
	newLen := len(spans) - (hi - lo - 1)
	clear(spans[newLen:])
	return spans[:newLen]
}

func (p *stringSpanPool) splitBlock(blockIndex int) {
	spans := p.blocks[blockIndex].spans
	if len(spans) <= spanBlockMaxSize {
		return
	}
	mid := len(spans) / 2
	right := append([]stringSpan(nil), spans[mid:]...)
	clear(spans[mid:])
	p.blocks[blockIndex].spans = spans[:mid]
	p.blocks = append(p.blocks, spanBlock{})
	copy(p.blocks[blockIndex+2:], p.blocks[blockIndex+1:])
	p.blocks[blockIndex+1] = spanBlock{spans: right}
}

func (p *stringSpanPool) applyMerge(m spanMerge) {
	if m.startBlock == len(p.blocks) {
		if len(p.blocks) == 0 {
			p.blocks = append(p.blocks, spanBlock{spans: []stringSpan{m.merged}})
			return
		}
		last := len(p.blocks) - 1
		p.blocks[last].spans = append(p.blocks[last].spans, m.merged)
		p.splitBlock(last)
		return
	}
	if m.startBlock == m.endBlock {
		p.blocks[m.startBlock].spans = spliceSpans(p.blocks[m.startBlock].spans, m.startIdx, m.endIdx, m.merged)
		p.splitBlock(m.startBlock)
		return
	}
	clear(p.blocks[m.startBlock].spans[m.startIdx:])
	p.blocks[m.startBlock].spans = append(p.blocks[m.startBlock].spans[:m.startIdx], m.merged)
	if m.endBlock < len(p.blocks) && m.endIdx > 0 {
		p.blocks[m.endBlock].spans = append([]stringSpan(nil), p.blocks[m.endBlock].spans[m.endIdx:]...)
	}
	removeCount := m.endBlock - m.startBlock - 1
	if removeCount > 0 {
		copy(p.blocks[m.startBlock+1:], p.blocks[m.endBlock:])
		clear(p.blocks[len(p.blocks)-removeCount:])
		p.blocks = p.blocks[:len(p.blocks)-removeCount]
	}
	p.splitBlock(m.startBlock)
}

func (p *stringSpanPool) release(start, end uintptr) int64 {
	blockIndex, spanIndex := p.findCovering(start, end)
	if blockIndex < 0 {
		return 0
	}
	spans := p.blocks[blockIndex].spans
	if spans[spanIndex].count > 1 {
		spans[spanIndex].count--
		return 0
	}
	released := int64(spans[spanIndex].end - spans[spanIndex].start)
	copy(spans[spanIndex:], spans[spanIndex+1:])
	spans[len(spans)-1] = stringSpan{}
	spans = spans[:len(spans)-1]
	if len(spans) > 0 {
		p.blocks[blockIndex].spans = spans
		return released
	}
	copy(p.blocks[blockIndex:], p.blocks[blockIndex+1:])
	p.blocks[len(p.blocks)-1] = spanBlock{}
	p.blocks = p.blocks[:len(p.blocks)-1]
	return released
}

func tryAcquireStatementStringLocked(r *statementResources, ptr *byte, want int64) (bool, error) {
	start, end := stringSpanBounds(ptr, want)
	if blockIndex, spanIndex := r.spans.findCovering(start, end); blockIndex >= 0 {
		r.spans.blocks[blockIndex].spans[spanIndex].count++
		return true, nil
	}
	merge, delta := r.spans.planMerge(ptr, start, end)
	ok, err := tryReserveStatementMemoryLocked(r, delta)
	if err != nil || !ok {
		return ok, err
	}
	r.spans.applyMerge(merge)
	return true, nil
}

func commitAcquireStatementStringLocked(r *statementResources, ptr *byte, want int64) (bool, error) {
	start, end := stringSpanBounds(ptr, want)
	if blockIndex, spanIndex := r.spans.findCovering(start, end); blockIndex >= 0 {
		r.spans.blocks[blockIndex].spans[spanIndex].count++
		return true, nil
	}
	if err := r.checkLocked(); err != nil {
		return false, err
	}
	merge, delta := r.spans.planMerge(ptr, start, end)
	if err := reserveStatementMemoryLocked(r, delta); err != nil {
		return false, err
	}
	r.spans.applyMerge(merge)
	return true, nil
}

func releaseStatementStringLocked(r *statementResources, ptr *byte, want int64) int64 {
	start, end := stringSpanBounds(ptr, want)
	return r.spans.release(start, end)
}

func releaseStatementString(r *statementResources, s string) {
	if r == nil || len(s) == 0 {
		return
	}
	ptr, want := unsafe.StringData(s), int64(len(s))
	r.mu.Lock()
	bytes := releaseStatementStringLocked(r, ptr, want)
	r.mu.Unlock()
	if bytes > 0 {
		releaseStatementMemory(r, bytes)
	}
}

func acquireStatementStringsMode(r *statementResources, values []string, allowSpill bool) (bool, error) {
	for i, s := range values {
		ok, err := acquireStatementStringMode(r, s, allowSpill)
		if err != nil || !ok {
			releaseStatementStrings(r, values[:i])
			return ok, err
		}
	}
	return true, nil
}

func releaseStatementStrings(r *statementResources, values []string) {
	for _, s := range values {
		releaseStatementString(r, s)
	}
}

func acquireStatementExprStringsMode(r *statementResources, values []exprValue, allowSpill bool) (bool, error) {
	for i, v := range values {
		ok, err := acquireStatementStringMode(r, v.s, allowSpill)
		if err != nil || !ok {
			releaseStatementExprStrings(r, values[:i])
			return ok, err
		}
	}
	return true, nil
}

func releaseStatementExprStrings(r *statementResources, values []exprValue) {
	for _, v := range values {
		releaseStatementString(r, v.s)
	}
}

func acquireStringSlices(r *statementResources, slices [][]string, allowSpill bool) (bool, error) {
	for i, slice := range slices {
		if ok, err := acquireStatementStringsMode(r, slice, allowSpill); err != nil || !ok {
			for j := 0; j < i; j++ {
				releaseStatementStrings(r, slices[j])
			}
			return ok, err
		}
	}
	return true, nil
}

func acquireExprSlices(r *statementResources, slices [][]exprValue, allowSpill bool) (bool, error) {
	for i, slice := range slices {
		if ok, err := acquireStatementExprStringsMode(r, slice, allowSpill); err != nil || !ok {
			for j := 0; j < i; j++ {
				releaseStatementExprStrings(r, slices[j])
			}
			return ok, err
		}
	}
	return true, nil
}

func acquireResultStringsMode(r *statementResources, result relationalResultRow, skipLastLock, allowSpill bool) (bool, error) {
	lockKeys := result.source.lockKeys
	if skipLastLock && len(lockKeys) > 0 {
		lockKeys = lockKeys[:len(lockKeys)-1]
	}
	stringSlices := [3][]string{result.source.values, lockKeys, result.values}
	if ok, err := acquireStringSlices(r, stringSlices[:], allowSpill); err != nil || !ok {
		return ok, err
	}
	exprSlices := [2][]exprValue{result.projections, result.orders}
	if ok, err := acquireExprSlices(r, exprSlices[:], allowSpill); err != nil || !ok {
		for _, s := range stringSlices {
			releaseStatementStrings(r, s)
		}
		return ok, err
	}
	return true, nil
}

func releaseResultStrings(r *statementResources, result relationalResultRow) {
	if r == nil {
		return
	}
	releaseStatementStrings(r, result.source.values)
	releaseStatementStrings(r, result.source.lockKeys)
	releaseStatementStrings(r, result.values)
	releaseStatementExprStrings(r, result.projections)
	releaseStatementExprStrings(r, result.orders)
}

func reserveTransientRow(r *statementResources, row relationRow) (func(), error) {
	if r == nil {
		return func() {}, nil
	}
	header := int64(relationRowHeaderMemory(row))
	if err := reserveStatementMemory(r, header); err != nil {
		return nil, err
	}
	lockKey := joinCandidateLockKey(row)
	if err := r.acquireString(lockKey); err != nil {
		releaseStatementMemory(r, header)
		return nil, err
	}
	pending := &pendingJoinRow{
		valuesPtr: unsafe.SliceData(row.values),
		lockPtr:   unsafe.SliceData(row.lockKeys),
		bytes:     header,
		lockKey:   lockKey,
	}
	prev := pushPendingRow(r, pending)
	return func() {
		if !releasePendingRow(r, prev, pending) {
			releaseStatementString(r, lockKey)
		}
	}, nil
}

func pushPendingRow(r *statementResources, pending *pendingJoinRow) *pendingJoinRow {
	r.mu.Lock()
	prev := r.pendingRow
	r.pendingRow = pending
	r.mu.Unlock()
	return prev
}

func releasePendingRow(r *statementResources, prev, pending *pendingJoinRow) bool {
	r.mu.Lock()
	r.pendingRow = prev
	claimed := pending.claimed
	var unclaimed int64
	if !claimed {
		unclaimed = pending.bytes
	}
	r.mu.Unlock()
	releaseStatementMemory(r, unclaimed)
	return claimed
}

func pendingRowPreview(r *statementResources, row relationRow) (int64, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.pendingRow
	if p == nil || p.claimed || p.valuesPtr != unsafe.SliceData(row.values) || p.lockPtr != unsafe.SliceData(row.lockKeys) {
		return 0, false
	}
	return p.bytes, len(p.lockKey) > 0
}

func pendingRowCommit(r *statementResources, row relationRow) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	p := r.pendingRow
	if p == nil || p.claimed || p.valuesPtr != unsafe.SliceData(row.values) || p.lockPtr != unsafe.SliceData(row.lockKeys) {
		return 0
	}
	p.claimed = true
	if len(p.lockKey) == 0 {
		return 0
	}
	return releaseStatementStringLocked(r, unsafe.StringData(p.lockKey), int64(len(p.lockKey)))
}

func acquireRetainedRow(r *statementResources, row relationRow) (int64, error) {
	header := int64(relationRowHeaderMemory(row))
	if r == nil {
		return header, nil
	}
	claimed, skipLastLock := pendingRowPreview(r, row)
	delta := header - claimed
	if err := reserveStatementMemory(r, delta); err != nil {
		return 0, err
	}
	if _, err := acquireStatementStringsMode(r, row.values, true); err != nil {
		releaseStatementMemory(r, delta)
		return 0, err
	}
	lockKeys := row.lockKeys
	if skipLastLock && len(lockKeys) > 0 {
		lockKeys = lockKeys[:len(lockKeys)-1]
	}
	if _, err := acquireStatementStringsMode(r, lockKeys, true); err != nil {
		releaseStatementStrings(r, row.values)
		releaseStatementMemory(r, delta)
		return 0, err
	}
	return header + pendingRowCommit(r, row), nil
}

func releaseRetainedRow(r *statementResources, row relationRow) {
	if r == nil {
		return
	}
	releaseStatementStrings(r, row.values)
	releaseStatementStrings(r, row.lockKeys)
}

func acquireRetainedResult(r *statementResources, result relationalResultRow) (int64, error) {
	header := int64(resultRowHeaderMemory(result))
	if r == nil {
		return header, nil
	}
	claimed, skipLastLock := pendingRowPreview(r, result.source)
	delta := header - claimed
	if err := reserveStatementMemory(r, delta); err != nil {
		return 0, err
	}
	if _, err := acquireResultStringsMode(r, result, skipLastLock, true); err != nil {
		releaseStatementMemory(r, delta)
		return 0, err
	}
	return header + pendingRowCommit(r, result.source), nil
}

func tryAcquireRetainedResult(r *statementResources, result relationalResultRow) (int64, bool, error) {
	header := int64(resultRowHeaderMemory(result))
	if r == nil {
		return header, true, nil
	}
	claimed, skipLastLock := pendingRowPreview(r, result.source)
	delta := header - claimed
	ok, err := tryReserveStatementMemory(r, delta)
	if err != nil || !ok {
		return 0, ok, err
	}
	ok, err = acquireResultStringsMode(r, result, skipLastLock, false)
	if err != nil || !ok {
		releaseStatementMemory(r, delta)
		return 0, ok, err
	}
	return header + pendingRowCommit(r, result.source), true, nil
}

// observeMemory records the current size of one retained working set. It only
// reserves the growth above the previous high-water mark, which makes a chain
// of reshaping operators pay for its peak rather than the sum of each stage.
func observeStatementMemory(r *statementResources, bytes int64) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkLocked(); err != nil {
		return err
	}
	if bytes <= r.state.memory {
		return nil
	}
	return reserveStatementMemoryLocked(r, bytes-r.state.memory)
}

func reserveStatementMemoryLocked(r *statementResources, bytes int64) error {
	if r.limits.memory > 0 && r.state.memory+bytes > r.limits.memory {
		return r.failLocked(executionMemoryLimitFailure())
	}
	if err := r.manager.reserveMemory(bytes); err != nil {
		return r.failLocked(err)
	}
	r.state.memory += bytes
	if r.state.memory > r.state.peakMemory {
		r.state.peakMemory = r.state.memory
	}
	return nil
}

func releaseStatementMemory(r *statementResources, bytes int64) {
	if r == nil || bytes <= 0 {
		return
	}
	r.mu.Lock()
	if bytes > r.state.memory {
		bytes = r.state.memory
	}
	r.state.memory -= bytes
	r.mu.Unlock()
	r.manager.releaseMemory(bytes)
}

func reserveStatementTemporary(r *statementResources, bytes int64) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.checkLocked(); err != nil {
		return err
	}
	if bytes <= 0 {
		return nil
	}
	if r.limits.temporary > 0 && r.state.temporary+bytes > r.limits.temporary {
		return r.failLocked(temporaryStorageLimitFailure())
	}
	if err := r.manager.reserveTemporary(bytes); err != nil {
		return r.failLocked(err)
	}
	r.state.temporary += bytes
	if r.state.temporary > r.state.peakTemporary {
		r.state.peakTemporary = r.state.temporary
	}
	return nil
}

func releaseStatementTemporary(r *statementResources, bytes int64) {
	if r == nil || bytes <= 0 {
		return
	}
	r.mu.Lock()
	if bytes > r.state.temporary {
		bytes = r.state.temporary
	}
	r.state.temporary -= bytes
	r.mu.Unlock()
	r.manager.releaseTemporary(bytes)
}

func recordStatementSpill(r *statementResources, bytes int64) {
	if r == nil || bytes <= 0 {
		return
	}
	r.mu.Lock()
	r.state.spillCount++
	r.state.spillBytes += bytes
	r.mu.Unlock()
	r.manager.recordSpill(bytes)
}

func statementResourceSnapshot(r *statementResources) resourceStateSnapshot {
	if r == nil {
		return resourceStateSnapshot{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return resourceStateSnapshot{
		peakMemory: r.state.peakMemory, temporary: r.state.peakTemporary,
		spillCount: r.state.spillCount, spillBytes: r.state.spillBytes, failure: r.failure,
	}
}

func (r *statementResources) failLocked(err error) error {
	kind := resourceFailureKind(err)
	if r.failure == "" && kind != "" {
		r.failure = kind
		r.manager.recordFailure(kind)
	}
	return err
}

type resourceStateSnapshot struct {
	peakMemory int64
	temporary  int64
	spillCount int64
	spillBytes int64
	failure    string
}

func resourceFailureKind(err error) string {
	var failure sqlFailure
	if !errors.As(err, &failure) {
		return ""
	}
	switch failure.code {
	case 1317:
		return "statement_cancelled"
	case 3024:
		return "statement_timeout"
	case 1114:
		if strings.Contains(failure.message, "temporary") {
			return "temporary_storage_exhausted"
		}
		return "execution_memory_exhausted"
	default:
		return ""
	}
}

func closeStatementResources(r *statementResources) {
	if r == nil {
		return
	}
	r.mu.Lock()
	memory, temporary := r.state.memory, r.state.temporary
	r.state.memory, r.state.temporary = 0, 0
	r.pendingRow, r.spans = nil, stringSpanPool{}
	r.mu.Unlock()
	r.manager.releaseMemory(memory)
	r.manager.releaseTemporary(temporary)
}

// finalizeStatementResources marks a successfully published commit as the
// statement's final observable boundary. A cancellation or deadline arriving
// after that point cannot retroactively reject durable work.
func finalizeStatementResources(r *statementResources) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.finalized = true
	r.mu.Unlock()
}

func syncSliceSpareCapacity(r *statementResources, spareReserved *int64, spareSlots int, slotSize uintptr) error {
	if r == nil {
		return nil
	}
	want := int64(spareSlots) * int64(slotSize)
	delta := want - *spareReserved
	if delta > 0 {
		if err := reserveStatementMemory(r, delta); err != nil {
			return err
		}
	} else if delta < 0 {
		releaseStatementMemory(r, -delta)
	}
	*spareReserved = want
	return nil
}

func bucketSliceDeltaBytes(found bool, prevCap, newCap int, keySize, sliceSize, elemSize uintptr) int64 {
	delta := int64(newCap-prevCap) * int64(elemSize)
	if !found {
		delta += int64(keySize) + int64(sliceSize)
	}
	return delta
}

func queryResultRowOverhead(row []string, nulls []bool) int64 {
	return int64(cap(nulls)) + int64(cap(row))*int64(relationStringHeaderBytes)
}

func queryResultSliceHeaderBytes(rowCap, nullCap, acquiredCap int) int64 {
	return int64(rowCap)*int64(unsafe.Sizeof([]string{})) +
		int64(nullCap)*int64(unsafe.Sizeof([]bool{})) +
		int64(acquiredCap)*int64(relationStringHeaderBytes)
}

func acquireQueryResultMemory(r *statementResources, rows [][]string, nulls [][]bool) (func(), error) {
	if r == nil {
		return nil, nil
	}
	overhead := int64(cap(rows))*int64(unsafe.Sizeof([]string{})) + int64(cap(nulls))*int64(unsafe.Sizeof([]bool{}))
	cellCount := 0
	for _, rowNulls := range nulls {
		overhead += int64(cap(rowNulls))
	}
	for _, row := range rows {
		overhead += int64(cap(row)) * int64(relationStringHeaderBytes)
		cellCount += len(row)
	}
	overhead += int64(cellCount) * int64(relationStringHeaderBytes)
	if err := reserveStatementMemory(r, overhead); err != nil {
		return nil, err
	}
	return acquirePreReservedQueryResultMemory(r, rows, cellCount, overhead)
}

func acquirePreReservedQueryResultMemory(r *statementResources, rows [][]string, cellCount int, overhead int64) (func(), error) {
	if r == nil {
		return nil, nil
	}
	acquired := make([]string, 0, cellCount)
	for _, row := range rows {
		if _, err := acquireStatementStringsMode(r, row, true); err != nil {
			releaseStatementStrings(r, acquired)
			releaseStatementMemory(r, overhead)
			return nil, err
		}
		acquired = append(acquired, row...)
	}
	return func() {
		releaseStatementStrings(r, acquired)
		releaseStatementMemory(r, overhead)
	}, nil
}

func (s *session) statementResources() *statementResources {
	if s == nil {
		return nil
	}
	return s.resources
}

func (s *session) checkStatementResources() error {
	if s == nil {
		return nil
	}
	return s.resources.check()
}

func (s *session) observeBufferedMemory(bytes int) error {
	if s == nil {
		return nil
	}
	return observeStatementMemory(s.resources, int64(bytes))
}

func (s *session) reserveDeliveredRow(values []string, nulls []bool) (func(), error) {
	if s == nil || s.resources == nil {
		return func() {}, nil
	}
	release, err := acquireQueryResultMemory(s.resources, [][]string{values}, [][]bool{nulls})
	if err != nil {
		return nil, err
	}
	if release == nil {
		return func() {}, nil
	}
	return release, nil
}

func (s *session) resourceSnapshot() resourceStateSnapshot {
	if s == nil {
		return resourceStateSnapshot{}
	}
	return statementResourceSnapshot(s.resources)
}

func statementTimeoutFailure() error {
	return sqlFailure{3024, "HY000", "Query execution was interrupted, maximum statement execution time exceeded"}
}

func executionMemoryLimitFailure() error {
	return sqlFailure{1114, "HY000", "execution memory limit exceeded"}
}

func aggregateExecutionMemoryLimitFailure() error {
	return sqlFailure{1114, "HY000", "aggregate execution memory limit exceeded"}
}

func temporaryStorageLimitFailure() error {
	return sqlFailure{1114, "HY000", "temporary storage limit exceeded"}
}

func aggregateTemporaryStorageLimitFailure() error {
	return sqlFailure{1114, "HY000", "aggregate temporary storage limit exceeded"}
}
