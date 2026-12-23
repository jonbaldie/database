package mysql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"unsafe"
)

func newTestStatementResources(limit int64) (*resourceManager, *statementResources) {
	cfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          limit,
		AggregateExecutionMemoryLimitBytes: limit,
	}}
	mgr := newResourceManager(cfg)
	return mgr, newStatementResources(mgr, cfg, nil)
}

func newTestStatementResourcesPair(stmtLimit, aggLimit int64) (*resourceManager, *statementResources, *statementResources) {
	cfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          stmtLimit,
		AggregateExecutionMemoryLimitBytes: aggLimit,
	}}
	mgr := newResourceManager(cfg)
	return mgr, newStatementResources(mgr, cfg, nil), newStatementResources(mgr, cfg, nil)
}

func runStatementWithLimit(t *testing.T, executor *textStatementExecutor, query string, limit int64) (*queryResult, error) {
	t.Helper()
	srv := executor.session.server
	srv.config.ResourceLimits.ExecutionMemoryLimitBytes = limit
	srv.config.ResourceLimits.AggregateExecutionMemoryLimitBytes = limit
	srv.resources = newResourceManager(srv.config)
	res := newStatementResources(srv.resources, srv.config, nil)
	executor.session.resources = res
	defer func() {
		executor.session.resources = nil
		closeStatementResources(res)
	}()
	got, err := executeStatement(executor, query)
	if err != nil {
		if live := srv.resources.usage().ExecutionMemoryBytes; live != 0 {
			t.Fatalf("query %q limit=%d leaked %d bytes on error %v", query, limit, live, err)
		}
		return nil, err
	}
	got.close()
	if live := srv.resources.usage().ExecutionMemoryBytes; live != 0 {
		t.Fatalf("query %q limit=%d leaked %d bytes after close", query, limit, live)
	}
	return got, nil
}

func walkExplainPlanJSON(t *testing.T, raw string, visit func(node map[string]any)) {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("unmarshal explain JSON: %v", err)
	}
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		if node == nil {
			return
		}
		visit(node)
		children, _ := node["children"].([]any)
		for _, child := range children {
			walk(child.(map[string]any))
		}
	}
	walk(doc["plan"].(map[string]any))
}

func TestIssue662AccountingStringSpanPoolAndResources(t *testing.T) {
	t.Run("span_pool_merge_split_and_release", func(t *testing.T) {
		mgr, res := newTestStatementResources(1 << 20)
		defer closeStatementResources(res)

		parent := freshString(strings.Repeat("abcdefgh", 600))
		if b, i := res.spans.findCovering(0, 4); b != -1 || i != -1 {
			t.Fatalf("empty findCovering = (%d,%d), want (-1,-1)", b, i)
		}

		s1 := parent[0:4]
		s2 := parent[8:12]
		s3 := parent[20:24]
		sBridge := parent[2:10]
		if err := res.acquireString(s1); err != nil {
			t.Fatalf("acquire s1: %v", err)
		}
		if err := res.acquireString(s2); err != nil {
			t.Fatalf("acquire s2: %v", err)
		}
		if err := res.acquireString(s3); err != nil {
			t.Fatalf("acquire s3: %v", err)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != 12 {
			t.Fatalf("after s1+s2+s3 bytes = %d, want 12", got)
		}
		s1Ext := parent[0:6]
		if err := res.acquireString(s1Ext); err != nil {
			t.Fatalf("acquire s1Ext: %v", err)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != 14 {
			t.Fatalf("after s1Ext bytes = %d, want 14", got)
		}
		if err := res.acquireString(sBridge); err != nil {
			t.Fatalf("acquire sBridge: %v", err)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != 16 {
			t.Fatalf("after bridge bytes = %d, want 16", got)
		}
		if len(res.spans.blocks) != 1 || len(res.spans.blocks[0].spans) != 2 || res.spans.blocks[0].spans[0].count != 4 {
			t.Fatalf("unexpected merged spans: %+v", res.spans.blocks)
		}

		sAdj := parent[12:16]
		if err := res.acquireString(sAdj); err != nil {
			t.Fatalf("acquire sAdj: %v", err)
		}
		if len(res.spans.blocks[0].spans) != 3 {
			t.Fatalf("adjacent span should stay separate, got %d spans", len(res.spans.blocks[0].spans))
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != 20 {
			t.Fatalf("after sAdj bytes = %d, want 20", got)
		}

		res.releaseString(sAdj)
		res.releaseString(s3)
		res.releaseString(s1)
		res.releaseString(s1Ext)
		if got := mgr.usage().ExecutionMemoryBytes; got != 12 {
			t.Fatalf("after releasing 2 of 4 refs bytes = %d, want 12", got)
		}
		res.releaseString(s2)
		res.releaseString(sBridge)
		if got := mgr.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("after releasing all merged refs bytes = %d, want 0", got)
		}
		if got := res.spans.release(uintptr(unsafe.Pointer(unsafe.StringData(s1))), uintptr(unsafe.Pointer(unsafe.StringData(s1)))+4); got != 0 {
			t.Fatalf("release unknown span = %d, want 0", got)
		}

		subs := make([]string, 0, spanBlockMaxSize*2+20)
		for i := 0; i < spanBlockMaxSize+1; i++ {
			sub := parent[i*16 : i*16+4]
			if err := res.acquireString(sub); err != nil {
				t.Fatalf("acquire sub %d: %v", i, err)
			}
			subs = append(subs, sub)
		}
		if len(res.spans.blocks) != 2 {
			t.Fatalf("blocks after %d spans = %d, want 2", spanBlockMaxSize+1, len(res.spans.blocks))
		}
		if got := len(res.spans.blocks[0].spans); got != (spanBlockMaxSize+1)/2 {
			t.Fatalf("left split len = %d, want %d", got, (spanBlockMaxSize+1)/2)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != int64((spanBlockMaxSize+1)*4) {
			t.Fatalf("after split bytes = %d, want %d", got, (spanBlockMaxSize+1)*4)
		}

		for i := spanBlockMaxSize + 1; i < spanBlockMaxSize*2+20; i++ {
			sub := parent[i*16 : i*16+4]
			if err := res.acquireString(sub); err != nil {
				t.Fatalf("acquire sub %d: %v", i, err)
			}
			subs = append(subs, sub)
		}
		if len(res.spans.blocks) < 4 {
			t.Fatalf("expected >=4 blocks, got %d", len(res.spans.blocks))
		}

		startOfBlock1 := res.spans.blocks[1].spans[0].start
		endOfBlock1 := res.spans.blocks[1].spans[0].end
		if b, idx := res.spans.findCovering(startOfBlock1, endOfBlock1); b != 1 || idx != 0 {
			t.Fatalf("findCovering block 1 = (%d,%d), want (1,0)", b, idx)
		}
		if b, idx := res.spans.findCovering(startOfBlock1, endOfBlock1+1); b != -1 || idx != -1 {
			t.Fatalf("findCovering miss = (%d,%d), want (-1,-1)", b, idx)
		}

		firstInB0 := 10
		midInB3 := len(subs) - 5
		mega := parent[firstInB0*16+2 : midInB3*16+2]
		if err := res.acquireString(mega); err != nil {
			t.Fatalf("acquire mega span: %v", err)
		}
		if len(res.spans.blocks) != 2 {
			t.Fatalf("blocks after cross-block merge = %d, want 2", len(res.spans.blocks))
		}
		if len(res.spans.blocks[1].spans) != 4 {
			t.Fatalf("tail spans remaining in endBlock = %d, want 4", len(res.spans.blocks[1].spans))
		}
		expectedBytes := int64(firstInB0*4) + int64((midInB3-firstInB0)*16+4) + int64(4*4)
		if got := mgr.usage().ExecutionMemoryBytes; got != expectedBytes {
			t.Fatalf("after mega merge bytes = %d, want %d", got, expectedBytes)
		}
		res.releaseString(mega)
		for _, sub := range subs {
			res.releaseString(sub)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != 0 || len(res.spans.blocks) != 0 {
			t.Fatalf("after releasing all spans: bytes=%d blocks=%d", got, len(res.spans.blocks))
		}
	})

	t.Run("reservation_spiller_and_commit_paths", func(t *testing.T) {
		if err := reserveStatementMemory(nil, 10); err != nil {
			t.Fatalf("nil reserve: %v", err)
		}
		if ok, err := tryReserveStatementMemory(nil, 10); !ok || err != nil {
			t.Fatalf("nil tryReserve = (%v,%v), want (true,nil)", ok, err)
		}
		if ok, err := acquireStatementStringMode(nil, "abc", true); !ok || err != nil {
			t.Fatalf("nil acquireString = (%v,%v)", ok, err)
		}
		releaseStatementString(nil, "abc")

		mgr, r1, r2 := newTestStatementResourcesPair(20, 25)
		defer closeStatementResources(r1)
		defer closeStatementResources(r2)

		if err := reserveStatementMemory(r1, 20); err != nil {
			t.Fatalf("reserve exact limit: %v", err)
		}
		if ok, err := tryReserveStatementMemory(r1, 0); !ok || err != nil {
			t.Fatalf("tryReserve 0 at limit = (%v,%v), want (true,nil)", ok, err)
		}
		if ok, err := tryReserveStatementMemory(r1, -1); !ok || err != nil {
			t.Fatalf("tryReserve -1 at limit = (%v,%v), want (true,nil)", ok, err)
		}
		if ok, err := tryReserveStatementMemory(r1, 1); ok || err != nil {
			t.Fatalf("tryReserve 1 over stmt limit = (%v,%v), want (false,nil)", ok, err)
		}
		if ok, err := tryReserveStatementMemory(r2, 6); ok || err != nil {
			t.Fatalf("tryReserve 6 over global limit = (%v,%v), want (false,nil)", ok, err)
		}
		if ok, err := tryReserveStatementMemory(r2, 5); !ok || err != nil {
			t.Fatalf("tryReserve 5 at global limit = (%v,%v), want (true,nil)", ok, err)
		}
		releaseStatementMemory(r2, 5)

		spillErr := errors.New("spill failed")
		r1.setSpiller(func() error { return spillErr })
		if err := reserveStatementMemory(r1, 1); !errors.Is(err, spillErr) {
			t.Fatalf("reserve with failing spiller = %v, want %v", err, spillErr)
		}
		if ok, err := acquireStatementStringMode(r1, freshString("1234"), false); ok || err != nil {
			t.Fatalf("allowSpill=false over limit = (%v,%v), want (false,nil)", ok, err)
		}
		if ok, err := acquireStatementStringMode(r1, freshString("1234"), true); ok || !errors.Is(err, spillErr) {
			t.Fatalf("allowSpill=true failing spiller = (%v,%v), want (false,spillErr)", ok, err)
		}

		spilled := 0
		r1.setSpiller(func() error {
			spilled++
			releaseStatementMemory(r1, 10)
			return nil
		})
		s := freshString("123456")
		if ok, err := acquireStatementStringMode(r1, s, true); !ok || err != nil || spilled != 1 {
			t.Fatalf("acquire after spill = (%v,%v,spilled=%d)", ok, err, spilled)
		}
		if ok, err := acquireStatementStringMode(r1, "", true); !ok || err != nil {
			t.Fatalf("acquire empty string = (%v,%v)", ok, err)
		}
		releaseStatementString(r1, "")

		parent := freshString("abcdefghij")
		r1.setSpiller(func() error {
			return nil
		})
		if err := reserveStatementMemory(r1, 4); err != nil {
			t.Fatalf("fill r1 to exact limit: %v", err)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != 20 {
			t.Fatalf("mgr usage at limit = %d, want 20", got)
		}
		if ok, err := acquireStatementStringMode(r1, parent[:4], true); ok || !isFailureCode(err, 1114) {
			t.Fatalf("commitAcquire over limit = (%v,%v), want (false,1114)", ok, err)
		}
		r1.releaseString(s)
		releaseStatementMemory(r1, 14)
		if got := mgr.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("mgr usage after releasing r1 = %d, want 0", got)
		}

		cancelCtx, cancel := context.WithCancel(context.Background())
		cancel()
		cfg := Config{ResourceLimits: ResourceLimits{ExecutionMemoryLimitBytes: 1024, AggregateExecutionMemoryLimitBytes: 1024}}
		cmgr := newResourceManager(cfg)
		cr := newStatementResources(cmgr, cfg, cancelCtx.Done())
		defer closeStatementResources(cr)
		if ok, err := tryReserveStatementMemory(cr, 1); ok || !isFailureCode(err, 1317) {
			t.Fatalf("cancelled tryReserve = (%v,%v), want (false,1317)", ok, err)
		}
		cr.mu.Lock()
		ok, err := commitAcquireStatementStringLocked(cr, unsafe.StringData(s), int64(len(s)))
		cr.mu.Unlock()
		if ok || !isFailureCode(err, 1317) {
			t.Fatalf("cancelled commitAcquire = (%v,%v), want (false,1317)", ok, err)
		}

		pmgr, pr := newTestStatementResources(1 << 20)
		defer closeStatementResources(pr)
		big := freshString(strings.Repeat("x", 4096))
		for i := 0; i < spanBlockMaxSize+2; i++ {
			if err := pr.acquireString(big[i*16 : i*16+4]); err != nil {
				t.Fatalf("seed span %d: %v", i, err)
			}
		}
		pr.mu.Lock()
		if ok, err := commitAcquireStatementStringLocked(pr, unsafe.StringData(big[0:4]), 4); !ok || err != nil {
			pr.mu.Unlock()
			t.Fatalf("commitAcquire covering block 0 = (%v,%v)", ok, err)
		}
		b1start := pr.spans.blocks[1].spans[0].base
		if ok, err := commitAcquireStatementStringLocked(pr, b1start, 4); !ok || err != nil {
			pr.mu.Unlock()
			t.Fatalf("commitAcquire covering block 1 = (%v,%v)", ok, err)
		}
		pr.mu.Unlock()
		_ = pmgr
	})

	t.Run("batch_rollback_and_retained_rows", func(t *testing.T) {
		sentinel := int64(10)
		sA, sB, sC := freshString("aaaa"), freshString("bbbb"), freshString("cccccccc")
		eA, eB, eC := stringValue(freshString("dddd")), stringValue(freshString("eeee")), stringValue(freshString("ffffffff"))

		mgr, res := newTestStatementResources(sentinel + 10)
		defer closeStatementResources(res)
		if err := reserveStatementMemory(res, sentinel); err != nil {
			t.Fatalf("sentinel: %v", err)
		}
		if ok, err := acquireStatementStringsMode(res, []string{sA, sB, sC}, false); ok || err != nil {
			t.Fatalf("acquireStatementStringsMode rollback = (%v,%v)", ok, err)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != sentinel {
			t.Fatalf("strings rollback live = %d, want %d", got, sentinel)
		}
		if ok, err := acquireStatementExprStringsMode(res, []exprValue{eA, eB, eC}, false); ok || err != nil {
			t.Fatalf("acquireStatementExprStringsMode rollback = (%v,%v)", ok, err)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != sentinel {
			t.Fatalf("expr strings rollback live = %d, want %d", got, sentinel)
		}
		if ok, err := acquireStringSlices(res, [][]string{{sA}, {sB}, {sC}}, false); ok || err != nil {
			t.Fatalf("acquireStringSlices rollback = (%v,%v)", ok, err)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != sentinel {
			t.Fatalf("string slices rollback live = %d, want %d", got, sentinel)
		}
		if ok, err := acquireExprSlices(res, [][]exprValue{{eA}, {eB}, {eC}}, false); ok || err != nil {
			t.Fatalf("acquireExprSlices rollback = (%v,%v)", ok, err)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != sentinel {
			t.Fatalf("expr slices rollback live = %d, want %d", got, sentinel)
		}

		resRow := relationalResultRow{
			source: relationRow{
				values:   []string{freshString("1111")},
				lockKeys: []string{freshString("2222"), freshString("3333")},
			},
			values:      []string{freshString("4444")},
			projections: []exprValue{stringValue(freshString("5555"))},
			orders:      []exprValue{stringValue(freshString("66666666"))},
		}
		mgr2, res2 := newTestStatementResources(sentinel + 16)
		defer closeStatementResources(res2)
		if err := reserveStatementMemory(res2, sentinel); err != nil {
			t.Fatalf("reserve sentinel res2: %v", err)
		}
		if ok, err := acquireResultStringsMode(res2, resRow, true, false); ok || err != nil {
			t.Fatalf("acquireResultStringsMode expr rollback = (%v,%v)", ok, err)
		}
		if got := mgr2.usage().ExecutionMemoryBytes; got != sentinel {
			t.Fatalf("result strings expr rollback live = %d, want %d", got, sentinel)
		}
		mgr2Str, res2Str := newTestStatementResources(sentinel + 14)
		defer closeStatementResources(res2Str)
		if err := reserveStatementMemory(res2Str, sentinel); err != nil {
			t.Fatalf("reserve sentinel res2Str: %v", err)
		}
		if ok, err := acquireResultStringsMode(res2Str, resRow, false, false); ok || err != nil {
			t.Fatalf("acquireResultStringsMode string rollback = (%v,%v)", ok, err)
		}
		if got := mgr2Str.usage().ExecutionMemoryBytes; got != sentinel {
			t.Fatalf("result strings string rollback live = %d, want %d", got, sentinel)
		}
		releaseResultStrings(nil, resRow)
		releaseRetainedRow(nil, resRow.source)

		row := buildOwnedRelationRow([]string{"vvvv"}, []string{"k111", "k222"})
		strHdrBytes := int64(unsafe.Sizeof(""))
		wantRowHeader := int64(unsafe.Sizeof(relationRow{})) + int64(cap(row.values)+cap(row.lockKeys))*strHdrBytes
		if got, err := acquireRetainedRow(nil, row); err != nil || got != wantRowHeader {
			t.Fatalf("nil acquireRetainedRow = (%d,%v), want (%d,nil)", got, err, wantRowHeader)
		}
		wantResHeader := int64(unsafe.Sizeof(relationalResultRow{})) +
			int64(cap(resRow.source.values)+cap(resRow.source.lockKeys)+cap(resRow.values))*strHdrBytes +
			int64(cap(resRow.nulls)) +
			int64(cap(resRow.projections)+cap(resRow.orders))*int64(unsafe.Sizeof(exprValue{}))
		if got, err := acquireRetainedResult(nil, resRow); err != nil || got != wantResHeader {
			t.Fatalf("nil acquireRetainedResult = (%d,%v), want (%d,nil)", got, err, wantResHeader)
		}
		if got, ok, err := tryAcquireRetainedResult(nil, resRow); err != nil || !ok || got != wantResHeader {
			t.Fatalf("nil tryAcquireRetainedResult = (%d,%v,%v)", got, ok, err)
		}

		for _, extra := range []int64{wantRowHeader - 1, wantRowHeader + 2, wantRowHeader + 5} {
			m, r := newTestStatementResources(sentinel + extra)
			_ = reserveStatementMemory(r, sentinel)
			got, err := acquireRetainedRow(r, row)
			if got != 0 || !isFailureCode(err, 1114) {
				t.Fatalf("acquireRetainedRow extra=%d = (%d,%v), want (0,1114)", extra, got, err)
			}
			if live := m.usage().ExecutionMemoryBytes; live != sentinel {
				t.Fatalf("acquireRetainedRow extra=%d leaked: live=%d want=%d", extra, live, sentinel)
			}
			closeStatementResources(r)
		}

		for _, extra := range []int64{wantResHeader - 1, wantResHeader + 4} {
			m, r := newTestStatementResources(sentinel + extra)
			_ = reserveStatementMemory(r, sentinel)
			got, err := acquireRetainedResult(r, resRow)
			if got != 0 || !isFailureCode(err, 1114) {
				t.Fatalf("acquireRetainedResult extra=%d = (%d,%v), want (0,1114)", extra, got, err)
			}
			if live := m.usage().ExecutionMemoryBytes; live != sentinel {
				t.Fatalf("acquireRetainedResult extra=%d live=%d want=%d", extra, live, sentinel)
			}
			spilled := 0
			r.setSpiller(func() error { spilled++; return nil })
			got2, ok2, err2 := tryAcquireRetainedResult(r, resRow)
			if got2 != 0 || ok2 || err2 != nil || spilled != 0 {
				t.Fatalf("tryAcquireRetainedResult extra=%d = (%d,%v,%v,spilled=%d)", extra, got2, ok2, err2, spilled)
			}
			if live := m.usage().ExecutionMemoryBytes; live != sentinel {
				t.Fatalf("tryAcquireRetainedResult extra=%d live=%d want=%d", extra, live, sentinel)
			}
			closeStatementResources(r)
		}

		pm, pr := newTestStatementResources(1 << 20)
		defer closeStatementResources(pr)
		_ = reserveStatementMemory(pr, sentinel)
		if b, hasLock := pendingRowPreview(pr, row); b != 0 || hasLock {
			t.Fatalf("nil pendingRowPreview = (%d,%v)", b, hasLock)
		}
		if b := pendingRowCommit(pr, row); b != 0 {
			t.Fatalf("nil pendingRowCommit = %d, want 0", b)
		}
		rowNoLock := buildOwnedRelationRow([]string{"abcd"}, nil)
		rowOneByteLock := buildOwnedRelationRow([]string{"abcd"}, []string{"z"})
		relOuter, err := reserveTransientRow(pr, rowNoLock)
		if err != nil {
			t.Fatalf("reserveTransientRow outer: %v", err)
		}
		relInner, err := reserveTransientRow(pr, rowOneByteLock)
		if err != nil {
			t.Fatalf("reserveTransientRow inner: %v", err)
		}
		if b, hasLock := pendingRowPreview(pr, row); b != 0 || hasLock {
			t.Fatalf("mismatched pendingRowPreview = (%d,%v)", b, hasLock)
		}
		if b, hasLock := pendingRowPreview(pr, relationRow{values: rowOneByteLock.values, lockKeys: row.lockKeys}); b != 0 || hasLock {
			t.Fatalf("mismatched lockPtr pendingRowPreview = (%d,%v)", b, hasLock)
		}
		if b, hasLock := pendingRowPreview(pr, rowOneByteLock); b != int64(relationRowHeaderMemory(rowOneByteLock)) || !hasLock {
			t.Fatalf("matching 1-byte lockKey preview = (%d,%v)", b, hasLock)
		}
		if b := pendingRowCommit(pr, rowOneByteLock); b != 1 {
			t.Fatalf("pendingRowCommit 1-byte lockKey = %d, want 1", b)
		}
		if b, hasLock := pendingRowPreview(pr, rowOneByteLock); b != 0 || hasLock {
			t.Fatalf("already claimed preview = (%d,%v)", b, hasLock)
		}
		if b := pendingRowCommit(pr, rowOneByteLock); b != 0 {
			t.Fatalf("already claimed commit = %d, want 0", b)
		}
		releaseStatementMemory(pr, int64(relationRowHeaderMemory(rowOneByteLock))+1)
		relInner()
		if b, hasLock := pendingRowPreview(pr, rowNoLock); b != int64(relationRowHeaderMemory(rowNoLock)) || hasLock {
			t.Fatalf("restored outer preview = (%d,%v)", b, hasLock)
		}
		if b := pendingRowCommit(pr, rowNoLock); b != 0 {
			t.Fatalf("pendingRowCommit empty lockKey = %d, want 0", b)
		}
		releaseStatementMemory(pr, int64(relationRowHeaderMemory(rowNoLock)))
		relOuter()
		if live := pm.usage().ExecutionMemoryBytes; live != sentinel {
			t.Fatalf("pending row lifecycle live = %d, want %d", live, sentinel)
		}
	})

	t.Run("slice_bucket_and_query_result_memory", func(t *testing.T) {
		if err := syncSliceSpareCapacity(nil, nil, 4, 8); err != nil {
			t.Fatalf("nil syncSliceSpareCapacity: %v", err)
		}
		mgr, res := newTestStatementResources(20)
		defer closeStatementResources(res)
		var spare int64
		if err := syncSliceSpareCapacity(res, &spare, 2, 8); err != nil || spare != 16 || mgr.usage().ExecutionMemoryBytes != 16 {
			t.Fatalf("grow spare: err=%v spare=%d live=%d", err, spare, mgr.usage().ExecutionMemoryBytes)
		}
		if err := syncSliceSpareCapacity(res, &spare, 3, 8); !isFailureCode(err, 1114) || spare != 16 {
			t.Fatalf("over-limit spare: err=%v spare=%d", err, spare)
		}
		if err := syncSliceSpareCapacity(res, &spare, 15, 1); err != nil || spare != 15 || mgr.usage().ExecutionMemoryBytes != 15 {
			t.Fatalf("shrink by 1 byte: err=%v spare=%d live=%d", err, spare, mgr.usage().ExecutionMemoryBytes)
		}
		if err := syncSliceSpareCapacity(res, &spare, 0, 1); err != nil || spare != 0 || mgr.usage().ExecutionMemoryBytes != 0 {
			t.Fatalf("shrink to 0: err=%v spare=%d live=%d", err, spare, mgr.usage().ExecutionMemoryBytes)
		}

		if got := bucketSliceDeltaBytes(true, 2, 5, 8, 24, 16); got != 48 {
			t.Fatalf("bucketSliceDeltaBytes(found=true) = %d, want 48", got)
		}
		if got := bucketSliceDeltaBytes(false, 0, 2, 8, 24, 16); got != 64 {
			t.Fatalf("bucketSliceDeltaBytes(found=false) = %d, want 64", got)
		}
		rowSlice := make([]string, 2, 5)
		nullSlice := make([]bool, 1, 3)
		if got, want := queryResultRowOverhead(rowSlice, nullSlice), int64(3)+5*int64(relationStringHeaderBytes); got != want {
			t.Fatalf("queryResultRowOverhead = %d, want %d", got, want)
		}
		wantHdr := 2*int64(unsafe.Sizeof([]string{})) + 3*int64(unsafe.Sizeof([]bool{})) + 4*int64(relationStringHeaderBytes)
		if got := queryResultSliceHeaderBytes(2, 3, 4); got != wantHdr {
			t.Fatalf("queryResultSliceHeaderBytes = %d, want %d", got, wantHdr)
		}

		if rel, err := acquireQueryResultMemory(nil, nil, nil); rel != nil || err != nil {
			t.Fatalf("nil acquireQueryResultMemory = (nonNil=%v,%v)", rel != nil, err)
		}
		if rel, err := acquirePreReservedQueryResultMemory(nil, nil, 0, 0); rel != nil || err != nil {
			t.Fatalf("nil acquirePreReservedQueryResultMemory = (nonNil=%v,%v)", rel != nil, err)
		}
		rows := make([][]string, 2, 3)
		rows[0] = make([]string, 2, 4)
		rows[0][0], rows[0][1] = freshString("hello"), freshString("world")
		rows[1] = make([]string, 1, 2)
		rows[1][0] = freshString("!")
		nulls := make([][]bool, 2, 4)
		nulls[0] = make([]bool, 2, 5)
		nulls[1] = make([]bool, 1, 3)
		wantOverhead := int64(3)*int64(unsafe.Sizeof([]string{})) +
			int64(4)*int64(unsafe.Sizeof([]bool{})) +
			int64(5+3) +
			int64(4+2)*int64(relationStringHeaderBytes) +
			int64(3)*int64(relationStringHeaderBytes)
		wantTotal := wantOverhead + int64(len("hello")+len("world")+len("!"))

		qm, qr := newTestStatementResources(wantTotal)
		rel, err := acquireQueryResultMemory(qr, rows, nulls)
		if err != nil {
			t.Fatalf("acquireQueryResultMemory exact: %v", err)
		}
		if got := qm.usage().ExecutionMemoryBytes; got != wantTotal {
			t.Fatalf("acquireQueryResultMemory live = %d, want %d", got, wantTotal)
		}
		rel()
		if got := qm.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("acquireQueryResultMemory after release = %d, want 0", got)
		}
		closeStatementResources(qr)

		for _, limit := range []int64{wantOverhead - 1, wantOverhead + 6} {
			m, r := newTestStatementResources(limit)
			if rel, err := acquireQueryResultMemory(r, rows, nulls); rel != nil || !isFailureCode(err, 1114) {
				t.Fatalf("acquireQueryResultMemory limit=%d = (nonNil=%v,%v)", limit, rel != nil, err)
			}
			if got := m.usage().ExecutionMemoryBytes; got != 0 {
				t.Fatalf("acquireQueryResultMemory limit=%d leaked %d", limit, got)
			}
			closeStatementResources(r)
		}

		var nilSess *session
		relNil, err := nilSess.reserveDeliveredRow([]string{"a"}, []bool{false})
		if err != nil || relNil == nil {
			t.Fatalf("nil session reserveDeliveredRow = (nonNil=%v,%v)", relNil != nil, err)
		}
		relNil()
		emptySess := &session{}
		relEmpty, err := emptySess.reserveDeliveredRow([]string{"a"}, []bool{false})
		if err != nil || relEmpty == nil {
			t.Fatalf("nil resources reserveDeliveredRow = (nonNil=%v,%v)", relEmpty != nil, err)
		}
		relEmpty()
		dm, dr := newTestStatementResources(1 << 20)
		defer closeStatementResources(dr)
		sess := &session{resources: dr}
		relDel, err := sess.reserveDeliveredRow([]string{freshString("payload")}, []bool{false})
		if err != nil || dm.usage().ExecutionMemoryBytes <= 0 {
			t.Fatalf("reserveDeliveredRow = (%v, live=%d)", err, dm.usage().ExecutionMemoryBytes)
		}
		relDel()
		if got := dm.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("reserveDeliveredRow after release = %d, want 0", got)
		}
	})
}

func TestIssue662AccountingAggregateAndWindowTrackers(t *testing.T) {
	t.Run("window_memory_tracker_unit", func(t *testing.T) {
		var nilTracker *windowMemoryTracker
		nilTracker.release()
		if err := nilTracker.reserveStrings([]string{"a"}); err != nil {
			t.Fatalf("nil reserveStrings: %v", err)
		}
		if err := nilTracker.reserveString("a"); err != nil {
			t.Fatalf("nil reserveString: %v", err)
		}
		if err := nilTracker.reserveValue(stringValue("a")); err != nil {
			t.Fatalf("nil reserveValue: %v", err)
		}
		if err := nilTracker.reserveBytes(8); err != nil {
			t.Fatalf("nil reserveBytes: %v", err)
		}
		if rel, err := nilTracker.reserveTempBytes(8); err != nil || rel == nil {
			t.Fatalf("nil reserveTempBytes: (nonNil=%v,%v)", rel != nil, err)
		} else {
			rel()
		}
		if err := nilTracker.reserveProjectedRow(relationalResultRow{}, false); err != nil {
			t.Fatalf("nil reserveProjectedRow: %v", err)
		}
		if err := nilTracker.reserveProjectedRowWithHeader(relationalResultRow{}, 8); err != nil {
			t.Fatalf("nil reserveProjectedRowWithHeader: %v", err)
		}
		if err := nilTracker.reserveOrders([]exprValue{stringValue("a")}); err != nil {
			t.Fatalf("nil reserveOrders: %v", err)
		}

		noRes := &windowMemoryTracker{}
		if err := noRes.reserveStrings([]string{"a"}); err != nil {
			t.Fatalf("noRes reserveStrings: %v", err)
		}
		if err := noRes.reserveBytes(8); err != nil {
			t.Fatalf("noRes reserveBytes: %v", err)
		}
		if rel, err := noRes.reserveTempBytes(8); err != nil || rel == nil {
			t.Fatalf("noRes reserveTempBytes: (nonNil=%v,%v)", rel != nil, err)
		} else {
			rel()
		}
		if err := noRes.reserveProjectedRow(relationalResultRow{}, true); err != nil {
			t.Fatalf("noRes reserveProjectedRow: %v", err)
		}
		if err := noRes.reserveProjectedRowWithHeader(relationalResultRow{}, 8); err != nil {
			t.Fatalf("noRes reserveProjectedRowWithHeader: %v", err)
		}
		if err := noRes.reserveOrders([]exprValue{stringValue("a")}); err != nil {
			t.Fatalf("noRes reserveOrders: %v", err)
		}

		sentinel := int64(10)
		mgr, res := newTestStatementResources(sentinel + 1000)
		defer closeStatementResources(res)
		_ = reserveStatementMemory(res, sentinel)
		tr := &windowMemoryTracker{resources: res}
		if err := tr.reserveBytes(0); err != nil {
			t.Fatalf("reserveBytes(0): %v", err)
		}
		if err := tr.reserveBytes(-1); err != nil {
			t.Fatalf("reserveBytes(-1): %v", err)
		}
		if err := tr.reserveBytes(1); err != nil || mgr.usage().ExecutionMemoryBytes != sentinel+1 {
			t.Fatalf("reserveBytes(1): err=%v live=%d", err, mgr.usage().ExecutionMemoryBytes)
		}
		rel0, err := tr.reserveTempBytes(0)
		if err != nil {
			t.Fatalf("reserveTempBytes(0): %v", err)
		}
		rel0()
		relNeg, err := tr.reserveTempBytes(-1)
		if err != nil {
			t.Fatalf("reserveTempBytes(-1): %v", err)
		}
		relNeg()
		rel1, err := tr.reserveTempBytes(1)
		if err != nil || mgr.usage().ExecutionMemoryBytes != sentinel+2 {
			t.Fatalf("reserveTempBytes(1): err=%v live=%d", err, mgr.usage().ExecutionMemoryBytes)
		}
		rel1()
		if mgr.usage().ExecutionMemoryBytes != sentinel+1 {
			t.Fatalf("after temp release live=%d want=%d", mgr.usage().ExecutionMemoryBytes, sentinel+1)
		}

		if err := tr.reserveStrings(nil); err != nil {
			t.Fatalf("reserveStrings(nil): %v", err)
		}
		if err := tr.reserveString(""); err != nil {
			t.Fatalf("reserveString empty: %v", err)
		}
		if err := tr.reserveString(freshString("x")); err != nil {
			t.Fatalf("reserveString 1-byte: %v", err)
		}
		if err := tr.reserveValue(stringValue(freshString("y"))); err != nil {
			t.Fatalf("reserveValue 1-byte: %v", err)
		}
		if err := tr.reserveOrders(nil); err != nil {
			t.Fatalf("reserveOrders(nil): %v", err)
		}
		if err := tr.reserveOrders([]exprValue{stringValue(""), stringValue(freshString("o"))}); err != nil {
			t.Fatalf("reserveOrders 1-byte: %v", err)
		}
		if len(tr.acquired) != 3 {
			t.Fatalf("acquired len = %d, want 3 (skipping empty strings)", len(tr.acquired))
		}
		tr.release()
		if mgr.usage().ExecutionMemoryBytes != sentinel {
			t.Fatalf("after first release live=%d want=%d", mgr.usage().ExecutionMemoryBytes, sentinel)
		}
		tr.release()
		if mgr.usage().ExecutionMemoryBytes != sentinel {
			t.Fatalf("after second release live=%d want=%d", mgr.usage().ExecutionMemoryBytes, sentinel)
		}

		row := relationalResultRow{
			source:      buildOwnedRelationRow([]string{"src"}, []string{"lk"}),
			values:      []string{"", freshString("a")},
			nulls:       []bool{false, false},
			projections: []exprValue{stringValue(""), stringValue(freshString("b"))},
			orders:      []exprValue{stringValue(""), stringValue(freshString("c"))},
		}
		fullHdr := int64(resultRowHeaderMemory(row))
		projHdr := int64(projectedResultRowHeaderMemory(row))
		if fullHdr == projHdr {
			t.Fatalf("expected fullHdr (%d) != projHdr (%d)", fullHdr, projHdr)
		}
		if err := tr.reserveProjectedRow(row, false); err != nil {
			t.Fatalf("reserveProjectedRow(false): %v", err)
		}
		fullLive := mgr.usage().ExecutionMemoryBytes - sentinel
		tr.release()
		if err := tr.reserveProjectedRow(row, true); err != nil {
			t.Fatalf("reserveProjectedRow(true): %v", err)
		}
		projLive := mgr.usage().ExecutionMemoryBytes - sentinel
		tr.release()
		if fullLive-projLive != fullHdr-projHdr {
			t.Fatalf("borrowedSource delta = %d, want %d", fullLive-projLive, fullHdr-projHdr)
		}

		{
			m, r := newTestStatementResources(1)
			lt := &windowMemoryTracker{resources: r}
			if err := lt.reserveBytes(2); !isFailureCode(err, 1114) {
				t.Fatalf("reserveBytes OOM = %v", err)
			}
			if _, err := lt.reserveTempBytes(2); !isFailureCode(err, 1114) {
				t.Fatalf("reserveTempBytes OOM = %v", err)
			}
			lt.release()
			if m.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("1-byte limit leaked %d", m.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(r)
		}
		for _, limit := range []int64{1, projHdr - 1, projHdr, projHdr + 1, projHdr + int64(relationStringHeaderBytes)*2} {
			m, r := newTestStatementResources(limit)
			lt := &windowMemoryTracker{resources: r}
			if err := lt.reserveProjectedRow(row, true); !isFailureCode(err, 1114) {
				t.Fatalf("reserveProjectedRow limit=%d err=%v, want 1114", limit, err)
			}
			lt.release()
			if m.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("limit=%d leaked %d", limit, m.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(r)
		}
	})

	t.Run("append_grouped_and_partition_row_oom", func(t *testing.T) {
		row := buildOwnedRelationRow([]string{"v"}, nil)
		key := "group-key-01"
		keyLen := int64(len(key))
		groupSliceSize := int64(unsafe.Sizeof([]relationRow{}))
		rowSize := int64(unsafe.Sizeof(relationRow{}))

		for _, limit := range []int64{keyLen - 1, keyLen, keyLen + groupSliceSize} {
			m, r := newTestStatementResources(limit)
			var reserved, keyBytes int64
			var groups [][]relationRow
			byKey := make(map[string]int)
			err := appendGroupedRow(r, &reserved, &keyBytes, &groups, byKey, key, row)
			if !isFailureCode(err, 1114) {
				t.Fatalf("appendGroupedRow limit=%d err=%v, want 1114", limit, err)
			}
			releaseStatementMemory(r, reserved+keyBytes)
			if m.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("appendGroupedRow limit=%d leaked %d", limit, m.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(r)
		}

		m, r := newTestStatementResources(keyLen + groupSliceSize + rowSize)
		var reserved, keyBytes int64
		var groups [][]relationRow
		byKey := make(map[string]int)
		if err := appendGroupedRow(r, &reserved, &keyBytes, &groups, byKey, key, row); err != nil {
			t.Fatalf("appendGroupedRow exact: %v", err)
		}
		if got := m.usage().ExecutionMemoryBytes; got != keyLen+groupSliceSize+rowSize {
			t.Fatalf("appendGroupedRow exact live = %d, want %d", got, keyLen+groupSliceSize+rowSize)
		}
		releaseStatementMemory(r, reserved+keyBytes)
		closeStatementResources(r)

		intSliceSize := int64(unsafe.Sizeof([]int{}))
		for _, limit := range []int64{keyLen - 1, keyLen, keyLen + intSliceSize} {
			pm, pr := newTestStatementResources(limit)
			tr := &windowMemoryTracker{resources: pr}
			var kb int64
			var parts [][]int
			byKey := make(map[string]int)
			err := appendWindowPartitionRow(pr, tr, &kb, byKey, &parts, key, 0)
			if !isFailureCode(err, 1114) {
				t.Fatalf("appendWindowPartitionRow limit=%d err=%v, want 1114", limit, err)
			}
			tr.release()
			releaseStatementMemory(pr, kb)
			if pm.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("appendWindowPartitionRow limit=%d leaked %d", limit, pm.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(pr)
		}
	})

	t.Run("grouped_windows_frames_composed_and_explain_metrics", func(t *testing.T) {
		executor := newSeededExecutor(t)
		seedSQL(t, executor,
			"CREATE TABLE agg_w (id INT PRIMARY KEY, grp VARCHAR(16), val INT NULL, txt VARCHAR(128))",
			"INSERT INTO agg_w VALUES (1, 'a', 10, 'alpha-11111111'), (2, 'a', 20, 'alpha-22222222'), (3, 'b', 30, 'beta--33333333'), (4, 'b', NULL, 'beta--44444444'), (5, 'c', 5, 'gamma-55555555')",
		)

		runWithLimit := func(query string, limit int64) (*queryResult, error) {
			return runStatementWithLimit(t, executor, query, limit)
		}

		groupedWindowQ := "SELECT grp, SUM(val) AS s, SUM(SUM(val)) OVER (ORDER BY grp) AS running FROM agg_w WHERE id >= 1 GROUP BY grp HAVING SUM(val) >= 5 ORDER BY grp"
		gwRes, err := runWithLimit(groupedWindowQ, 1<<20)
		if err != nil {
			t.Fatalf("grouped window query: %v", err)
		}
		wantGW := [][]string{{"a", "30", "30"}, {"b", "30", "60"}, {"c", "5", "65"}}
		if !reflect.DeepEqual(gwRes.rows, wantGW) {
			t.Fatalf("grouped window rows = %#v, want %#v", gwRes.rows, wantGW)
		}

		explainQ := "EXPLAIN ANALYZE FORMAT=JSON SELECT grp, SUM(val) FROM agg_w WHERE val IS NOT NULL GROUP BY grp HAVING SUM(val) >= 30"
		expRes, err := runWithLimit(explainQ, 1<<20)
		if err != nil || len(expRes.rows) != 1 {
			t.Fatalf("EXPLAIN ANALYZE grouped = (%v, %v)", expRes, err)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(expRes.rows[0][0]), &doc); err != nil {
			t.Fatalf("unmarshal explain JSON: %v", err)
		}
		seenAgg, seenHaving, seenProj, seenWhere := false, false, false, false
		var walkPlan func(node map[string]any)
		walkPlan = func(node map[string]any) {
			if node == nil {
				return
			}
			act, _ := node["actual"].(map[string]any)
			kind, _ := node["kind"].(string)
			op, _ := node["operation"].(map[string]any)
			if act != nil {
				switch kind {
				case "aggregate":
					seenAgg = true
					if act["input_rows"].(float64) != 4 || act["output_rows"].(float64) != 3 || act["filtered_rows"].(float64) != 0 || act["spill_count"].(float64) != 0 || act["spill_bytes"].(float64) != 0 || act["temporary_storage_bytes"].(float64) != 0 {
						t.Fatalf("unexpected aggregate metrics: %#v", act)
					}
				case "filter":
					role, _ := op["role"].(string)
					if role == "having" {
						seenHaving = true
						if act["input_rows"].(float64) != 3 || act["output_rows"].(float64) != 2 || act["filtered_rows"].(float64) != 1 || act["spill_count"].(float64) != 0 || act["spill_bytes"].(float64) != 0 || act["temporary_storage_bytes"].(float64) != 0 {
							t.Fatalf("unexpected having metrics: %#v", act)
						}
					} else if role == "where" {
						seenWhere = true
						if act["input_rows"].(float64) != 5 || act["output_rows"].(float64) != 4 || act["filtered_rows"].(float64) != 1 || act["spill_count"].(float64) != 0 || act["spill_bytes"].(float64) != 0 {
							t.Fatalf("unexpected where metrics: %#v", act)
						}
					}
				case "project":
					seenProj = true
					if act["input_rows"].(float64) != 2 || act["output_rows"].(float64) != 2 || act["filtered_rows"].(float64) != 0 || act["spill_count"].(float64) != 0 || act["spill_bytes"].(float64) != 0 || act["temporary_storage_bytes"].(float64) != 0 {
						t.Fatalf("unexpected project metrics: %#v", act)
					}
				}
			}
			for _, child := range node["children"].([]any) {
				walkPlan(child.(map[string]any))
			}
		}
		walkPlan(doc["plan"].(map[string]any))
		if !seenAgg || !seenHaving || !seenProj || !seenWhere {
			t.Fatalf("missing EXPLAIN ANALYZE metrics: agg=%v having=%v proj=%v where=%v", seenAgg, seenHaving, seenProj, seenWhere)
		}

		queries := []string{
			groupedWindowQ,
			"SELECT id, SUM(val) OVER (ORDER BY id) + COUNT(*) OVER (ORDER BY id) FROM agg_w ORDER BY id",
			"SELECT id, FIRST_VALUE(txt) OVER (PARTITION BY grp ORDER BY id RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM agg_w ORDER BY id",
			"SELECT id, SUM(val) OVER (ORDER BY id RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING), MAX(txt) OVER (ORDER BY id RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM agg_w ORDER BY id",
			"SELECT id, COUNT(*) OVER (PARTITION BY grp ORDER BY txt) FROM agg_w ORDER BY txt",
		}
		for _, q := range queries {
			if _, err := runWithLimit(q, 1<<20); err != nil {
				t.Fatalf("query %q under 1MiB: %v", q, err)
			}
			peak := executor.session.server.resources.usage().PeakExecutionMemoryBytes
			if peak <= 0 {
				t.Fatalf("query %q reported zero peak", q)
			}
			hitOOM := false
			for step := int64(64); step < peak; step += max(int64(64), peak/20) {
				_, err := runWithLimit(q, step)
				if isFailureCode(err, 1114) {
					hitOOM = true
				} else if err != nil {
					t.Fatalf("query %q limit=%d unexpected err: %v", q, step, err)
				}
			}
			if !hitOOM {
				t.Fatalf("query %q never hit 1114 below peak=%d", q, peak)
			}
		}

		plan, err := parseRelationalSelect(&relationExecutor{session: executor.session}, "SELECT id, ROW_NUMBER() OVER (ORDER BY id) FROM agg_w")
		if err != nil {
			t.Fatalf("parse window plan: %v", err)
		}
		wrows := []relationalResultRow{
			{source: relationRow{values: []string{"1", "a", "10", freshString("alpha-1111")}}, projections: []exprValue{intValue(1), nullValue()}},
			{source: relationRow{values: []string{"2", "a", "20", freshString("alpha-2222")}}, projections: []exprValue{intValue(2), nullValue()}},
		}
		vals, err := plan.windowFunctionValues(wrows, *plan.projection[1].window, make(map[string][][]int))
		if err != nil || len(vals) != 2 || vals[0].i != 1 || vals[1].i != 2 {
			t.Fatalf("windowFunctionValues = (%#v, %v)", vals, err)
		}

		posPlan, err := parseRelationalSelect(&relationExecutor{session: executor.session}, "SELECT id, FIRST_VALUE(txt) OVER (ORDER BY id RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM agg_w ORDER BY CONCAT(txt, 'ord')")
		if err != nil {
			t.Fatalf("parse posPlan: %v", err)
		}
		numPlan, err := parseRelationalSelect(&relationExecutor{session: executor.session}, "SELECT id, MAX(txt) OVER (ORDER BY id RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM agg_w")
		if err != nil {
			t.Fatalf("parse numPlan: %v", err)
		}
		compPlan, err := parseRelationalSelect(&relationExecutor{session: executor.session}, "SELECT id, CONCAT(FIRST_VALUE(txt) OVER (ORDER BY id), '-tail') FROM agg_w")
		if err != nil {
			t.Fatalf("parse compPlan: %v", err)
		}
		part := []int{0, 1}
		{
			m, r := newTestStatementResources(1)
			tr := &windowMemoryTracker{resources: r}
			if _, _, err := posPlan.windowPartitionValuesTracked(wrows, part, *posPlan.projection[1].window, tr); !isFailureCode(err, 1114) {
				t.Fatalf("windowPartitionValuesTracked OOM = %v, want 1114", err)
			}
			if _, err := posPlan.windowPositionalPartitionValues(wrows, part, *posPlan.projection[1].window, tr); !isFailureCode(err, 1114) {
				t.Fatalf("windowPositionalPartitionValues OOM = %v, want 1114", err)
			}
			if _, err := posPlan.peerWindowFrameRanges(wrows, part, posPlan.projection[1].window.spec, effectiveWindowFrame(posPlan.projection[1].window.spec), tr); !isFailureCode(err, 1114) {
				t.Fatalf("peerWindowFrameRanges OOM = %v, want 1114", err)
			}
			if _, err := numPlan.numericRangeFrameRanges(wrows, part, numPlan.projection[1].window.spec.order[0], numPlan.projection[1].window.spec.frame, tr); !isFailureCode(err, 1114) {
				t.Fatalf("numericRangeFrameRanges OOM = %v, want 1114", err)
			}
			if _, _, err := numPlan.windowAggregateInputs(wrows, part, numPlan.projection[1].window.relationalAggregate, tr); !isFailureCode(err, 1114) {
				t.Fatalf("windowAggregateInputs OOM = %v, want 1114", err)
			}
			tr.release()
			if m.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("window OOM helpers leaked %d", m.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(r)
		}
		{
			m, r := newTestStatementResources(1 << 20)
			tr := &windowMemoryTracker{resources: r}
			gotVals, err := numPlan.windowAggregatePartitionValues(wrows, part, *numPlan.projection[1].window, tr)
			if err != nil || len(gotVals) != 2 {
				t.Fatalf("windowAggregatePartitionValues = (%#v, %v)", gotVals, err)
			}
			wantMinPeak := int64(2*unsafe.Sizeof(windowFrameRange{})) + int64(2*unsafe.Sizeof(windowAggregateInput{})) + int64(len("alpha-1111")+len("alpha-2222"))
			if peak := m.usage().PeakExecutionMemoryBytes; peak < wantMinPeak {
				t.Fatalf("windowAggregatePartitionValues peak = %d, want >= %d", peak, wantMinPeak)
			}
			if live := m.usage().ExecutionMemoryBytes; live < int64(len("alpha-2222")) {
				t.Fatalf("windowAggregatePartitionValues retained live = %d, want >= %d", live, len("alpha-2222"))
			}
			tr.release()
			if m.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("windowAggregatePartitionValues leaked %d", m.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(r)
		}
		{
			sentinel := int64(10)
			m, r := newTestStatementResources(1 << 20)
			_ = reserveStatementMemory(r, sentinel)
			executor.session.resources = r
			gPlan, err := parseRelationalSelect(&relationExecutor{session: executor.session}, "SELECT grp, SUM(val) FROM agg_w WHERE val IS NOT NULL GROUP BY grp")
			if err != nil {
				t.Fatalf("parse gPlan: %v", err)
			}
			srcRows, relSrc, err := collectFilteredSourceRows(gPlan)
			if err != nil {
				t.Fatalf("collectFilteredSourceRows: %v", err)
			}
			groups, relGrps, err := groupSourceRows(gPlan, srcRows)
			if err != nil || len(groups) != 3 {
				t.Fatalf("groupSourceRows = (%d, %v)", len(groups), err)
			}
			relGrps()
			relGrps()
			_, relGrouped, err := collectGroupedRows(gPlan, srcRows)
			if err != nil {
				t.Fatalf("collectGroupedRows: %v", err)
			}
			relGrouped()
			relGrouped()
			relSrc()
			relSrc()
			executor.session.resources = nil
			if got := m.usage().ExecutionMemoryBytes; got != sentinel {
				t.Fatalf("double-release aggregate collectors live = %d, want %d", got, sentinel)
			}
			closeStatementResources(r)
		}
		{
			m, r := newTestStatementResources(int64(2*unsafe.Sizeof(windowAggregateInput{})) + 1)
			tr := &windowMemoryTracker{resources: r}
			if _, _, err := numPlan.windowAggregateInputs(wrows, part, numPlan.projection[1].window.relationalAggregate, tr); !isFailureCode(err, 1114) {
				t.Fatalf("windowAggregateInputs string OOM = %v, want 1114", err)
			}
			tr.release()
			if m.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("windowAggregateInputs OOM leaked %d", m.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(r)
		}
		{
			strNumPlan, err := parseRelationalSelect(&relationExecutor{session: executor.session}, "SELECT id, SUM(val) OVER (ORDER BY txt RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM agg_w")
			if err != nil {
				t.Fatalf("parse strNumPlan: %v", err)
			}
			baseTemp := int64(2*exprValueBytes) + int64(2*2*hashBucketIndexBytes)
			m, r := newTestStatementResources(baseTemp + 1)
			tr := &windowMemoryTracker{resources: r}
			if _, err := strNumPlan.numericRangeFrameRanges(wrows, part, strNumPlan.projection[1].window.spec.order[0], strNumPlan.projection[1].window.spec.frame, tr); !isFailureCode(err, 1114) {
				t.Fatalf("numericRangeFrameRanges string OOM = %v, want 1114", err)
			}
			tr.release()
			if m.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("numericRangeFrameRanges OOM leaked %d", m.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(r)
		}
		{
			m, r := newTestStatementResources(int64(2*unsafe.Sizeof(windowFrameRange{})) + int64(4*hashBucketIndexBytes) + 1)
			tr := &windowMemoryTracker{resources: r}
			if _, err := posPlan.windowPositionalPartitionValues(wrows, part, *posPlan.projection[1].window, tr); !isFailureCode(err, 1114) {
				t.Fatalf("windowPositionalPartitionValues string OOM = %v, want 1114", err)
			}
			tr.release()
			if m.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("windowPositionalPartitionValues OOM leaked %d", m.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(r)
		}
		{
			_, r := newTestStatementResources(1)
			tr := &windowMemoryTracker{resources: r}
			writeRows := []relationalResultRow{{values: make([]string, 2), nulls: make([]bool, 2), projections: make([]exprValue, 2), orders: make([]exprValue, 1), source: wrows[0].source}}
			if err := writeWindowProjectionValues(writeRows, 1, []exprValue{stringValue(freshString("too-long"))}, tr); !isFailureCode(err, 1114) {
				t.Fatalf("writeWindowProjectionValues OOM = %v, want 1114", err)
			}
			if err := projectWindowOrderRows(posPlan, writeRows, tr); !isFailureCode(err, 1114) {
				t.Fatalf("projectWindowOrderRows reserveOrders OOM = %v, want 1114", err)
			}
			tr.release()
			closeStatementResources(r)
		}
		{
			ph := compPlan.projection[1].windowParts[0].placeholder
			valMap := map[string][]exprValue{ph: {stringValue(freshString("alpha-1111")), stringValue(freshString("alpha-2222"))}}
			for _, limit := range []int64{1, int64(2*exprValueBytes) + 1} {
				m, r := newTestStatementResources(limit)
				tr := &windowMemoryTracker{resources: r}
				if _, _, err := compPlan.composedWindowValues(wrows, compPlan.projection[1], valMap, tr); !isFailureCode(err, 1114) {
					t.Fatalf("composedWindowValues limit=%d err=%v, want 1114", limit, err)
				}
				tr.release()
				if m.usage().ExecutionMemoryBytes != 0 {
					t.Fatalf("composedWindowValues limit=%d leaked %d", limit, m.usage().ExecutionMemoryBytes)
				}
				closeStatementResources(r)
			}
		}
		errQueries := []string{
			"SELECT grp, 9223372036854775807 + 1 FROM agg_w GROUP BY grp",
			"SELECT grp, SUM(val) FROM agg_w GROUP BY grp HAVING SUM(val) + 9223372036854775807 > 0",
			"SELECT id, 9223372036854775807 + id, ROW_NUMBER() OVER (ORDER BY id) FROM agg_w",
			"SELECT id, SUM(9223372036854775807 + id) OVER (ORDER BY id) FROM agg_w",
			"SELECT id, ROW_NUMBER() OVER (ORDER BY id) + 9223372036854775807 FROM agg_w",
		}
		for _, eq := range errQueries {
			if _, err := runWithLimit(eq, 1<<20); !isFailureCode(err, 1690) {
				t.Fatalf("expected 1690 overflow error for %q, got %v", eq, err)
			}
		}
		winOrdQ := "SELECT id, ROW_NUMBER() OVER (ORDER BY id) FROM agg_w ORDER BY CONCAT(txt, '" + strings.Repeat("q", 512) + "')"
		if _, err := runWithLimit(winOrdQ, 1<<20); err != nil {
			t.Fatalf("winOrdQ under 1MiB: %v", err)
		}
		winOrdPeak := executor.session.server.resources.usage().PeakExecutionMemoryBytes
		winOrdHitOOM := false
		for step := max(int64(64), winOrdPeak-2600); step < winOrdPeak; step += 64 {
			_, err := runWithLimit(winOrdQ, step)
			if isFailureCode(err, 1114) {
				winOrdHitOOM = true
			} else if err != nil {
				t.Fatalf("winOrdQ limit=%d unexpected err: %v", step, err)
			}
		}
		if !winOrdHitOOM {
			t.Fatalf("winOrdQ never hit 1114 below peak=%d", winOrdPeak)
		}
		gwOrdQ := "SELECT grp, SUM(val), SUM(SUM(val)) OVER (ORDER BY grp) FROM agg_w GROUP BY grp ORDER BY CONCAT(grp, '" + strings.Repeat("z", 512) + "')"
		if _, err := runWithLimit(gwOrdQ, 1<<20); err != nil {
			t.Fatalf("gwOrdQ under 1MiB: %v", err)
		}
		gwPeak := executor.session.server.resources.usage().PeakExecutionMemoryBytes
		gwHitOOM := false
		for step := max(int64(64), gwPeak-1200); step < gwPeak; step += 64 {
			_, err := runWithLimit(gwOrdQ, step)
			if isFailureCode(err, 1114) {
				gwHitOOM = true
			} else if err != nil {
				t.Fatalf("gwOrdQ limit=%d unexpected err: %v", step, err)
			}
		}
		if !gwHitOOM {
			t.Fatalf("gwOrdQ never hit 1114 below peak=%d", gwPeak)
		}
	})
}

func TestIssue662AccountingComposedSelectAndSetOps(t *testing.T) {
	t.Run("scope_and_helpers_unit", func(t *testing.T) {
		var nilScope *composedQueryScope
		nilScope.add(func() { t.Fatal("should not run") })
		nilScope.close()

		var order []int
		sc := &composedQueryScope{}
		sc.add(nil)
		sc.add(func() { order = append(order, 1) })
		sc.add(func() { order = append(order, 2) })
		sc.close()
		sc.close()
		if !reflect.DeepEqual(order, []int{2, 1}) {
			t.Fatalf("scope close order = %v, want [2 1]", order)
		}

		addComposedCloser(nil, func() {})
		addComposedCloser(&composedQueryContext{}, func() {})
		attachResultRelease(nil, func() {})
		res := &queryResult{}
		attachResultRelease(res, nil)
		called := 0
		attachResultRelease(res, func() { called++ })
		attachResultRelease(res, func() { called += 10 })
		res.close()
		if called != 11 {
			t.Fatalf("chained release called = %d, want 11", called)
		}
		res.rows = [][]string{{"a"}}
		res.nulls = [][]bool{{false}}
		releaseQueryResult(res)
		if res.rows != nil || res.nulls != nil {
			t.Fatalf("releaseQueryResult did not nil rows/nulls")
		}
		list := []*queryResult{{rows: [][]string{{"x"}}}}
		closeQueryResults(list)
		if list[0] != nil {
			t.Fatalf("closeQueryResults did not nil slot")
		}
	})

	t.Run("set_hash_equal_reorder_limit_and_builder", func(t *testing.T) {
		meta := []columnMetadata{{typ: mysqlTypeVarString}, {typ: mysqlTypeVarString}}
		hAB := setRowHash([]string{"a", "b"}, []bool{false, false}, meta)
		hAB2 := setRowHash([]string{"ab", ""}, []bool{false, false}, meta)
		hNullA := setRowHash([]string{"", "a"}, []bool{true, false}, meta)
		hEmptyA := setRowHash([]string{"", "a"}, []bool{false, false}, meta)
		hNullB := setRowHash([]string{"", "b"}, []bool{true, false}, meta)
		hShortNulls := setRowHash([]string{"a", "b"}, []bool{false}, meta)
		if hAB == hAB2 || hNullA == hEmptyA || hNullA == hNullB || hAB != hShortNulls || hAB == 0 {
			t.Fatalf("setRowHash collision/mismatch: ab=%d ab2=%d nullA=%d emptyA=%d nullB=%d short=%d", hAB, hAB2, hNullA, hEmptyA, hNullB, hShortNulls)
		}
		if setRowsEqual([]string{"", "a"}, []bool{true, false}, []string{"", "b"}, []bool{true, false}, meta) {
			t.Fatalf("setRowsEqual matched [NULL,a] with [NULL,b]")
		}
		if !setRowsEqual([]string{"a", "b"}, []bool{false}, []string{"a", "b"}, []bool{false, false}, meta) {
			t.Fatalf("setRowsEqual rejected short nulls")
		}

		reord := &queryResult{
			columns: []string{"c1", "c2"},
			rows:    [][]string{{"r0", "a"}, {"r1", "b"}, {"r2", "c"}, {"r3", "d"}},
			nulls:   [][]bool{{true, false}},
		}
		reorderSetResult(reord, []int{0, 2, 3, 1})
		if len(reord.nulls) != 4 || !reord.nulls[0][0] || len(reord.nulls[1]) != 2 || reord.nulls[1][0] {
			t.Fatalf("reorderSetResult nulls = %#v", reord.nulls)
		}
		wantRows := [][]string{{"r0", "a"}, {"r2", "c"}, {"r3", "d"}, {"r1", "b"}}
		if !reflect.DeepEqual(reord.rows, wantRows) {
			t.Fatalf("reorderSetResult rows = %#v, want %#v", reord.rows, wantRows)
		}

		origRows := [][]string{{"r0"}, {"r1"}, {"r2"}, {"r3"}}
		origNulls := [][]bool{{false}, {true}, {false}, {true}}
		limRes := &queryResult{columns: []string{"c1"}, rows: origRows, nulls: origNulls}
		applySetLimit(limRes, relationalLimit{present: true, offset: 1, count: 2})
		if !reflect.DeepEqual(limRes.rows, [][]string{{"r1"}, {"r2"}}) || !reflect.DeepEqual(limRes.nulls, [][]bool{{true}, {false}}) {
			t.Fatalf("applySetLimit = (%#v, %#v)", limRes.rows, limRes.nulls)
		}
		if origRows[0] != nil || origNulls[0] != nil {
			t.Fatalf("applySetLimit did not clear old backing slices")
		}

		sentinel := int64(10)
		m, r := newTestStatementResources(sentinel + 1<<20)
		defer closeStatementResources(r)
		_ = reserveStatementMemory(r, sentinel)
		b := &setResultBuilder{resources: r}
		if err := b.appendRow([]string{freshString("row1")}, []bool{false}); err != nil {
			t.Fatalf("builder appendRow: %v", err)
		}
		b.release()
		b.release()
		if m.usage().ExecutionMemoryBytes != sentinel {
			t.Fatalf("builder double-release live = %d, want %d", m.usage().ExecutionMemoryBytes, sentinel)
		}

		idx := newSetRowIndex(r, []columnMetadata{{typ: mysqlTypeVarString}})
		rows2 := [][]string{{"x"}, {"y"}}
		nulls2 := [][]bool{{false}, {false}}
		if err := idx.incrementOrAdd(rows2, nulls2, 0, rows2[0], nulls2[0]); err != nil {
			t.Fatalf("incrementOrAdd new: %v", err)
		}
		if err := idx.incrementOrAdd(rows2, nulls2, 0, rows2[0], nulls2[0]); err != nil {
			t.Fatalf("incrementOrAdd dup: %v", err)
		}
		if got := idx.find(rows2, nulls2, setRowHash(rows2[1], nulls2[1], idx.metadata), rows2[1], nulls2[1]); got != -1 {
			t.Fatalf("find missing = %d, want -1", got)
		}
		if err := idx.appendEntry(setRowHash(rows2[0], nulls2[0], idx.metadata), setRowBucketEntry{rowIndex: 1, count: 1}); err != nil {
			t.Fatalf("appendEntry collision: %v", err)
		}
		if got := idx.find(rows2, nulls2, setRowHash(rows2[0], nulls2[0], idx.metadata), rows2[1], nulls2[1]); got != 1 {
			t.Fatalf("find second slot = %d, want 1", got)
		}
		idx.release()
		idx.release()
		if m.usage().ExecutionMemoryBytes != sentinel {
			t.Fatalf("setRowIndex double-release live = %d, want %d", m.usage().ExecutionMemoryBytes, sentinel)
		}

		sampleRow := []string{freshString("abcdefgh")}
		sampleNulls := []bool{false}
		oh := queryResultRowOverhead(sampleRow, sampleNulls)
		for _, extra := range []int64{oh - 1, oh + 2, oh + 8} {
			am, ar := newTestStatementResources(sentinel + extra)
			_ = reserveStatementMemory(ar, sentinel)
			var acq []string
			var resv int64
			var rs [][]string
			var ns [][]bool
			err := appendMaterializedRow(ar, &acq, &resv, &rs, &ns, sampleRow, sampleNulls)
			if !isFailureCode(err, 1114) {
				t.Fatalf("appendMaterializedRow extra=%d err=%v, want 1114", extra, err)
			}
			releaseStatementStrings(ar, acq)
			releaseStatementMemory(ar, resv)
			if am.usage().ExecutionMemoryBytes != sentinel {
				t.Fatalf("appendMaterializedRow extra=%d live=%d want=%d", extra, am.usage().ExecutionMemoryBytes, sentinel)
			}
			closeStatementResources(ar)
		}
	})

	t.Run("set_ops_union_intersect_except_cte_subquery_oom", func(t *testing.T) {
		executor := newSeededExecutor(t)
		seedSQL(t, executor,
			"CREATE TABLE s_a (id INT PRIMARY KEY, pad VARCHAR(128))",
			"CREATE TABLE s_b (id INT PRIMARY KEY, pad VARCHAR(128))",
			"CREATE TABLE s_c (id INT PRIMARY KEY, pad VARCHAR(128))",
		)
		pad := strings.Repeat("p", 80)
		for i := 1; i <= 6; i++ {
			seedSQL(t, executor, fmt.Sprintf("INSERT INTO s_a VALUES (%d, '%s-%d')", i, pad, i))
		}
		for i := 4; i <= 9; i++ {
			seedSQL(t, executor, fmt.Sprintf("INSERT INTO s_b VALUES (%d, '%s-%d')", i, pad, i))
		}
		for i := 1; i <= 4; i++ {
			seedSQL(t, executor, fmt.Sprintf("INSERT INTO s_c VALUES (%d, '%s-%d')", i, pad, i))
		}

		runWithLimit := func(query string, limit int64) (*queryResult, error) {
			return runStatementWithLimit(t, executor, query, limit)
		}

		unionDupQ := "SELECT 1 AS v UNION SELECT 1 AS v UNION SELECT 2 AS v ORDER BY v"
		ud, err := runWithLimit(unionDupQ, 1<<20)
		if err != nil || !reflect.DeepEqual(ud.rows, [][]string{{"1"}, {"2"}}) {
			t.Fatalf("union dup = (%#v, %v)", ud, err)
		}

		setQueries := []string{
			"SELECT id, pad FROM s_a INTERSECT SELECT id, pad FROM s_b UNION SELECT id, pad FROM s_c EXCEPT SELECT id, pad FROM s_b ORDER BY id LIMIT 2",
			"SELECT id, pad FROM s_a UNION ALL SELECT id, pad FROM s_b ORDER BY id DESC LIMIT 3",
			"WITH c AS (SELECT id, pad FROM s_a) SELECT id FROM c WHERE id IN (SELECT id FROM s_b)",
			"SELECT id, (SELECT MAX(pad) FROM s_b WHERE s_b.id = s_a.id) FROM s_a",
		}
		for _, q := range setQueries {
			if _, err := runWithLimit(q, 1<<20); err != nil {
				t.Fatalf("query %q under 1MiB: %v", q, err)
			}
			peak := executor.session.server.resources.usage().PeakExecutionMemoryBytes
			hitOOM := false
			for step := int64(64); step < peak; step += max(int64(64), peak/25) {
				_, err := runWithLimit(q, step)
				if isFailureCode(err, 1114) {
					hitOOM = true
				} else if err != nil {
					t.Fatalf("query %q limit=%d err=%v", q, step, err)
				}
			}
			if !hitOOM {
				t.Fatalf("query %q never hit 1114 below peak=%d", q, peak)
			}
		}
		expSetRes, err := runWithLimit("EXPLAIN ANALYZE FORMAT=JSON "+setQueries[0], 1<<20)
		if err != nil || len(expSetRes.rows) != 1 {
			t.Fatalf("EXPLAIN ANALYZE set query: %v", err)
		}
		seenSetLimit, seenSetOps := false, 0
		walkExplainPlanJSON(t, expSetRes.rows[0][0], func(node map[string]any) {
			act, _ := node["actual"].(map[string]any)
			if act == nil {
				return
			}
			switch node["kind"] {
			case "limit":
				seenSetLimit = true
				if act["input_rows"].(float64) != 3 || act["output_rows"].(float64) != 2 {
					t.Fatalf("unexpected set limit metrics: %#v", act)
				}
			case "set_operation":
				seenSetOps++
				if act["input_rows"].(float64) <= 0 {
					t.Fatalf("unexpected set_operation metrics: %#v", act)
				}
			}
		})
		if !seenSetLimit || seenSetOps < 3 {
			t.Fatalf("missing set EXPLAIN ANALYZE nodes: limit=%v setOps=%d", seenSetLimit, seenSetOps)
		}

		{
			bigPad := strings.Repeat("r", 4096)
			makeRes := func(r *statementResources, vals ...string) *queryResult {
				rows := make([][]string, len(vals))
				nulls := make([][]bool, len(vals))
				for i, v := range vals {
					rows[i] = []string{freshString(v)}
					nulls[i] = []bool{false}
				}
				rel, err := acquireQueryResultMemory(r, rows, nulls)
				if err != nil {
					t.Fatalf("seed set input: %v", err)
				}
				return &queryResult{columns: []string{"v"}, rows: rows, nulls: nulls, metadata: []columnMetadata{{typ: mysqlTypeVarString, characterSet: mysqlCharsetUTF8MB4Bin}}, release: rel}
			}
			rm, rr := newTestStatementResources(18 << 10)
			executor.session.resources = rr
			ctx := &composedQueryContext{executor: &relationExecutor{session: executor.session}}
			r0 := makeRes(rr, bigPad+"1")
			r1 := makeRes(rr, bigPad+"1")
			r2 := makeRes(rr, bigPad+"2")
			out, err := reduceSetResults(ctx, []*queryResult{r0, r1, r2}, []setQueryOperation{{kind: setIntersect, all: false}, {kind: setUnion, all: false}})
			if err != nil || len(out.rows) != 2 {
				t.Fatalf("reduceSetResults tight = (%v, %v)", out, err)
			}
			out.close()
			executor.session.resources = nil
			if rm.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("reduceSetResults tight leaked %d", rm.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(rr)
		}

		setErrQueries := []string{
			"SELECT id FROM s_a WHERE id IN (SELECT id, pad FROM s_b)",
			"SELECT id FROM s_a UNION SELECT id FROM s_b ORDER BY missing_col",
			"SELECT id FROM s_a UNION SELECT id FROM s_b LIMIT abc",
			"SELECT id FROM s_a UNION SELECT id, pad FROM s_b",
			"SELECT id FROM s_a INTERSECT SELECT id, pad FROM s_b",
		}
		for _, eq := range setErrQueries {
			if _, err := runWithLimit(eq, 1<<20); err == nil {
				t.Fatalf("expected error for %q", eq)
			}
		}

		metaStr := []columnMetadata{{typ: mysqlTypeVarString}}
		qrLeft := &queryResult{columns: []string{"c"}, rows: [][]string{{freshString("aaaa")}, {freshString("bbbb")}}, nulls: [][]bool{{false}, {false}}, metadata: metaStr}
		qrRight := &queryResult{columns: []string{"c"}, rows: [][]string{{freshString("aaaa")}, {freshString("cccc")}}, nulls: [][]bool{{false}, {false}}, metadata: metaStr}
		{
			om, or := newTestStatementResources(1)
			executor.session.resources = or
			ctx := &composedQueryContext{executor: &relationExecutor{session: executor.session}}
			if err := observeQueryResultMemory(ctx, qrLeft); !isFailureCode(err, 1114) {
				t.Fatalf("observeQueryResultMemory OOM = %v, want 1114", err)
			}
			executor.session.resources = nil
			if om.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("observeQueryResultMemory OOM leaked %d", om.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(or)
		}
		unionHitOOM, selectHitOOM := false, false
		for _, limit := range []int64{1, 40, 120, 200, 260, 320} {
			m, r := newTestStatementResources(limit)
			b := &setResultBuilder{resources: r}
			if err := buildUnionRows(b, qrLeft, qrRight, metaStr, false); isFailureCode(err, 1114) {
				unionHitOOM = true
			} else if err != nil {
				t.Fatalf("buildUnionRows limit=%d err=%v", limit, err)
			}
			b.release()
			b2 := &setResultBuilder{resources: r}
			if err := selectSetRows(b2, qrLeft, qrRight, metaStr, false, true); isFailureCode(err, 1114) {
				selectHitOOM = true
			} else if err != nil {
				t.Fatalf("selectSetRows limit=%d err=%v", limit, err)
			}
			b2.release()
			if m.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("set op OOM limit=%d leaked %d", limit, m.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(r)
		}
		if !unionHitOOM || !selectHitOOM {
			t.Fatalf("expected OOM in set ops: union=%v select=%v", unionHitOOM, selectHitOOM)
		}
	})
}

func TestIssue662AccountingSelectShapeSourceSpillAndMisc(t *testing.T) {
	t.Run("materialized_overhead_and_distinct_unit", func(t *testing.T) {
		rows := []relationalResultRow{
			{values: []string{"a", "b"}, nulls: []bool{false, false}},
			{values: []string{"c", "d", "e"}, nulls: []bool{false, true, false}},
		}
		wantOverhead := int64(2)*(int64(unsafe.Sizeof([]string{}))+int64(unsafe.Sizeof([]bool{}))) +
			int64(2+3) + int64(2*(2+3))*int64(relationStringHeaderBytes)
		cells, oh := materializedResultOverhead(rows)
		if cells != 5 || oh != wantOverhead {
			t.Fatalf("materializedResultOverhead = (%d,%d), want (5,%d)", cells, oh, wantOverhead)
		}

		projs := []relationalProjection{{expression: "c1"}, {expression: "c2"}}
		cols := []relationColumn{{name: "c1", typeName: "VARCHAR(16)"}, {name: "c2", typeName: "VARCHAR(16)"}}
		r1 := relationalResultRow{values: []string{"a", "b"}, nulls: []bool{false, false}}
		r2 := relationalResultRow{values: []string{"ab", ""}, nulls: []bool{false, false}}
		r3 := relationalResultRow{values: []string{"", "a"}, nulls: []bool{true, false}}
		r4 := relationalResultRow{values: []string{"", "b"}, nulls: []bool{true, false}}
		r5 := relationalResultRow{values: []string{"", "a"}, nulls: []bool{false, false}}
		h1, h2, h3, h4, h5 := distinctRowHash(r1, projs, cols), distinctRowHash(r2, projs, cols), distinctRowHash(r3, projs, cols), distinctRowHash(r4, projs, cols), distinctRowHash(r5, projs, cols)
		if h1 == h2 || h3 == h4 || h3 == h5 || h1 == 0 {
			t.Fatalf("distinctRowHash mismatch: %d %d %d %d %d", h1, h2, h3, h4, h5)
		}
		if distinctRowsEqual(r1, relationalResultRow{values: []string{"a"}, nulls: []bool{false}}, projs, cols) {
			t.Fatalf("distinctRowsEqual matched unequal lengths")
		}
		if distinctRowsEqual(r3, r5, projs, cols) {
			t.Fatalf("distinctRowsEqual matched null vs non-null")
		}
		if distinctRowsEqual(r3, r4, projs, cols) {
			t.Fatalf("distinctRowsEqual matched [NULL,a] vs [NULL,b]")
		}
		if !distinctRowsEqual(r3, r3, projs, cols) {
			t.Fatalf("distinctRowsEqual failed identical null row")
		}

		out, err := distinctRelationalRows([]relationalResultRow{r1, r1}, false, projs, cols, nil)
		if err != nil || len(out) != 2 {
			t.Fatalf("distinctRelationalRows(false) = (%d,%v)", len(out), err)
		}
		m, r := newTestStatementResources(1)
		defer closeStatementResources(r)
		if _, err := distinctRelationalRows([]relationalResultRow{r1}, true, projs, cols, r); !isFailureCode(err, 1114) {
			t.Fatalf("distinctRelationalRows OOM = %v, want 1114", err)
		}
		if m.usage().ExecutionMemoryBytes != 0 {
			t.Fatalf("distinctRelationalRows OOM leaked %d", m.usage().ExecutionMemoryBytes)
		}
	})

	t.Run("projected_slices_hash_buckets_and_spill_unit", func(t *testing.T) {
		rr := relationalResultRow{
			values:      make([]string, 1, 3),
			nulls:       make([]bool, 1, 2),
			projections: make([]exprValue, 1, 4),
			orders:      make([]exprValue, 1, 5),
		}
		wantProj := 3*relationStringHeaderBytes + 2 + (4+5)*exprValueBytes
		if got := projectedResultRowSlicesMemory(rr); got != wantProj {
			t.Fatalf("projectedResultRowSlicesMemory = %d, want %d", got, wantProj)
		}

		sentinel := int64(10)
		m, r := newTestStatementResources(sentinel + int64(hashBucketEntryOverhead) + 2)
		_ = reserveStatementMemory(r, sentinel)
		bkt := make(map[string][]int)
		if n, err := appendRightHashBucket(bkt, "k1", 0, r); n != 0 || !isFailureCode(err, 1114) {
			t.Fatalf("appendRightHashBucket grow OOM = (%d,%v)", n, err)
		}
		if m.usage().ExecutionMemoryBytes != sentinel {
			t.Fatalf("appendRightHashBucket rollback live = %d, want %d", m.usage().ExecutionMemoryBytes, sentinel)
		}
		closeStatementResources(r)

		executor := newSeededExecutor(t, "CREATE TABLE sp_t (a INT)")
		plan, err := parseRelationalSelect(&relationExecutor{session: executor.session}, "SELECT a FROM sp_t")
		if err != nil {
			t.Fatalf("parse spill plan: %v", err)
		}
		sm, sr := newTestStatementResources(1 << 20)
		defer closeStatementResources(sr)
		_ = reserveStatementMemory(sr, sentinel)
		executor.session.resources = sr
		defer func() { executor.session.resources = nil }()
		sorter := &relationalSpillSorter{plan: plan}
		row := relationalResultRow{values: []string{freshString("hello")}, nulls: []bool{false}}
		ok, err := tryBufferSpillRow(sorter, row)
		if !ok || err != nil {
			t.Fatalf("tryBufferSpillRow first = (%v,%v)", ok, err)
		}
		ok, err = tryBufferSpillRow(sorter, relationalResultRow{values: []string{freshString("world")}, nulls: []bool{false}})
		if !ok || err != nil {
			t.Fatalf("tryBufferSpillRow second = (%v,%v)", ok, err)
		}
		sorter.releaseBuffered()
		sorter.releaseBuffered()
		if sm.usage().ExecutionMemoryBytes != sentinel {
			t.Fatalf("releaseBuffered double-call live = %d, want %d", sm.usage().ExecutionMemoryBytes, sentinel)
		}

		tm, tr := newTestStatementResources(sentinel + 1)
		_ = reserveStatementMemory(tr, sentinel)
		executor.session.resources = tr
		sorter2 := &relationalSpillSorter{plan: plan}
		if ok, err := tryBufferSpillRow(sorter2, row); ok || err != nil {
			t.Fatalf("tryBufferSpillRow tight refusal = (%v,%v)", ok, err)
		}
		if tm.usage().ExecutionMemoryBytes != sentinel {
			t.Fatalf("tryBufferSpillRow refusal live = %d, want %d", tm.usage().ExecutionMemoryBytes, sentinel)
		}
		closeStatementResources(tr)

		wm, wr := newTestStatementResources(1 << 20)
		executor.session.resources = wr
		sorter3 := &relationalSpillSorter{plan: plan}
		if err := sorter3.writeRun([]relationalResultRow{{values: []string{freshString("spill-payload-0123456789")}, nulls: []bool{false}}}); err != nil {
			t.Fatalf("writeRun: %v", err)
		}
		defer sorter3.close()
		advMgr, advRes := newTestStatementResources(1)
		if readerOOM, err := newRelationalSpillReader(advRes, sorter3.runs[0]); readerOOM != nil || !isFailureCode(err, 1114) {
			t.Fatalf("spill reader advance OOM = (%v, %v), want (nil, 1114)", readerOOM, err)
		}
		if advMgr.usage().ExecutionMemoryBytes != 0 {
			t.Fatalf("spill reader advance OOM leaked %d", advMgr.usage().ExecutionMemoryBytes)
		}
		closeStatementResources(advRes)
		closeStatementResources(wr)
		_ = wm

		rm, rres := newTestStatementResources(sentinel + 100)
		defer closeStatementResources(rres)
		_ = reserveStatementMemory(rres, sentinel)
		reader := &relationalSpillReader{resources: rres}
		reader.releaseRow()
		if rm.usage().ExecutionMemoryBytes != sentinel {
			t.Fatalf("releaseRow empty live = %d, want %d", rm.usage().ExecutionMemoryBytes, sentinel)
		}
		_ = reserveStatementMemory(rres, 1)
		reader.memory = 1
		reader.releaseRow()
		if rm.usage().ExecutionMemoryBytes != sentinel {
			t.Fatalf("releaseRow 1-byte live = %d, want %d", rm.usage().ExecutionMemoryBytes, sentinel)
		}
	})

	t.Run("locking_skip_locked_nested_loop_right_join_insert_select_and_substrings", func(t *testing.T) {
		orig := freshString("abcdef")
		if got := detachSubstring(orig, ""); got != "" {
			t.Fatalf("detachSubstring empty = %q", got)
		}
		same := detachSubstring(orig, orig)
		if unsafe.StringData(same) != unsafe.StringData(orig) {
			t.Fatalf("detachSubstring full string should not copy")
		}
		sub := detachSubstring(orig, orig[1:4])
		if sub != "bcd" || unsafe.StringData(sub) == unsafe.StringData(orig[1:4]) {
			t.Fatalf("detachSubstring strict slice should clone")
		}
		binSub, err := substringValue([]exprValue{binaryStringValue("abcdef"), intValue(2), intValue(3)})
		if err != nil || !binSub.binary || binSub.s != "bcd" {
			t.Fatalf("binary substringValue = (%#v, %v)", binSub, err)
		}

		exec1 := newSeededExecutor(t,
			"CREATE TABLE lk_t (id INT PRIMARY KEY, v VARCHAR(64))",
			"INSERT INTO lk_t VALUES (1, 'one'), (2, 'two'), (3, 'three'), (4, 'four')",
			"CREATE TABLE lk_dst (id INT PRIMARY KEY, v VARCHAR(64))",
			"CREATE TABLE rj_l (id INT PRIMARY KEY)",
			"CREATE TABLE rj_r (id INT PRIMARY KEY, pad VARCHAR(64))",
			"INSERT INTO rj_l VALUES (1), (2)",
			"INSERT INTO rj_r VALUES (1, 'r1'), (2, 'r2'), (3, 'r3')",
			"CREATE TABLE rj_empty (id INT PRIMARY KEY)",
		)
		s1 := exec1.session
		srv := s1.server
		s2 := newTestSession(srv, testSessionOptions{database: "app"})
		exec2 := &textStatementExecutor{session: s2}

		if _, err := executeStatement(exec2, "BEGIN"); err != nil {
			t.Fatalf("s2 BEGIN: %v", err)
		}
		if _, err := executeStatement(exec2, "SELECT id FROM lk_t WHERE id = 1 FOR UPDATE"); err != nil {
			t.Fatalf("s2 lock row 1: %v", err)
		}
		if _, err := executeStatement(exec1, "BEGIN"); err != nil {
			t.Fatalf("s1 BEGIN: %v", err)
		}
		skipRes, err := executeStatement(exec1, "SELECT DISTINCT id, v FROM lk_t ORDER BY id LIMIT 1 OFFSET 1 FOR UPDATE SKIP LOCKED")
		if err != nil {
			t.Fatalf("SKIP LOCKED: %v", err)
		}
		if !reflect.DeepEqual(skipRes.rows, [][]string{{"3", "three"}}) {
			t.Fatalf("SKIP LOCKED rows = %#v, want [[3 three]]", skipRes.rows)
		}
		skipRes.close()
		_, _ = executeStatement(exec1, "ROLLBACK")
		_, _ = executeStatement(exec2, "ROLLBACK")

		runLimited := func(query string, limit int64) (*queryResult, error) {
			return runStatementWithLimit(t, exec1, query, limit)
		}

		seedSQL(t, exec1, "CREATE TABLE dist_many (id INT PRIMARY KEY)", "CREATE TABLE dist_dst (id INT PRIMARY KEY)")
		var manyVals []string
		for i := 1; i <= 40; i++ {
			manyVals = append(manyVals, fmt.Sprintf("(%d)", i))
		}
		seedSQL(t, exec1, "INSERT INTO dist_many VALUES "+strings.Join(manyVals, ","))
		measureCollect := func(q string) int64 {
			srv.config.ResourceLimits.ExecutionMemoryLimitBytes = 1 << 20
			srv.config.ResourceLimits.AggregateExecutionMemoryLimitBytes = 1 << 20
			srv.resources = newResourceManager(srv.config)
			r := newStatementResources(srv.resources, srv.config, nil)
			s1.resources = r
			defer func() {
				s1.resources = nil
				closeStatementResources(r)
			}()
			p, err := parseRelationalSelect(&relationExecutor{session: s1}, q)
			if err != nil {
				t.Fatalf("parse %q: %v", q, err)
			}
			_, rel, err := collectRelationalResultRows(p)
			if err != nil {
				t.Fatalf("collect %q: %v", q, err)
			}
			live := srv.resources.usage().ExecutionMemoryBytes
			_ = reserveStatementMemory(r, 10)
			rel()
			rel()
			if srv.resources.usage().ExecutionMemoryBytes != 10 {
				t.Fatalf("collectRelationalResultRows double-release live = %d, want 10", srv.resources.usage().ExecutionMemoryBytes)
			}
			releaseStatementMemory(r, 10)
			return live
		}
		for _, q := range []string{
			"SELECT DISTINCT id FROM dist_many",
			"SELECT DISTINCT id FROM dist_many FOR UPDATE",
			"SELECT DISTINCT id FROM dist_many FOR UPDATE SKIP LOCKED",
			"INSERT INTO dist_dst SELECT DISTINCT id FROM dist_many",
		} {
			selectQ := strings.TrimPrefix(q, "INSERT INTO dist_dst ")
			base := measureCollect(selectQ)
			if strings.HasPrefix(q, "INSERT") {
				_, _ = executeStatement(exec1, "DELETE FROM dist_dst")
			}
			if _, err := runLimited(q, base+64); !isFailureCode(err, 1114) {
				t.Fatalf("distinct post-collect OOM for %q limit=%d got %v, want 1114", q, base+64, err)
			}
		}
		{
			distBase := measureCollect("SELECT DISTINCT id FROM dist_many")
			for _, limit := range []int64{distBase + 64, distBase + 3000} {
				srv.config.ResourceLimits.ExecutionMemoryLimitBytes = limit
				srv.config.ResourceLimits.AggregateExecutionMemoryLimitBytes = limit
				srv.resources = newResourceManager(srv.config)
				r := newStatementResources(srv.resources, srv.config, nil)
				s1.resources = r
				p, err := parseRelationalSelect(&relationExecutor{session: s1}, "SELECT DISTINCT id FROM dist_many")
				if err != nil {
					t.Fatalf("parse dist plan: %v", err)
				}
				res, err := executeRelationalSelectPlan(p, false)
				if res != nil {
					res.close()
				}
				s1.resources = nil
				if limit == distBase+64 && !isFailureCode(err, 1114) {
					t.Fatalf("executeRelationalSelectPlan(false) shapeRows OOM = %v, want 1114", err)
				}
				if srv.resources.usage().ExecutionMemoryBytes != 0 {
					t.Fatalf("executeRelationalSelectPlan(false) limit=%d leaked %d", limit, srv.resources.usage().ExecutionMemoryBytes)
				}
				closeStatementResources(r)
			}
		}
		{
			p, err := parseRelationalSelect(&relationExecutor{session: s1}, "SELECT id, v FROM lk_t")
			if err != nil {
				t.Fatalf("parse lk_t: %v", err)
			}
			frows := []relationalResultRow{{values: []string{freshString("1"), freshString("payload-xyz")}, nulls: []bool{false, false}}}
			_, oh := materializedResultOverhead(frows)
			for _, limit := range []int64{oh - 1, oh + 2} {
				m, r := newTestStatementResources(limit)
				s1.resources = r
				released := 0
				res, err := finalizeMaterializedResult(p, frows, func() { released++ })
				s1.resources = nil
				if res != nil || !isFailureCode(err, 1114) || released != 1 {
					t.Fatalf("finalizeMaterializedResult limit=%d = (%v,%v,released=%d)", limit, res, err, released)
				}
				if m.usage().ExecutionMemoryBytes != 0 {
					t.Fatalf("finalizeMaterializedResult limit=%d leaked %d", limit, m.usage().ExecutionMemoryBytes)
				}
				closeStatementResources(r)
			}
		}
		{
			m, r := newTestStatementResources(1)
			var peak int
			st := joinStage{resources: r, peakBytes: &peak}
			if err := yieldCheckedJoinRow(st, buildOwnedRelationRow([]string{"a"}, []string{"k"}), func(relationRow) error { return nil }); !isFailureCode(err, 1114) {
				t.Fatalf("yieldCheckedJoinRow OOM = %v, want 1114", err)
			}
			if peak != 0 || m.usage().ExecutionMemoryBytes != 0 {
				t.Fatalf("yieldCheckedJoinRow OOM peak=%d live=%d", peak, m.usage().ExecutionMemoryBytes)
			}
			closeStatementResources(r)
		}

		if _, err := runLimited("SELECT id, v FROM lk_t WHERE id = 1", 1); !isFailureCode(err, 1114) {
			t.Fatalf("point lookup OOM = %v, want 1114", err)
		}
		if _, err := runLimited("SELECT * FROM (SELECT id, v FROM lk_t) d", 16); !isFailureCode(err, 1114) {
			t.Fatalf("derived table composedSourceResult OOM = %v, want 1114", err)
		}
		rjQ := "SELECT rj_l.id, rj_r.id, rj_r.pad FROM rj_l RIGHT JOIN rj_r ON rj_l.id < rj_r.id"
		rjExp, err := runLimited("EXPLAIN ANALYZE FORMAT=JSON "+rjQ, 1<<20)
		if err != nil || len(rjExp.rows) != 1 {
			t.Fatalf("EXPLAIN ANALYZE RIGHT JOIN: %v", err)
		}
		var rjDoc map[string]any
		if err := json.Unmarshal([]byte(rjExp.rows[0][0]), &rjDoc); err != nil {
			t.Fatalf("unmarshal rj explain: %v", err)
		}
		seenJoin := false
		var walkRJ func(n map[string]any)
		walkRJ = func(n map[string]any) {
			if n == nil {
				return
			}
			if n["kind"] == "join" {
				act := n["actual"].(map[string]any)
				seenJoin = true
				if act["input_rows"].(float64) != 8 || act["output_rows"].(float64) != 4 || act["peak_memory_bytes"].(float64) <= 0 {
					t.Fatalf("unexpected RIGHT JOIN metrics: %#v", act)
				}
			}
			for _, ch := range n["children"].([]any) {
				walkRJ(ch.(map[string]any))
			}
		}
		walkRJ(rjDoc["plan"].(map[string]any))
		if !seenJoin {
			t.Fatalf("missing join node in EXPLAIN ANALYZE: %s", rjExp.rows[0][0])
		}
		rjEmptyExp, err := runLimited("EXPLAIN ANALYZE FORMAT=JSON SELECT rj_empty.id, rj_r.id FROM rj_empty RIGHT JOIN rj_r ON rj_empty.id < rj_r.id", 1<<20)
		if err != nil || len(rjEmptyExp.rows) != 1 {
			t.Fatalf("EXPLAIN ANALYZE empty-left RIGHT JOIN: %v", err)
		}
		seenEmptyJoin, seenRightScan := false, false
		walkExplainPlanJSON(t, rjEmptyExp.rows[0][0], func(node map[string]any) {
			act, _ := node["actual"].(map[string]any)
			if act == nil {
				return
			}
			switch node["kind"] {
			case "join":
				seenEmptyJoin = true
				if act["input_rows"].(float64) != 0 || act["output_rows"].(float64) != 3 {
					t.Fatalf("unexpected empty-left RIGHT JOIN metrics: %#v", act)
				}
			case "scan":
				objs, _ := node["objects"].([]any)
				for _, raw := range objs {
					if obj, _ := raw.(map[string]any); obj["name"] == "rj_r" {
						seenRightScan = true
						if act["output_rows"].(float64) != 3 {
							t.Fatalf("unexpected rj_r scan metrics: %#v", act)
						}
					}
				}
			}
		})
		if !seenEmptyJoin || !seenRightScan {
			t.Fatalf("missing empty-left RIGHT JOIN nodes: join=%v rightScan=%v", seenEmptyJoin, seenRightScan)
		}
		if _, err := runLimited(rjQ, 2); !isFailureCode(err, 1114) {
			t.Fatalf("RIGHT JOIN bitmap OOM = %v, want 1114", err)
		}
		seedSQL(t, exec1, "INSERT INTO rj_l VALUES (99)")
		ljQ := "SELECT rj_l.id, rj_r.id FROM rj_l LEFT JOIN rj_r ON rj_l.id = rj_r.id"
		if _, err := runLimited(ljQ, 1<<20); err != nil {
			t.Fatalf("LEFT JOIN hash unmatched: %v", err)
		}
		ljPeak := srv.resources.usage().PeakExecutionMemoryBytes
		ljHitOOM := false
		for step := int64(32); step < ljPeak; step += max(int64(16), ljPeak/25) {
			_, err := runLimited(ljQ, step)
			if isFailureCode(err, 1114) {
				ljHitOOM = true
			} else if err != nil {
				t.Fatalf("ljQ limit=%d unexpected err: %v", step, err)
			}
		}
		if !ljHitOOM {
			t.Fatalf("ljQ never hit 1114 below peak=%d", ljPeak)
		}
	})
}
