package mysql

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	driver "github.com/go-sql-driver/mysql"
	"github.com/jonbaldie/database/internal/catalog"
	"github.com/jonbaldie/database/internal/credential"
)

func heapObjectsBytes() uint64 {
	sample := [1]metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(sample[:])
	return sample[0].Value.Uint64()
}

func freshString(s string) string {
	if s == "" || s == storedSQLNullValue {
		return s
	}
	return string([]byte(s))
}

func buildOwnedRelationRow(values, lockKeys []string) relationRow {
	var row relationRow
	if len(values) > 0 {
		row.values = make([]string, len(values))
		for i, v := range values {
			row.values[i] = freshString(v)
		}
	}
	if len(lockKeys) > 0 {
		row.lockKeys = make([]string, len(lockKeys))
		for i, k := range lockKeys {
			row.lockKeys[i] = freshString(k)
		}
	}
	return row
}

func measureOwnedRowBytes(values, lockKeys []string) float64 {
	const count = 4096
	runtime.GC()
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	retained := make([]relationRow, count)
	for i := range retained {
		retained[i] = buildOwnedRelationRow(values, lockKeys)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	runtime.KeepAlive(retained)
	if after.HeapAlloc <= before.HeapAlloc {
		return 0
	}
	return float64(after.HeapAlloc-before.HeapAlloc) / float64(count)
}

func TestIssue662RelationRowMemoryMatchesMeasuredSize(t *testing.T) {
	cases := []struct {
		name     string
		values   []string
		lockKeys []string
		maxRatio float64
	}{
		{name: "no_values", maxRatio: 1.25},
		{name: "integers_only", values: []string{"1", "42", "999"}, maxRatio: 1.25},
		{name: "integers_with_lock_keys", values: []string{"1", "42", "999"}, lockKeys: []string{"1:12:423:999"}, maxRatio: 1.25},
		{name: "short_strings", values: []string{"Ada", "Grace"}, lockKeys: []string{"3:Ada5:Grace"}, maxRatio: 1.25},
		{name: "short_strings_no_lock_keys", values: []string{"Ada", "Grace"}, maxRatio: 1.25},
		{name: "nulls_only", values: []string{storedSQLNullValue, storedSQLNullValue}, maxRatio: 1.50},
		{name: "nulls_with_lock_keys", values: []string{storedSQLNullValue, storedSQLNullValue}, lockKeys: []string{"", ""}, maxRatio: 1.50},
	}

	const rowStructSize = int(unsafe.Sizeof(relationRow{}))
	const stringHeaderSize = int(unsafe.Sizeof(""))

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := buildOwnedRelationRow(tc.values, tc.lockKeys)
			got := relationRowMemory(row)
			resCfg := Config{ResourceLimits: ResourceLimits{
				ExecutionMemoryLimitBytes:          1 << 20,
				AggregateExecutionMemoryLimitBytes: 1 << 20,
			}}
			resMgr := newResourceManager(resCfg)
			res := newStatementResources(resMgr, resCfg, nil)
			header, err := acquireRetainedRow(res, row)
			if err != nil {
				t.Fatalf("acquireRetainedRow(%s): %v", tc.name, err)
			}
			gotCharged := int(resMgr.usage().ExecutionMemoryBytes)
			releaseStatementMemory(res, header)
			releaseRetainedRow(res, row)
			if leaked := resMgr.usage().ExecutionMemoryBytes; leaked != 0 {
				t.Fatalf("releaseRetainedRow(%s) leaked %d bytes", tc.name, leaked)
			}
			closeStatementResources(res)
			measured := measureOwnedRowBytes(tc.values, tc.lockKeys)

			minStructural := rowStructSize + cap(row.values)*stringHeaderSize + cap(row.lockKeys)*stringHeaderSize
			wantExact := minStructural
			wantCharged := minStructural
			seen := make(map[*byte]struct{})
			for _, v := range row.values {
				wantExact += len(v)
				if len(v) > 0 {
					if _, ok := seen[unsafe.StringData(v)]; !ok {
						seen[unsafe.StringData(v)] = struct{}{}
						wantCharged += len(v)
					}
				}
			}
			for _, k := range row.lockKeys {
				wantExact += len(k)
				if len(k) > 0 {
					if _, ok := seen[unsafe.StringData(k)]; !ok {
						seen[unsafe.StringData(k)] = struct{}{}
						wantCharged += len(k)
					}
				}
			}
			if got != wantExact {
				t.Errorf("relationRowMemory(%s) = %d, want %d", tc.name, got, wantExact)
			}
			if gotCharged != wantCharged {
				t.Errorf("acquireRetainedRow(%s) = %d, want %d", tc.name, gotCharged, wantCharged)
			}
			low := measured * 0.75
			high := measured * tc.maxRatio
			if float64(got) < low || float64(got) > high {
				t.Errorf("relationRowMemory(%s) = %d, outside [%.1f, %.1f] around measured %.1f B/row", tc.name, got, low, high, measured)
			}
			if float64(gotCharged) < low || float64(gotCharged) > high {
				t.Errorf("acquireRetainedRow(%s) = %d, outside [%.1f, %.1f] around measured %.1f B/row", tc.name, gotCharged, low, high, measured)
			}
		})
	}

	spare := relationRow{
		values:   make([]string, 1, 5),
		lockKeys: make([]string, 1, 3),
	}
	spare.values[0] = freshString("ab")
	spare.lockKeys[0] = freshString("2:ab")
	wantSpare := rowStructSize + (5+3)*stringHeaderSize + 2 + 4
	if got := relationRowMemory(spare); got != wantSpare {
		t.Fatalf("relationRowMemory with spare capacity = %d, want %d", got, wantSpare)
	}
	spareCfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          1 << 20,
		AggregateExecutionMemoryLimitBytes: 1 << 20,
	}}
	spareMgr := newResourceManager(spareCfg)
	spareRes := newStatementResources(spareMgr, spareCfg, nil)
	spareHdr, err := acquireRetainedRow(spareRes, spare)
	if err != nil {
		t.Fatalf("acquireRetainedRow spare: %v", err)
	}
	if got := int(spareMgr.usage().ExecutionMemoryBytes); got != wantSpare {
		t.Fatalf("acquireRetainedRow with spare capacity = %d, want %d", got, wantSpare)
	}
	releaseStatementMemory(spareRes, spareHdr)
	releaseRetainedRow(spareRes, spare)
	if leaked := spareMgr.usage().ExecutionMemoryBytes; leaked != 0 {
		t.Fatalf("spare release leaked %d bytes", leaked)
	}
	closeStatementResources(spareRes)

	joined := joinedCandidate(relationRow{values: []string{"1", "10"}, lockKeys: []string{"1:12:10"}}, []string{"2"})
	if !reflect.DeepEqual(joined.values, []string{"1", "10", "2"}) || !reflect.DeepEqual(joined.lockKeys, []string{"1:12:10", "1:2"}) {
		t.Fatalf("joinedCandidate = %#v", joined)
	}
	if cap(joined.values) != 3 || cap(joined.lockKeys) != 2 {
		t.Fatalf("joinedCandidate capacities = (%d, %d), want (3, 2)", cap(joined.values), cap(joined.lockKeys))
	}

	if got := joinedRowMemory(relationRow{}); got != rowStructSize {
		t.Fatalf("joinedRowMemory(empty) = %d, want %d", got, rowStructSize)
	}
	singleKey := relationRow{values: []string{strings.Repeat("x", 1024)}, lockKeys: []string{"1:1"}}
	wantSingleKey := rowStructSize + 2*stringHeaderSize + len("1:1")
	if got := joinedRowMemory(singleKey); got != wantSingleKey {
		t.Fatalf("joinedRowMemory(single lockKey) = %d, want %d", got, wantSingleKey)
	}
	twoKeys := relationRow{values: []string{strings.Repeat("x", 1024), "2"}, lockKeys: []string{"aaaaaaa", "1:2"}}
	wantTwoKeys := rowStructSize + 4*stringHeaderSize + len("1:2")
	if got := joinedRowMemory(twoKeys); got != wantTwoKeys {
		t.Fatalf("joinedRowMemory(two lockKeys) = %d, want %d", got, wantTwoKeys)
	}

	poolCfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          1 << 20,
		AggregateExecutionMemoryLimitBytes: 1 << 20,
	}}
	poolMgr := newResourceManager(poolCfg)
	poolRes := newStatementResources(poolMgr, poolCfg, nil)
	vA1, vB1, vB2, vC1, vC2 := freshString("alpha"), freshString("beta"), freshString("gamma"), freshString("c1"), freshString("c2")
	kA1, kB1, kB2, kC1, kC2 := freshString("keyA1"), freshString("keyB1"), freshString("keyB2"), freshString("keyC1"), freshString("keyC2")
	r1 := relationRow{values: []string{vA1, vB1, vC1, ""}, lockKeys: []string{kA1, kB1, kC1, ""}}
	r2 := relationRow{values: []string{vA1, vB1, vC2, ""}, lockKeys: []string{kA1, kB1, kC2, ""}}
	r3 := relationRow{values: []string{vA1, vB2, vC1, ""}, lockKeys: []string{kA1, kB2, kC1, ""}}

	h1, err := acquireRetainedRow(poolRes, r1)
	if err != nil {
		t.Fatalf("acquireRetainedRow(r1): %v", err)
	}
	wantLive1 := int64(relationRowHeaderMemory(r1) + len(vA1) + len(vB1) + len(vC1) + len(kA1) + len(kB1) + len(kC1))
	if got := poolMgr.usage().ExecutionMemoryBytes; got != wantLive1 {
		t.Fatalf("live after r1 = %d, want %d", got, wantLive1)
	}
	h2, err := acquireRetainedRow(poolRes, r2)
	if err != nil {
		t.Fatalf("acquireRetainedRow(r2): %v", err)
	}
	wantLive2 := wantLive1 + int64(relationRowHeaderMemory(r2)+len(vC2)+len(kC2))
	if got := poolMgr.usage().ExecutionMemoryBytes; got != wantLive2 {
		t.Fatalf("live after r2 = %d, want %d", got, wantLive2)
	}
	h3, err := acquireRetainedRow(poolRes, r3)
	if err != nil {
		t.Fatalf("acquireRetainedRow(r3): %v", err)
	}
	wantLive3 := wantLive2 + int64(relationRowHeaderMemory(r3)+len(vB2)+len(kB2))
	if got := poolMgr.usage().ExecutionMemoryBytes; got != wantLive3 {
		t.Fatalf("live after r3 = %d, want %d", got, wantLive3)
	}
	releaseStatementMemory(poolRes, h1+h2+h3)
	releaseRetainedRow(poolRes, r1)
	releaseRetainedRow(poolRes, r2)
	releaseRetainedRow(poolRes, r3)
	if got := poolMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("pool release leaked %d bytes", got)
	}

	var growStack func(depth int) byte
	growStack = func(depth int) byte {
		var buf [4096]byte
		buf[0] = byte(depth)
		if depth <= 0 {
			return buf[0]
		}
		return buf[0] ^ growStack(depth-1)
	}
	stackMoved := freshString("stack")
	if err := poolRes.acquireString(stackMoved); err != nil {
		t.Fatalf("acquireString(stackMoved): %v", err)
	}
	_ = growStack(64)
	if err := poolRes.acquireString(stackMoved); err != nil {
		t.Fatalf("re-acquireString(stackMoved) after stack growth: %v", err)
	}
	if got := poolMgr.usage().ExecutionMemoryBytes; got != int64(len(stackMoved)) {
		t.Fatalf("acquired string after stack growth = %d, want %d", got, len(stackMoved))
	}
	poolRes.releaseString(stackMoved)
	poolRes.releaseString(stackMoved)
	if got := poolMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("releaseString after stack growth leaked %d bytes", got)
	}

	sharedText := freshString("shared-payload")
	freshProj := freshString("computed-output")
	freshProjExpr := freshString("expr-projection-payload")
	freshOrderExpr := freshString("expr-order-payload")
	srcKey := freshString("key-src")
	projSlice := make([]exprValue, 2, 4)
	projSlice[0] = stringValue(sharedText)
	projSlice[1] = stringValue(freshProjExpr)
	orderSlice := make([]exprValue, 3, 4)
	orderSlice[0] = stringValue(freshOrderExpr)
	orderSlice[1] = stringValue(sharedText)
	orderSlice[2] = intValue(42)
	res1 := relationalResultRow{
		values:      []string{sharedText, freshProj},
		nulls:       make([]bool, 2, 3),
		source:      relationRow{values: []string{sharedText}, lockKeys: []string{srcKey}},
		projections: projSlice,
		orders:      orderSlice,
	}
	wantRes1 := resultRowHeaderMemory(res1) +
		len(sharedText) + len(srcKey) + len(freshProj) + len(freshProjExpr) + len(freshOrderExpr)
	rh1, err := acquireRetainedResult(poolRes, res1)
	if err != nil {
		t.Fatalf("acquireRetainedResult(res1): %v", err)
	}
	if got := int(poolMgr.usage().ExecutionMemoryBytes); got != wantRes1 {
		t.Fatalf("acquireRetainedResult(res1) = %d, want %d", got, wantRes1)
	}
	res2 := relationalResultRow{
		values:      []string{sharedText, freshProj},
		nulls:       make([]bool, 2, 2),
		source:      relationRow{values: []string{sharedText}, lockKeys: []string{srcKey}},
		projections: []exprValue{stringValue(sharedText), stringValue(freshProjExpr)},
		orders:      []exprValue{stringValue(freshOrderExpr)},
	}
	rh2, err := acquireRetainedResult(poolRes, res2)
	if err != nil {
		t.Fatalf("acquireRetainedResult(res2): %v", err)
	}
	if got := int(poolMgr.usage().ExecutionMemoryBytes); got != wantRes1+resultRowHeaderMemory(res2) {
		t.Fatalf("acquireRetainedResult(res2) live = %d, want %d", got, wantRes1+resultRowHeaderMemory(res2))
	}
	releaseStatementMemory(poolRes, rh1+rh2)
	releaseResultStrings(poolRes, res1)
	releaseResultStrings(poolRes, res2)
	if got := poolMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("result release leaked %d bytes", got)
	}

	fullStr := freshString(strings.Repeat("z", 128))
	subStr := fullStr[:16]
	if err := poolRes.acquireString(subStr); err != nil {
		t.Fatalf("acquireString(subStr): %v", err)
	}
	if err := poolRes.acquireString(fullStr); err != nil {
		t.Fatalf("acquireString(fullStr): %v", err)
	}
	if got := poolMgr.usage().ExecutionMemoryBytes; got != 128 {
		t.Fatalf("substring then full live = %d, want 128", got)
	}
	poolRes.releaseString(fullStr)
	if got := poolMgr.usage().ExecutionMemoryBytes; got != 128 {
		t.Fatalf("after releasing full while sub live = %d, want 128", got)
	}
	poolRes.releaseString(subStr)
	if got := poolMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("after releasing both sub and full = %d, want 0", got)
	}
	closeStatementResources(poolRes)

	buckets := make(map[string][]int)
	longKey := strings.Repeat("k", 4096)
	intSize := int(unsafe.Sizeof(int(0)))
	bucketCfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          1 << 20,
		AggregateExecutionMemoryLimitBytes: 1 << 20,
	}}
	bucketMgr := newResourceManager(bucketCfg)
	bucketRes := newStatementResources(bucketMgr, bucketCfg, nil)
	totalReserved := 0
	for i := 0; i < 513; i++ {
		n, err := appendRightHashBucket(buckets, longKey, i, bucketRes)
		if err != nil {
			t.Fatalf("appendRightHashBucket(%d): %v", i, err)
		}
		totalReserved += n
	}
	wantExact513 := len(longKey) + hashBucketEntryOverhead + cap(buckets[longKey])*intSize
	if totalReserved != wantExact513 {
		t.Fatalf("513 duplicate keys reserved %d, want exact %d (cap=%d)", totalReserved, wantExact513, cap(buckets[longKey]))
	}
	if got := bucketMgr.usage().ExecutionMemoryBytes; got != int64(wantExact513) {
		t.Fatalf("513 duplicate keys live memory = %d, want %d", got, wantExact513)
	}
	closeStatementResources(bucketRes)

	tightBucketLimit := int64(len(longKey) + hashBucketEntryOverhead)
	tightCfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          tightBucketLimit,
		AggregateExecutionMemoryLimitBytes: tightBucketLimit,
	}}
	tightMgr := newResourceManager(tightCfg)
	tightRes := newStatementResources(tightMgr, tightCfg, nil)
	tightBuckets := make(map[string][]int)
	if _, err := appendRightHashBucket(tightBuckets, longKey, 0, tightRes); !isFailureCode(err, 1114) {
		t.Fatalf("appendRightHashBucket grow failure err = %v, want 1114", err)
	}
	if got := tightMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("appendRightHashBucket grow failure leaked %d bytes", got)
	}
	closeStatementResources(tightRes)
}

func TestIssue662SharedPayloadsNotChargedPerJoinedRow(t *testing.T) {
	executor := relationalSelectExecutor(t)
	seedSQL(t, executor,
		"CREATE TABLE wide (id INT PRIMARY KEY, pad VARCHAR(70000))",
		"CREATE TABLE narrow (id INT PRIMARY KEY)",
	)
	payload := strings.Repeat("p", 64<<10)
	wideVals := make([]string, 10)
	for i := range wideVals {
		wideVals[i] = fmt.Sprintf("(%d, '%s')", i+1, payload)
	}
	narrowVals := make([]string, 100)
	for i := range narrowVals {
		narrowVals[i] = fmt.Sprintf("(%d)", i+1)
	}
	seedSQL(t, executor,
		"INSERT INTO wide VALUES "+strings.Join(wideVals, ","),
		"INSERT INTO narrow VALUES "+strings.Join(narrowVals, ","),
	)

	for _, query := range []string{
		"SELECT COUNT(*) FROM wide a CROSS JOIN narrow b",
		"SELECT COUNT(*) FROM wide a CROSS JOIN narrow b WHERE a.id > 0",
	} {
		config := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          2 << 20,
			AggregateExecutionMemoryLimitBytes: 2 << 20,
		}}
		manager := newResourceManager(config)
		resources := newStatementResources(manager, config, nil)
		executor.session.resources = resources
		result, err := executeStatement(executor, query)
		closeStatementResources(resources)
		executor.session.resources = nil
		if err != nil {
			t.Fatalf("%q exceeded 2 MiB budget: %v", query, err)
		}
		if !reflect.DeepEqual(result.rows, [][]string{{"1000"}}) {
			t.Fatalf("%q COUNT(*) = %#v, want [[1000]]", query, result.rows)
		}
		usage := manager.usage()
		if usage.ExecutionMemoryBytes != 0 {
			t.Fatalf("%q post-query ExecutionMemoryBytes = %d, want 0", query, usage.ExecutionMemoryBytes)
		}
		if usage.PeakExecutionMemoryBytes < 1280<<10 || usage.PeakExecutionMemoryBytes > 2<<20 {
			t.Fatalf("%q PeakExecutionMemoryBytes = %d, want in [%d, %d]", query, usage.PeakExecutionMemoryBytes, 1280<<10, 2<<20)
		}

		tight := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          1 << 20,
			AggregateExecutionMemoryLimitBytes: 1 << 20,
		}}
		tightManager := newResourceManager(tight)
		tightResources := newStatementResources(tightManager, tight, nil)
		executor.session.resources = tightResources
		_, err = executeStatement(executor, query)
		closeStatementResources(tightResources)
		executor.session.resources = nil
		if !isFailureCode(err, 1114) {
			t.Fatalf("tight 1 MiB %q err = %v, want 1114", query, err)
		}
		if got := tightManager.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("tight 1 MiB %q leaked %d bytes", query, got)
		}
	}

	for _, query := range []string{
		"SELECT COUNT(*) FROM wide",
		"SELECT COUNT(*) FROM wide WHERE id > 0",
	} {
		config := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          900 << 10,
			AggregateExecutionMemoryLimitBytes: 900 << 10,
		}}
		manager := newResourceManager(config)
		resources := newStatementResources(manager, config, nil)
		executor.session.resources = resources
		_, err := executeStatement(executor, query)
		closeStatementResources(resources)
		executor.session.resources = nil
		if !isFailureCode(err, 1114) {
			t.Fatalf("single-table %q err = %v, want 1114", query, err)
		}
		if got := manager.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("single-table %q leaked %d bytes", query, got)
		}
	}

	distinctQuery := "SELECT DISTINCT a.id, a.pad, b.id FROM wide a CROSS JOIN narrow b WHERE b.id <= 10"
	distinctCfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          1600 << 10,
		AggregateExecutionMemoryLimitBytes: 1600 << 10,
	}}
	distinctMgr := newResourceManager(distinctCfg)
	distinctRes := newStatementResources(distinctMgr, distinctCfg, nil)
	executor.session.resources = distinctRes
	res, err := executeStatement(executor, distinctQuery)
	closeStatementResources(distinctRes)
	executor.session.resources = nil
	if err != nil {
		t.Fatalf("materialized wide distinct join exceeded 1600 KiB budget: %v", err)
	}
	if len(res.rows) != 100 {
		t.Fatalf("materialized wide distinct join rows = %d, want 100", len(res.rows))
	}
	distinctUsage := distinctMgr.usage()
	if distinctUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("materialized wide distinct join leaked %d bytes", distinctUsage.ExecutionMemoryBytes)
	}
	if distinctUsage.PeakExecutionMemoryBytes < 1300<<10 || distinctUsage.PeakExecutionMemoryBytes > 1600<<10 {
		t.Fatalf("materialized wide distinct join PeakExecutionMemoryBytes = %d, want in [%d, %d]",
			distinctUsage.PeakExecutionMemoryBytes, 1300<<10, 1600<<10)
	}

	distinctTight := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          1 << 20,
		AggregateExecutionMemoryLimitBytes: 1 << 20,
	}}
	distinctTightMgr := newResourceManager(distinctTight)
	distinctTightRes := newStatementResources(distinctTightMgr, distinctTight, nil)
	executor.session.resources = distinctTightRes
	_, err = executeStatement(executor, distinctQuery)
	closeStatementResources(distinctTightRes)
	executor.session.resources = nil
	if !isFailureCode(err, 1114) {
		t.Fatalf("tight 1 MiB materialized wide distinct join err = %v, want 1114", err)
	}
	if got := distinctTightMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("tight 1 MiB materialized wide distinct join leaked %d bytes", got)
	}

	wideOrderQuery := "SELECT a.id, a.pad, b.id FROM wide a CROSS JOIN narrow b WHERE b.id <= 10 ORDER BY a.id"
	wideOrderCfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:           1600 << 10,
		AggregateExecutionMemoryLimitBytes:  1600 << 10,
		TemporaryStorageLimitBytes:          1,
		AggregateTemporaryStorageLimitBytes: 1,
	}}
	wideOrderMgr := newResourceManager(wideOrderCfg)
	wideOrderRes := newStatementResources(wideOrderMgr, wideOrderCfg, nil)
	executor.session.resources = wideOrderRes
	executor.streamRows = true
	res, err = executeStatement(executor, wideOrderQuery)
	rowCount := 0
	if err == nil {
		rowCount, _, err = discardResultRows(res)
	}
	closeStatementResources(wideOrderRes)
	executor.session.resources = nil
	executor.streamRows = false
	if err != nil {
		t.Fatalf("wide ordered join exceeded 1600 KiB budget: %v", err)
	}
	if rowCount != 100 {
		t.Fatalf("wide ordered join rows = %d, want 100", rowCount)
	}
	wideOrderUsage := wideOrderMgr.usage()
	if wideOrderUsage.SpillCount != 0 {
		t.Fatalf("wide ordered join unexpectedly spilled: %#v", wideOrderUsage)
	}
	if wideOrderUsage.PeakExecutionMemoryBytes < 1300<<10 || wideOrderUsage.PeakExecutionMemoryBytes > 1600<<10 {
		t.Fatalf("wide ordered join PeakExecutionMemoryBytes = %d, want in [%d, %d]",
			wideOrderUsage.PeakExecutionMemoryBytes, 1300<<10, 1600<<10)
	}
	if wideOrderUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("wide ordered join leaked %d bytes", wideOrderUsage.ExecutionMemoryBytes)
	}

	computedOrderQuery := "SELECT a.id FROM wide a CROSS JOIN narrow b WHERE b.id <= 10 ORDER BY UPPER(a.pad)"
	computedTightCfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          2 << 20,
		AggregateExecutionMemoryLimitBytes: 2 << 20,
	}}
	computedTightMgr := newResourceManager(computedTightCfg)
	computedTightRes := newStatementResources(computedTightMgr, computedTightCfg, nil)
	executor.session.resources = computedTightRes
	_, err = executeStatement(executor, computedOrderQuery)
	closeStatementResources(computedTightRes)
	executor.session.resources = nil
	if !isFailureCode(err, 1114) {
		t.Fatalf("ORDER BY UPPER(a.pad) under 2 MiB err = %v, want 1114", err)
	}
	if got := computedTightMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("ORDER BY UPPER(a.pad) under 2 MiB leaked %d bytes", got)
	}

	computedGenCfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          10 << 20,
		AggregateExecutionMemoryLimitBytes: 10 << 20,
	}}
	computedGenMgr := newResourceManager(computedGenCfg)
	computedGenRes := newStatementResources(computedGenMgr, computedGenCfg, nil)
	executor.session.resources = computedGenRes
	res, err = executeStatement(executor, computedOrderQuery)
	closeStatementResources(computedGenRes)
	executor.session.resources = nil
	if err != nil {
		t.Fatalf("ORDER BY UPPER(a.pad) under 10 MiB failed: %v", err)
	}
	if len(res.rows) != 100 {
		t.Fatalf("ORDER BY UPPER(a.pad) rows = %d, want 100", len(res.rows))
	}
	computedGenUsage := computedGenMgr.usage()
	if computedGenUsage.PeakExecutionMemoryBytes < 7<<20 {
		t.Fatalf("ORDER BY UPPER(a.pad) PeakExecutionMemoryBytes = %d, want >= %d", computedGenUsage.PeakExecutionMemoryBytes, 7<<20)
	}
	if computedGenUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("ORDER BY UPPER(a.pad) under 10 MiB leaked %d bytes", computedGenUsage.ExecutionMemoryBytes)
	}

	reusedOrderQuery := "SELECT a.id FROM wide a CROSS JOIN narrow b WHERE b.id <= 10 ORDER BY a.pad"
	reusedOrderCfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:           2 << 20,
		AggregateExecutionMemoryLimitBytes:  2 << 20,
		TemporaryStorageLimitBytes:          1,
		AggregateTemporaryStorageLimitBytes: 1,
	}}
	reusedOrderMgr := newResourceManager(reusedOrderCfg)
	reusedOrderRes := newStatementResources(reusedOrderMgr, reusedOrderCfg, nil)
	executor.session.resources = reusedOrderRes
	executor.streamRows = true
	res, err = executeStatement(executor, reusedOrderQuery)
	rowCount = 0
	if err == nil {
		rowCount, _, err = discardResultRows(res)
	}
	closeStatementResources(reusedOrderRes)
	executor.session.resources = nil
	executor.streamRows = false
	if err != nil {
		t.Fatalf("ORDER BY a.pad under 2 MiB failed: %v", err)
	}
	if rowCount != 100 {
		t.Fatalf("ORDER BY a.pad rows = %d, want 100", rowCount)
	}
	reusedOrderUsage := reusedOrderMgr.usage()
	if reusedOrderUsage.SpillCount != 0 {
		t.Fatalf("ORDER BY a.pad unexpectedly spilled: %#v", reusedOrderUsage)
	}
	if reusedOrderUsage.PeakExecutionMemoryBytes < 1300<<10 || reusedOrderUsage.PeakExecutionMemoryBytes > 2<<20 {
		t.Fatalf("ORDER BY a.pad PeakExecutionMemoryBytes = %d, want in [%d, %d]",
			reusedOrderUsage.PeakExecutionMemoryBytes, 1300<<10, 2<<20)
	}
	if reusedOrderUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("ORDER BY a.pad leaked %d bytes", reusedOrderUsage.ExecutionMemoryBytes)
	}
}

func TestIssue662MaterializedDistinctJoinChargesRetainedSourceRows(t *testing.T) {
	executor := relationalSelectExecutor(t)
	seedSQL(t, executor, "CREATE TABLE dist (id INT PRIMARY KEY)")
	vals := make([]string, 30)
	for i := range vals {
		vals[i] = fmt.Sprintf("(%d)", i+1)
	}
	seedSQL(t, executor, "INSERT INTO dist VALUES "+strings.Join(vals, ","))

	query := "SELECT DISTINCT a.id, b.id FROM dist a CROSS JOIN dist b"
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			config := Config{ResourceLimits: ResourceLimits{
				ExecutionMemoryLimitBytes:          256 << 10,
				AggregateExecutionMemoryLimitBytes: 256 << 10,
			}}
			manager := newResourceManager(config)
			resources := newStatementResources(manager, config, nil)
			executor.session.resources = resources
			executor.streamRows = stream
			res, err := executeStatement(executor, query)
			if err == nil && res.stream != nil {
				_, _, err = discardResultRows(res)
			}
			closeStatementResources(resources)
			executor.session.resources = nil
			executor.streamRows = false

			if !isFailureCode(err, 1114) {
				t.Fatalf("distinct cross join under 256 KiB err = %v, want 1114", err)
			}
			var failure sqlFailure
			if !errors.As(err, &failure) || failure.state != "HY000" {
				t.Fatalf("distinct cross join failure = %#v, want SQLSTATE HY000", err)
			}
			if got := manager.usage().ExecutionMemoryBytes; got != 0 {
				t.Fatalf("distinct cross join leaked %d bytes", got)
			}

			generous := Config{ResourceLimits: ResourceLimits{
				ExecutionMemoryLimitBytes:          1 << 20,
				AggregateExecutionMemoryLimitBytes: 1 << 20,
			}}
			genManager := newResourceManager(generous)
			genResources := newStatementResources(genManager, generous, nil)
			executor.session.resources = genResources
			executor.streamRows = stream
			res, err = executeStatement(executor, query)
			rowCount := 0
			if err == nil {
				if res.stream != nil {
					rowCount, _, err = discardResultRows(res)
				} else {
					rowCount = len(res.rows)
				}
			}
			closeStatementResources(genResources)
			executor.session.resources = nil
			executor.streamRows = false

			if err != nil {
				t.Fatalf("distinct cross join under 1 MiB failed: %v", err)
			}
			if rowCount != 900 {
				t.Fatalf("distinct cross join row count = %d, want 900", rowCount)
			}
			if peak := genManager.usage().PeakExecutionMemoryBytes; peak < 412200 {
				t.Fatalf("distinct cross join peak = %d, want >= 412200", peak)
			}
			if got := genManager.usage().ExecutionMemoryBytes; got != 0 {
				t.Fatalf("distinct cross join post-success leaked %d bytes", got)
			}
		})
	}

	t.Run("spill_sort_charges_retained_rows", func(t *testing.T) {
		orderQuery := "SELECT a.id, b.id FROM dist a CROSS JOIN dist b ORDER BY a.id"

		spillCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:           256 << 10,
			AggregateExecutionMemoryLimitBytes:  256 << 10,
			TemporaryStorageLimitBytes:          4 << 20,
			AggregateTemporaryStorageLimitBytes: 4 << 20,
		}}
		spillMgr := newResourceManager(spillCfg)
		spillRes := newStatementResources(spillMgr, spillCfg, nil)
		executor.session.resources = spillRes
		executor.streamRows = true
		res, err := executeStatement(executor, orderQuery)
		rowCount := 0
		if err == nil {
			rowCount, _, err = discardResultRows(res)
		}
		closeStatementResources(spillRes)
		executor.session.resources = nil
		executor.streamRows = false
		if err != nil {
			t.Fatalf("900-row ordered cross join under 256 KiB with spill failed: %v", err)
		}
		if rowCount != 900 {
			t.Fatalf("900-row ordered cross join row count = %d, want 900", rowCount)
		}
		spillUsage := spillMgr.usage()
		if spillUsage.SpillCount == 0 {
			t.Fatalf("900-row ordered cross join under 256 KiB should have spilled, usage = %#v", spillUsage)
		}
		if spillUsage.PeakExecutionMemoryBytes > 256<<10 {
			t.Fatalf("900-row ordered cross join peak %d exceeded 256 KiB", spillUsage.PeakExecutionMemoryBytes)
		}
		if spillUsage.MemoryExhaustionCount != 0 {
			t.Fatalf("900-row ordered cross join falsely recorded memory exhaustion: %#v", spillUsage)
		}
		if spillUsage.ExecutionMemoryBytes != 0 || spillUsage.TemporaryStorageBytes != 0 {
			t.Fatalf("900-row ordered cross join leaked resources: %#v", spillUsage)
		}

		noTempCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:           256 << 10,
			AggregateExecutionMemoryLimitBytes:  256 << 10,
			TemporaryStorageLimitBytes:          1,
			AggregateTemporaryStorageLimitBytes: 1,
		}}
		noTempMgr := newResourceManager(noTempCfg)
		noTempRes := newStatementResources(noTempMgr, noTempCfg, nil)
		executor.session.resources = noTempRes
		executor.streamRows = true
		res, err = executeStatement(executor, orderQuery)
		if err == nil && res.stream != nil {
			_, _, err = discardResultRows(res)
		}
		closeStatementResources(noTempRes)
		executor.session.resources = nil
		executor.streamRows = false
		if !isFailureCode(err, 1114) {
			t.Fatalf("900-row ordered cross join under 256 KiB without temp err = %v, want 1114", err)
		}
		if usage := noTempMgr.usage(); usage.ExecutionMemoryBytes != 0 || usage.TemporaryStorageBytes != 0 {
			t.Fatalf("900-row ordered cross join without temp leaked resources: %#v", usage)
		}

		inMemCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:           1 << 20,
			AggregateExecutionMemoryLimitBytes:  1 << 20,
			TemporaryStorageLimitBytes:          1,
			AggregateTemporaryStorageLimitBytes: 1,
		}}
		inMemMgr := newResourceManager(inMemCfg)
		inMemRes := newStatementResources(inMemMgr, inMemCfg, nil)
		executor.session.resources = inMemRes
		executor.streamRows = true
		res, err = executeStatement(executor, orderQuery)
		rowCount = 0
		if err == nil {
			rowCount, _, err = discardResultRows(res)
		}
		closeStatementResources(inMemRes)
		executor.session.resources = nil
		executor.streamRows = false
		if err != nil {
			t.Fatalf("900-row ordered cross join under 1 MiB failed: %v", err)
		}
		if rowCount != 900 {
			t.Fatalf("900-row ordered cross join under 1 MiB rows = %d, want 900", rowCount)
		}
		inMemUsage := inMemMgr.usage()
		if inMemUsage.SpillCount != 0 {
			t.Fatalf("900-row ordered cross join under 1 MiB unexpectedly spilled: %#v", inMemUsage)
		}
		if inMemUsage.PeakExecutionMemoryBytes < 498600 {
			t.Fatalf("900-row ordered cross join peak = %d, want >= 498600", inMemUsage.PeakExecutionMemoryBytes)
		}
		if inMemUsage.ExecutionMemoryBytes != 0 {
			t.Fatalf("900-row ordered cross join under 1 MiB leaked %d bytes", inMemUsage.ExecutionMemoryBytes)
		}
	})

	t.Run("spill_sorter_resets_reservations_after_flush_and_direct_write", func(t *testing.T) {
		shared := freshString(strings.Repeat("s", 1024))
		row := relationalResultRow{
			values: []string{shared},
			nulls:  []bool{false},
			source: relationRow{values: []string{shared}},
		}
		singleRowBytes := int64(resultRowHeaderMemory(row) + len(shared))

		cfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:           singleRowBytes,
			AggregateExecutionMemoryLimitBytes:  singleRowBytes,
			TemporaryStorageLimitBytes:          64 << 10,
			AggregateTemporaryStorageLimitBytes: 64 << 10,
		}}
		mgr := newResourceManager(cfg)
		resources := newStatementResources(mgr, cfg, nil)
		executor.session.resources = resources
		sorter := relationalSpillSorter{
			plan: &relationalSelectPlan{
				relationalSelectEnvironment: relationalSelectEnvironment{session: executor.session},
			},
		}
		if err := sorter.append(row); err != nil {
			t.Fatalf("first append: %v", err)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != singleRowBytes {
			t.Fatalf("first append memory = %d, want %d", got, singleRowBytes)
		}
		if err := sorter.append(row); err != nil {
			t.Fatalf("second append triggering flush and recompute: %v", err)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != singleRowBytes {
			t.Fatalf("post-flush append memory = %d, want %d (must recompute shared payload for fresh run)", got, singleRowBytes)
		}
		sorter.close()
		if got := mgr.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("sorter.close leaked %d bytes", got)
		}
		closeStatementResources(resources)
		executor.session.resources = nil

		directCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:           singleRowBytes - 1,
			AggregateExecutionMemoryLimitBytes:  singleRowBytes - 1,
			TemporaryStorageLimitBytes:          64 << 10,
			AggregateTemporaryStorageLimitBytes: 64 << 10,
		}}
		directMgr := newResourceManager(directCfg)
		directRes := newStatementResources(directMgr, directCfg, nil)
		executor.session.resources = directRes
		directSorter := relationalSpillSorter{
			plan: &relationalSelectPlan{
				relationalSelectEnvironment: relationalSelectEnvironment{session: executor.session},
			},
		}
		if err := directSorter.append(row); err != nil {
			t.Fatalf("first direct writeRun: %v", err)
		}
		if err := directSorter.append(row); err != nil {
			t.Fatalf("second direct writeRun: %v", err)
		}
		if len(directSorter.rows) != 0 {
			t.Fatalf("second direct writeRun unexpectedly buffered %d rows instead of writing run", len(directSorter.rows))
		}
		if len(directSorter.runs) != 2 {
			t.Fatalf("direct writeRun runs = %d, want 2", len(directSorter.runs))
		}
		directSorter.close()
		closeStatementResources(directRes)
		executor.session.resources = nil
		if usage := directMgr.usage(); usage.ExecutionMemoryBytes != 0 || usage.TemporaryStorageBytes != 0 {
			t.Fatalf("direct writeRun leaked resources: %#v", usage)
		}
	})
}

func TestIssue662ObserveBufferedComposesWithTemporaryReservations(t *testing.T) {
	var nilSession *session
	if nilSession.statementResources() != nil {
		t.Fatal("nil session statementResources should be nil")
	}
	var nilResources *statementResources
	if nilResources.setSpiller(func() error { return nil }) != nil {
		t.Fatal("nil resources setSpiller should return nil")
	}

	config := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          300,
		AggregateExecutionMemoryLimitBytes: 300,
	}}
	manager := newResourceManager(config)
	resources := newStatementResources(manager, config, nil)
	defer closeStatementResources(resources)

	outerCalls, innerCalls := 0, 0
	outerSpiller := func() error {
		outerCalls++
		releaseStatementMemory(resources, 200)
		return nil
	}
	innerSpiller := func() error {
		innerCalls++
		return nil
	}
	if prev := resources.setSpiller(outerSpiller); prev != nil {
		t.Fatal("initial setSpiller should return nil")
	}
	prevOuter := resources.setSpiller(innerSpiller)
	if prevOuter == nil {
		t.Fatal("nested setSpiller should return previous outer spiller")
	}
	resources.setSpiller(prevOuter)
	if err := reserveStatementMemory(resources, 200); err != nil {
		t.Fatalf("reserve before nested spiller spill: %v", err)
	}
	if err := reserveStatementMemory(resources, 200); err != nil {
		t.Fatalf("reserve triggering restored outer spiller: %v", err)
	}
	if outerCalls != 1 || innerCalls != 0 {
		t.Fatalf("restored spiller counts = (outer=%d, inner=%d), want (1, 0)", outerCalls, innerCalls)
	}
	resources.setSpiller(nil)
	releaseStatementMemory(resources, 200)

	if err := observeStatementMemory(resources, 100); err != nil {
		t.Fatalf("observe initial: %v", err)
	}
	if got := manager.usage().ExecutionMemoryBytes; got != 100 {
		t.Fatalf("memory after initial observe = %d, want 100", got)
	}
	if err := observeStatementMemory(resources, 80); err != nil {
		t.Fatalf("observe below current: %v", err)
	}
	if got := manager.usage().ExecutionMemoryBytes; got != 100 {
		t.Fatalf("memory after lower observe = %d, want 100", got)
	}
	if err := observeStatementMemory(resources, 140); err != nil {
		t.Fatalf("observe growth: %v", err)
	}
	if got := manager.usage().ExecutionMemoryBytes; got != 140 {
		t.Fatalf("memory after growth observe = %d, want 140", got)
	}
	if err := observeStatementMemory(resources, 350); !isFailureCode(err, 1114) {
		t.Fatalf("observe over limit err = %v, want 1114", err)
	}
	closeStatementResources(resources)
	if got := manager.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("memory after close = %d, want 0", got)
	}

	var nilRes *statementResources
	nilRel, err := reserveTransientRow(nilRes, relationRow{})
	if err != nil {
		t.Fatalf("nil reserveTransientRow: %v", err)
	}
	nilRel()
	if _, err := acquireRetainedRow(nilRes, relationRow{}); err != nil {
		t.Fatalf("nil acquireRetainedRow: %v", err)
	}
	releaseRetainedRow(nilRes, relationRow{})
	if _, err := acquireRetainedResult(nilRes, relationalResultRow{}); err != nil {
		t.Fatalf("nil acquireRetainedResult: %v", err)
	}
	if _, ok, err := tryAcquireRetainedResult(nilRes, relationalResultRow{}); err != nil || !ok {
		t.Fatalf("nil tryAcquireRetainedResult = (%v, %v), want (true, nil)", ok, err)
	}
	releaseResultStrings(nilRes, relationalResultRow{})
	nilRes.releaseString("ignored")

	emptyRel, err := reserveTransientRow(resources, relationRow{})
	if err != nil {
		t.Fatalf("empty relationRow reserveTransientRow: %v", err)
	}
	if got := manager.usage().ExecutionMemoryBytes; got != int64(relationRowHeaderMemory(relationRow{})) {
		t.Fatalf("empty relationRow reserved = %d, want %d", got, relationRowHeaderMemory(relationRow{}))
	}
	emptyRel()
	if got := manager.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("empty relationRow release left %d bytes", got)
	}

	val := freshString("val")
	lockKey := freshString("lock-key")
	row := relationRow{values: []string{val}, lockKeys: []string{"", lockKey}}
	bigRow := relationRow{values: []string{freshString(strings.Repeat("b", 400))}}
	rel, err := reserveTransientRow(resources, row)
	if err != nil {
		t.Fatalf("reserveTransientRow: %v", err)
	}
	if _, err := acquireRetainedRow(resources, bigRow); !isFailureCode(err, 1114) {
		t.Fatalf("over-limit acquireRetainedRow err = %v, want 1114", err)
	}
	if _, ok, err := tryAcquireRetainedResult(resources, relationalResultRow{source: bigRow}); err != nil || ok {
		t.Fatalf("over-limit tryAcquireRetainedResult = (%v, %v), want (false, nil)", ok, err)
	}
	owned1, err := acquireRetainedRow(resources, row)
	if err != nil {
		t.Fatalf("valid acquireRetainedRow: %v", err)
	}
	rel()
	wantMem := owned1 + int64(len(val))
	if got := manager.usage().ExecutionMemoryBytes; got != wantMem {
		t.Fatalf("memory after claimed release = %d, want %d", got, wantMem)
	}
	releaseStatementMemory(resources, owned1)
	releaseRetainedRow(resources, row)
	if got := manager.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("memory after retained release = %d, want 0", got)
	}
	closeStatementResources(resources)
	if got := manager.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("memory after close = %d, want 0", got)
	}
}

func TestIssue662JoinCandidateAndBufferReservationsAndCleanup(t *testing.T) {
	executor := relationalSelectExecutor(t)
	seedSQL(t, executor,
		"CREATE TABLE jl (id INT PRIMARY KEY, k INT)",
		"CREATE TABLE jr (id INT PRIMARY KEY, k INT)",
		"CREATE TABLE jempty (id INT PRIMARY KEY, k INT)",
		"CREATE TABLE jnull (id INT PRIMARY KEY, k INT)",
		"CREATE TABLE jmany (id INT PRIMARY KEY, k INT)",
		"INSERT INTO jl VALUES (1, 10), (2, 20), (3, 99)",
		"INSERT INTO jr VALUES (101, 10), (102, 10), (103, 30)",
	)
	nullVals := make([]string, 50)
	manyVals := make([]string, 20)
	for i := range nullVals {
		nullVals[i] = fmt.Sprintf("(%d, NULL)", i+1)
	}
	for i := range manyVals {
		manyVals[i] = fmt.Sprintf("(%d, %d)", i+1, i+1000)
	}
	seedSQL(t, executor,
		"INSERT INTO jnull VALUES "+strings.Join(nullVals, ","),
		"INSERT INTO jmany VALUES "+strings.Join(manyVals, ","),
	)

	queries := []struct {
		name  string
		query string
		want  [][]string
	}{
		{"hash_inner", "SELECT COUNT(*) FROM jl JOIN jr ON jl.k = jr.k", [][]string{{"2"}}},
		{"hash_left", "SELECT COUNT(*) FROM jl LEFT JOIN jr ON jl.k = jr.k", [][]string{{"4"}}},
		{"hash_right", "SELECT COUNT(*) FROM jl RIGHT JOIN jr ON jl.k = jr.k", [][]string{{"3"}}},
		{"nested_filter", "SELECT COUNT(*) FROM jl JOIN jr ON jl.k < jr.k", [][]string{{"2"}}},
		{"nested_left", "SELECT COUNT(*) FROM jl LEFT JOIN jr ON jl.k < jr.k", [][]string{{"3"}}},
		{"nested_right", "SELECT COUNT(*) FROM jl RIGHT JOIN jr ON jl.k < jr.k", [][]string{{"4"}}},
		{"nested_right_empty_left", "SELECT COUNT(*) FROM (SELECT id, k FROM jl WHERE id < 0) e RIGHT JOIN jr ON e.k < jr.k", [][]string{{"3"}}},
	}

	for _, tc := range queries {
		t.Run(tc.name+"/succeeds_and_releases", func(t *testing.T) {
			config := Config{ResourceLimits: ResourceLimits{
				ExecutionMemoryLimitBytes:          64 << 10,
				AggregateExecutionMemoryLimitBytes: 64 << 10,
			}}
			manager := newResourceManager(config)
			resources := newStatementResources(manager, config, nil)
			executor.session.resources = resources
			res, err := executeStatement(executor, tc.query)
			closeStatementResources(resources)
			executor.session.resources = nil
			if err != nil {
				t.Fatalf("%s failed: %v", tc.name, err)
			}
			if !reflect.DeepEqual(res.rows, tc.want) {
				t.Fatalf("%s rows = %#v, want %#v", tc.name, res.rows, tc.want)
			}
			if got := manager.usage().ExecutionMemoryBytes; got != 0 {
				t.Fatalf("%s leaked %d bytes", tc.name, got)
			}
		})
	}

	t.Run("tight_limits_release_on_failure", func(t *testing.T) {
		limits := []int64{1, 10, 40, 80, 140, 220, 320}
		failQueries := []string{
			"SELECT COUNT(*) FROM jl JOIN jr ON jl.k = jr.k",
			"SELECT COUNT(*) FROM jl LEFT JOIN jr ON jl.k = jr.k",
			"SELECT COUNT(*) FROM jl RIGHT JOIN jr ON jl.k = jr.k",
			"SELECT COUNT(*) FROM jl JOIN jr ON jl.k < jr.k",
			"SELECT COUNT(*) FROM jl LEFT JOIN jr ON jl.k < jr.k",
			"SELECT COUNT(*) FROM jl RIGHT JOIN jr ON jl.k < jr.k",
		}
		for _, limit := range limits {
			for _, query := range failQueries {
				config := Config{ResourceLimits: ResourceLimits{
					ExecutionMemoryLimitBytes:          limit,
					AggregateExecutionMemoryLimitBytes: limit,
				}}
				manager := newResourceManager(config)
				resources := newStatementResources(manager, config, nil)
				executor.session.resources = resources
				_, err := executeStatement(executor, query)
				closeStatementResources(resources)
				executor.session.resources = nil
				if !isFailureCode(err, 1114) {
					t.Fatalf("limit=%d query=%q err=%v, want 1114", limit, query, err)
				}
				if got := manager.usage().ExecutionMemoryBytes; got != 0 {
					t.Fatalf("limit=%d query=%q leaked %d bytes", limit, query, got)
				}
			}
		}
	})

	t.Run("hash_all_null_keys_and_mid_build_exhaustion", func(t *testing.T) {
		genCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          64 << 10,
			AggregateExecutionMemoryLimitBytes: 64 << 10,
		}}
		genMgr := newResourceManager(genCfg)
		genRes := newStatementResources(genMgr, genCfg, nil)
		executor.session.resources = genRes
		executor.streamRows = true
		res, err := executeStatement(executor, "SELECT jl.id, jnull.id FROM jl JOIN jnull ON jl.k = jnull.k")
		if err == nil {
			_, _, err = discardResultRows(res)
		}
		executor.streamRows = false
		if err != nil {
			closeStatementResources(genRes)
			executor.session.resources = nil
			t.Fatalf("all-null hash join failed: %v", err)
		}
		usage := genMgr.usage()
		if usage.PeakExecutionMemoryBytes < 50 {
			closeStatementResources(genRes)
			executor.session.resources = nil
			t.Fatalf("all-null hash join PeakExecutionMemoryBytes = %d, want >= 50", usage.PeakExecutionMemoryBytes)
		}
		if usage.ExecutionMemoryBytes != 0 {
			closeStatementResources(genRes)
			executor.session.resources = nil
			t.Fatalf("all-null hash join left %d bytes before close", usage.ExecutionMemoryBytes)
		}
		closeStatementResources(genRes)
		executor.session.resources = nil

		nullTight := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          10,
			AggregateExecutionMemoryLimitBytes: 10,
		}}
		nullMgr := newResourceManager(nullTight)
		nullRes := newStatementResources(nullMgr, nullTight, nil)
		executor.session.resources = nullRes
		executor.streamRows = true
		res, err = executeStatement(executor, "SELECT jl.id, jnull.id FROM jl JOIN jnull ON jl.k = jnull.k")
		if err == nil {
			_, _, err = discardResultRows(res)
		}
		executor.streamRows = false
		if !isFailureCode(err, 1114) {
			closeStatementResources(nullRes)
			executor.session.resources = nil
			t.Fatalf("all-null hash join under 10 B err = %v, want 1114", err)
		}
		if got := nullMgr.usage().ExecutionMemoryBytes; got != 0 {
			closeStatementResources(nullRes)
			executor.session.resources = nil
			t.Fatalf("all-null hash join leaked %d bytes before close", got)
		}
		closeStatementResources(nullRes)
		executor.session.resources = nil

		midCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          200,
			AggregateExecutionMemoryLimitBytes: 200,
		}}
		midMgr := newResourceManager(midCfg)
		midRes := newStatementResources(midMgr, midCfg, nil)
		executor.session.resources = midRes
		executor.streamRows = true
		res, err = executeStatement(executor, "SELECT jl.id, jmany.id FROM jl JOIN jmany ON jl.k = jmany.k")
		if err == nil {
			_, _, err = discardResultRows(res)
		}
		executor.streamRows = false
		if !isFailureCode(err, 1114) {
			closeStatementResources(midRes)
			executor.session.resources = nil
			t.Fatalf("mid-build hash join err = %v, want 1114", err)
		}
		if midMgr.usage().PeakExecutionMemoryBytes == 0 || midMgr.usage().PeakExecutionMemoryBytes > 200 {
			closeStatementResources(midRes)
			executor.session.resources = nil
			t.Fatalf("mid-build PeakExecutionMemoryBytes = %d, want in (0, 200]", midMgr.usage().PeakExecutionMemoryBytes)
		}
		if got := midMgr.usage().ExecutionMemoryBytes; got != 0 {
			closeStatementResources(midRes)
			executor.session.resources = nil
			t.Fatalf("mid-build hash join leaked %d bytes before close", got)
		}
		closeStatementResources(midRes)
		executor.session.resources = nil
	})

	t.Run("buffered_join_does_not_double_charge_candidates", func(t *testing.T) {
		query := "SELECT jl.id, jr.id FROM jl CROSS JOIN jr"
		measureCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          64 << 10,
			AggregateExecutionMemoryLimitBytes: 64 << 10,
		}}
		measureMgr := newResourceManager(measureCfg)
		measureRes := newStatementResources(measureMgr, measureCfg, nil)
		executor.session.resources = measureRes
		plan, err := parseRelationalSelect(&relationExecutor{session: executor.session}, query)
		if err != nil {
			t.Fatalf("parse cross join: %v", err)
		}
		collected, release, err := collectRelationalResultRows(plan)
		exactRetained := measureMgr.usage().ExecutionMemoryBytes
		exactPeak := measureMgr.usage().PeakExecutionMemoryBytes
		if release != nil {
			release()
		}
		afterClose := measureMgr.usage().ExecutionMemoryBytes
		closeStatementResources(measureRes)
		executor.session.resources = nil
		if err != nil || len(collected) != 9 {
			t.Fatalf("measure cross join = (%d rows, %v)", len(collected), err)
		}
		leftRowHeader := int64(unsafe.Sizeof(relationRow{})) + 3*int64(unsafe.Sizeof(""))
		if exactPeak != exactRetained+leftRowHeader {
			t.Fatalf("peak %d != retained %d + live left row header %d, temporary candidate overlapped buffered reservation", exactPeak, exactRetained, leftRowHeader)
		}
		if afterClose != 0 {
			t.Fatalf("release() left %d bytes reserved", afterClose)
		}

		exactCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          exactPeak,
			AggregateExecutionMemoryLimitBytes: exactPeak,
		}}
		exactMgr := newResourceManager(exactCfg)
		exactRes := newStatementResources(exactMgr, exactCfg, nil)
		executor.session.resources = exactRes
		plan, err = parseRelationalSelect(&relationExecutor{session: executor.session}, query)
		if err != nil {
			t.Fatalf("parse exact-budget cross join: %v", err)
		}
		collected, release, err = collectRelationalResultRows(plan)
		if release != nil {
			release()
		}
		closeStatementResources(exactRes)
		executor.session.resources = nil
		if err != nil || len(collected) != 9 {
			t.Fatalf("exact-budget cross join (%d B) = (%d rows, %v)", exactRetained, len(collected), err)
		}
		if got := exactMgr.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("exact-budget cross join leaked %d bytes", got)
		}
	})

	t.Run("joined_sort_spills_cleanly_under_tight_memory_budget", func(t *testing.T) {
		sortCases := []struct {
			name  string
			query string
			limit int64
			want  [][]string
		}{
			{
				name:  "nested_cross_join_sort",
				query: "SELECT jl.id, jr.id FROM jl CROSS JOIN jr ORDER BY jr.id DESC, jl.id ASC",
				limit: 900,
				want: [][]string{
					{"1", "103"}, {"2", "103"}, {"3", "103"},
					{"1", "102"}, {"2", "102"}, {"3", "102"},
					{"1", "101"}, {"2", "101"}, {"3", "101"},
				},
			},
			{
				name:  "hash_join_sort",
				query: "SELECT jl.id, jr.id FROM jl JOIN jr ON jl.k = jr.k ORDER BY jr.id DESC",
				limit: 800,
				want:  [][]string{{"1", "102"}, {"1", "101"}},
			},
		}
		for _, tc := range sortCases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := Config{ResourceLimits: ResourceLimits{
					ExecutionMemoryLimitBytes:           tc.limit,
					AggregateExecutionMemoryLimitBytes:  tc.limit,
					TemporaryStorageLimitBytes:          16 << 10,
					AggregateTemporaryStorageLimitBytes: 16 << 10,
				}}
				mgr := newResourceManager(cfg)
				resources := newStatementResources(mgr, cfg, nil)
				executor.session.resources = resources
				executor.streamRows = true
				res, err := executeStatement(executor, tc.query)
				var rows [][]string
				if err == nil {
					err = res.stream(func(row []string, _ []bool) error {
						rows = append(rows, append([]string(nil), row...))
						return nil
					})
				}
				closeStatementResources(resources)
				executor.session.resources = nil
				executor.streamRows = false
				if err != nil {
					t.Fatalf("%s failed: %v", tc.name, err)
				}
				if !reflect.DeepEqual(rows, tc.want) {
					t.Fatalf("%s rows = %#v, want %#v", tc.name, rows, tc.want)
				}
				usage := mgr.usage()
				if usage.SpillCount == 0 {
					t.Fatalf("%s expected spill, usage = %#v", tc.name, usage)
				}
				if usage.PeakExecutionMemoryBytes > tc.limit {
					t.Fatalf("%s peak %d exceeded limit %d", tc.name, usage.PeakExecutionMemoryBytes, tc.limit)
				}
				if usage.ExecutionMemoryBytes != 0 || usage.TemporaryStorageBytes != 0 {
					t.Fatalf("%s leaked resources: %#v", tc.name, usage)
				}
				if usage.MemoryExhaustionCount != 0 {
					t.Fatalf("%s falsely recorded memory exhaustion: %#v", tc.name, usage)
				}
			})
		}

		t.Run("spiller_temp_exhaustion_propagates", func(t *testing.T) {
			cfg := Config{ResourceLimits: ResourceLimits{
				ExecutionMemoryLimitBytes:           800,
				AggregateExecutionMemoryLimitBytes:  800,
				TemporaryStorageLimitBytes:          1,
				AggregateTemporaryStorageLimitBytes: 1,
			}}
			mgr := newResourceManager(cfg)
			resources := newStatementResources(mgr, cfg, nil)
			executor.session.resources = resources
			executor.streamRows = true
			_, err := executeStatement(executor, "SELECT jl.id, jr.id FROM jl CROSS JOIN jr ORDER BY jr.id DESC")
			snap := statementResourceSnapshot(resources)
			closeStatementResources(resources)
			executor.session.resources = nil
			executor.streamRows = false
			if !isFailureCode(err, 1114) || snap.failure != "temporary_storage_exhausted" {
				t.Fatalf("temp exhaustion during spiller flush = (%v, %#v)", err, snap)
			}
			if usage := mgr.usage(); usage.ExecutionMemoryBytes != 0 || usage.TemporaryStorageBytes != 0 {
				t.Fatalf("leaked resources after temp exhaustion: %#v", usage)
			}
		})

		t.Run("nested_correlated_ordered_subquery_preserves_outer_spiller", func(t *testing.T) {
			cfg := Config{ResourceLimits: ResourceLimits{
				ExecutionMemoryLimitBytes:           900,
				AggregateExecutionMemoryLimitBytes:  900,
				TemporaryStorageLimitBytes:          16 << 10,
				AggregateTemporaryStorageLimitBytes: 16 << 10,
			}}
			mgr := newResourceManager(cfg)
			resources := newStatementResources(mgr, cfg, nil)
			executor.session.resources = resources
			executor.streamRows = true
			res, err := executeStatement(executor, "SELECT jl.id, jr.id, (SELECT inner_l.id FROM jl inner_l WHERE inner_l.id = jl.id ORDER BY inner_l.id DESC LIMIT 1) FROM jl CROSS JOIN jr ORDER BY jr.id DESC, jl.id ASC")
			var rows [][]string
			if err == nil {
				err = res.stream(func(row []string, _ []bool) error {
					rows = append(rows, append([]string(nil), row...))
					return nil
				})
			}
			closeStatementResources(resources)
			executor.session.resources = nil
			executor.streamRows = false
			if err != nil {
				t.Fatalf("nested correlated ordered subquery failed: %v", err)
			}
			want := [][]string{
				{"1", "103", "1"}, {"2", "103", "2"}, {"3", "103", "3"},
				{"1", "102", "1"}, {"2", "102", "2"}, {"3", "102", "3"},
				{"1", "101", "1"}, {"2", "101", "2"}, {"3", "101", "3"},
			}
			if !reflect.DeepEqual(rows, want) {
				t.Fatalf("nested correlated ordered subquery rows = %#v, want %#v", rows, want)
			}
			usage := mgr.usage()
			if usage.SpillCount == 0 {
				t.Fatalf("expected outer sort spill after correlated ordered subquery, usage = %#v", usage)
			}
			if usage.PeakExecutionMemoryBytes > 900 {
				t.Fatalf("nested correlated sort peak %d exceeded limit 900", usage.PeakExecutionMemoryBytes)
			}
			if usage.ExecutionMemoryBytes != 0 || usage.TemporaryStorageBytes != 0 {
				t.Fatalf("nested correlated sort leaked resources: %#v", usage)
			}
		})

		t.Run("candidate_exceeding_empty_limit_still_fails", func(t *testing.T) {
			cfg := Config{ResourceLimits: ResourceLimits{
				ExecutionMemoryLimitBytes:           50,
				AggregateExecutionMemoryLimitBytes:  50,
				TemporaryStorageLimitBytes:          16 << 10,
				AggregateTemporaryStorageLimitBytes: 16 << 10,
			}}
			mgr := newResourceManager(cfg)
			resources := newStatementResources(mgr, cfg, nil)
			executor.session.resources = resources
			executor.streamRows = true
			_, err := executeStatement(executor, "SELECT jl.id, jr.id FROM jl CROSS JOIN jr ORDER BY jr.id DESC")
			closeStatementResources(resources)
			executor.session.resources = nil
			executor.streamRows = false
			if !isFailureCode(err, 1114) {
				t.Fatalf("oversized join candidate sort err = %v, want 1114", err)
			}
			if usage := mgr.usage(); usage.ExecutionMemoryBytes != 0 || usage.TemporaryStorageBytes != 0 {
				t.Fatalf("leaked resources after oversized candidate: %#v", usage)
			}
		})
	})

	t.Run("filtered_out_candidate_is_reserved_then_released", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			query string
		}{
			{"nested", "SELECT jl.id, jr.id FROM jl JOIN jr ON jl.k = 9999"},
			{"hash", "SELECT jempty.id, jr.id FROM jempty JOIN jr ON jempty.k = jr.k"},
			{"unmatched_right_stream", "SELECT jempty.id, jr.id FROM jempty RIGHT JOIN jr ON jempty.k < jr.k"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				config := Config{ResourceLimits: ResourceLimits{
					ExecutionMemoryLimitBytes:          64 << 10,
					AggregateExecutionMemoryLimitBytes: 64 << 10,
				}}
				manager := newResourceManager(config)
				resources := newStatementResources(manager, config, nil)
				executor.session.resources = resources
				executor.streamRows = true
				defer func() {
					executor.streamRows = false
					closeStatementResources(resources)
					executor.session.resources = nil
				}()

				res, err := executeStatement(executor, tc.query)
				if err != nil {
					t.Fatalf("streaming join: %v", err)
				}
				_, _, err = discardResultRows(res)
				if err != nil {
					t.Fatalf("discard err = %v", err)
				}
				usage := manager.usage()
				if usage.PeakExecutionMemoryBytes == 0 {
					t.Fatal("expected non-zero peak reservation for join work")
				}
				if usage.ExecutionMemoryBytes != 0 {
					t.Fatalf("join left %d bytes reserved before statement close", usage.ExecutionMemoryBytes)
				}
			})
		}
	})

	t.Run("streaming_limit_and_predicate_error_release_before_close", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			query    string
			limit    int64
			wantCode uint16
		}{
			{"hash_build_only_limit", "SELECT jempty.id, jr.id FROM jempty JOIN jr ON jempty.k = jr.k", 1, 1114},
			{"filtered_candidate_limit", "SELECT jl.id, jr.id FROM jl JOIN jr ON jl.k = 9999", 1, 1114},
			{"unmatched_right_limit", "SELECT jempty.id, jr.id FROM jempty RIGHT JOIN jr ON jempty.k < jr.k", 1, 1114},
			{"join_predicate_error", "SELECT jl.id, jr.id FROM jl JOIN jr ON (SELECT id FROM jl) = jr.id", 64 << 10, 1242},
		} {
			t.Run(tc.name, func(t *testing.T) {
				config := Config{ResourceLimits: ResourceLimits{
					ExecutionMemoryLimitBytes:          tc.limit,
					AggregateExecutionMemoryLimitBytes: tc.limit,
				}}
				manager := newResourceManager(config)
				resources := newStatementResources(manager, config, nil)
				executor.session.resources = resources
				executor.streamRows = true
				defer func() {
					executor.streamRows = false
					closeStatementResources(resources)
					executor.session.resources = nil
				}()

				res, err := executeStatement(executor, tc.query)
				if err == nil {
					_, _, err = discardResultRows(res)
				}
				if !isFailureCode(err, tc.wantCode) {
					t.Fatalf("%s err = %v, want code %d", tc.name, err, tc.wantCode)
				}
				if got := manager.usage().ExecutionMemoryBytes; got != 0 {
					t.Fatalf("%s left %d bytes reserved before statement close", tc.name, got)
				}
				closeStatementResources(resources)
				if got := manager.usage().ExecutionMemoryBytes; got != 0 {
					t.Fatalf("%s left %d bytes reserved after statement close", tc.name, got)
				}
			})
		}
	})

	t.Run("live_cancellation_releases_active_join_reservations", func(t *testing.T) {
		liveExec := relationalSelectExecutor(t)
		seedSQL(t, liveExec, "CREATE TABLE big (id INT PRIMARY KEY)")
		bigVals := make([]string, 1500)
		for i := range bigVals {
			bigVals[i] = fmt.Sprintf("(%d)", i+1)
		}
		seedSQL(t, liveExec, "INSERT INTO big VALUES "+strings.Join(bigVals, ","))

		cancel := make(chan struct{})
		config := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          512 << 20,
			AggregateExecutionMemoryLimitBytes: 512 << 20,
		}}
		manager := newResourceManager(config)
		resources := newStatementResources(manager, config, cancel)
		liveExec.session.resources = resources

		errCh := make(chan error, 1)
		go func() {
			_, err := executeStatement(liveExec, "SELECT COUNT(*) FROM big a CROSS JOIN big b")
			errCh <- err
		}()

		var activeBytes int64
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if cur := manager.usage().ExecutionMemoryBytes; cur > 0 {
				activeBytes = cur
				break
			}
			time.Sleep(100 * time.Microsecond)
		}
		close(cancel)
		err := <-errCh
		closeStatementResources(resources)
		liveExec.session.resources = nil

		if activeBytes <= 0 {
			t.Fatal("failed to observe active ExecutionMemoryBytes > 0 during live join")
		}
		if !isFailureCode(err, 1317) {
			t.Fatalf("live cancelled join err = %v, want 1317", err)
		}
		if got := manager.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("live cancelled join leaked %d bytes", got)
		}
	})

	t.Run("hash_duplicate_keys_charged_once", func(t *testing.T) {
		dupExec := relationalSelectExecutor(t)
		seedSQL(t, dupExec,
			"CREATE TABLE jdupl (id INT PRIMARY KEY, k VARCHAR(5000))",
			"CREATE TABLE jdup (id INT PRIMARY KEY, k VARCHAR(5000))",
		)
		longKey := strings.Repeat("k", 4<<10)
		dupVals := make([]string, 20)
		for i := range dupVals {
			dupVals[i] = fmt.Sprintf("(%d, '%s')", i+1, longKey)
		}
		seedSQL(t, dupExec,
			fmt.Sprintf("INSERT INTO jdupl VALUES (1, '%s')", longKey),
			"INSERT INTO jdup VALUES "+strings.Join(dupVals, ","),
		)

		cfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          16 << 10,
			AggregateExecutionMemoryLimitBytes: 16 << 10,
		}}
		mgr := newResourceManager(cfg)
		resources := newStatementResources(mgr, cfg, nil)
		dupExec.session.resources = resources
		dupExec.streamRows = true
		res, err := executeStatement(dupExec, "SELECT jdupl.id, jdup.id FROM jdupl JOIN jdup ON jdupl.k = jdup.k")
		rowCount := 0
		if err == nil {
			rowCount, _, err = discardResultRows(res)
		}
		closeStatementResources(resources)
		dupExec.session.resources = nil
		dupExec.streamRows = false
		if err != nil {
			t.Fatalf("duplicate long hash key join under 16 KiB failed: %v", err)
		}
		if rowCount != 20 {
			t.Fatalf("duplicate long hash key join rows = %d, want 20", rowCount)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("duplicate long hash key join leaked %d bytes", got)
		}

		tightCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          4 << 10,
			AggregateExecutionMemoryLimitBytes: 4 << 10,
		}}
		tightMgr := newResourceManager(tightCfg)
		tightRes := newStatementResources(tightMgr, tightCfg, nil)
		dupExec.session.resources = tightRes
		dupExec.streamRows = true
		res, err = executeStatement(dupExec, "SELECT jdupl.id, jdup.id FROM jdupl JOIN jdup ON jdupl.k = jdup.k")
		if err == nil {
			_, _, err = discardResultRows(res)
		}
		closeStatementResources(tightRes)
		dupExec.session.resources = nil
		dupExec.streamRows = false
		if !isFailureCode(err, 1114) {
			t.Fatalf("duplicate long hash key join under 4 KiB err = %v, want 1114", err)
		}
		if got := tightMgr.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("duplicate long hash key join under 4 KiB leaked %d bytes", got)
		}
	})

	t.Run("chained_three_way_joins_hold_intermediate_candidates", func(t *testing.T) {
		rowStruct := int64(unsafe.Sizeof(relationRow{}))
		strHdr := int64(unsafe.Sizeof(""))
		intermediateHdr := rowStruct + (4+2)*strHdr
		leafHdr := rowStruct + (6+3)*strHdr
		keyLen := int64(len("3:1012:10"))

		cases := []struct {
			name       string
			query      string
			tightLimit int64
			minPeak    int64
			wantRows   int
		}{
			{
				name:       "nested_cross_chain",
				query:      "SELECT jl.id, jr.id, j2.id FROM jl CROSS JOIN jr CROSS JOIN jl j2",
				tightLimit: leafHdr + keyLen + 32,
				minPeak:    intermediateHdr + keyLen + leafHdr,
				wantRows:   27,
			},
			{
				name:       "unmatched_left_chain",
				query:      "SELECT jl.id, jr.id, j2.id FROM jl LEFT JOIN jr ON jl.k = 9999 CROSS JOIN jl j2",
				tightLimit: leafHdr + keyLen + 32,
				minPeak:    intermediateHdr + leafHdr,
				wantRows:   9,
			},
			{
				name:       "unmatched_right_chain",
				query:      "SELECT e.id, jr.id, j2.id FROM (SELECT id, k FROM jl WHERE id < 0) e RIGHT JOIN jr ON e.k < jr.k CROSS JOIN jl j2",
				tightLimit: leafHdr + keyLen + 32,
				minPeak:    intermediateHdr + keyLen + leafHdr,
				wantRows:   9,
			},
			{
				name:       "hash_chain",
				query:      "SELECT jl.id, jr.id, j2.id FROM jl JOIN jr ON jl.k = jr.k JOIN jl j2 ON jr.k = j2.k",
				tightLimit: 400,
				minPeak:    intermediateHdr + keyLen + leafHdr + 200,
				wantRows:   2,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				tightCfg := Config{ResourceLimits: ResourceLimits{
					ExecutionMemoryLimitBytes:          tc.tightLimit,
					AggregateExecutionMemoryLimitBytes: tc.tightLimit,
				}}
				tightMgr := newResourceManager(tightCfg)
				tightRes := newStatementResources(tightMgr, tightCfg, nil)
				executor.session.resources = tightRes
				executor.streamRows = true
				res, err := executeStatement(executor, tc.query)
				if err == nil && res.stream != nil {
					_, _, err = discardResultRows(res)
				}
				closeStatementResources(tightRes)
				executor.session.resources = nil
				executor.streamRows = false
				if !isFailureCode(err, 1114) {
					t.Fatalf("%s under tight limit %d err = %v, want 1114", tc.name, tc.tightLimit, err)
				}
				if got := tightMgr.usage().ExecutionMemoryBytes; got != 0 {
					t.Fatalf("%s under tight limit leaked %d bytes", tc.name, got)
				}

				genCfg := Config{ResourceLimits: ResourceLimits{
					ExecutionMemoryLimitBytes:          64 << 10,
					AggregateExecutionMemoryLimitBytes: 64 << 10,
				}}
				genMgr := newResourceManager(genCfg)
				genRes := newStatementResources(genMgr, genCfg, nil)
				executor.session.resources = genRes
				executor.streamRows = true
				res, err = executeStatement(executor, tc.query)
				rowCount := 0
				if err == nil {
					if res.stream != nil {
						rowCount, _, err = discardResultRows(res)
					} else {
						rowCount = len(res.rows)
					}
				}
				closeStatementResources(genRes)
				executor.session.resources = nil
				executor.streamRows = false
				if err != nil {
					t.Fatalf("%s under 64 KiB failed: %v", tc.name, err)
				}
				if rowCount != tc.wantRows {
					t.Fatalf("%s rows = %d, want %d", tc.name, rowCount, tc.wantRows)
				}
				usage := genMgr.usage()
				if usage.PeakExecutionMemoryBytes < tc.minPeak {
					t.Fatalf("%s PeakExecutionMemoryBytes = %d, want >= %d", tc.name, usage.PeakExecutionMemoryBytes, tc.minPeak)
				}
				if usage.ExecutionMemoryBytes != 0 {
					t.Fatalf("%s leaked %d bytes", tc.name, usage.ExecutionMemoryBytes)
				}
			})
		}
	})

	t.Run("explain_analyze_join_memory_matches_joined_row_memory", func(t *testing.T) {
		baseJoined := int(unsafe.Sizeof(relationRow{})) + (4+2)*int(unsafe.Sizeof(""))
		rightKeyLen := len("3:1032:30")
		matchedKeyLen := len("3:1012:10")
		bucketOverhead := int(unsafe.Sizeof("") + unsafe.Sizeof([]int(nil)))
		intSize := int(unsafe.Sizeof(int(0)))
		hashBuildBytes := 3 + 2*(len("num:10")+bucketOverhead) + 3*intSize
		cases := []struct {
			name  string
			query string
			want  int
		}{
			{
				name:  "nested_inner",
				query: "EXPLAIN ANALYZE FORMAT=JSON SELECT jl.id, jr.id FROM jl JOIN jr ON jl.k < jr.k",
				want:  baseJoined + rightKeyLen,
			},
			{
				name:  "nested_right",
				query: "EXPLAIN ANALYZE FORMAT=JSON SELECT jl.id, jr.id FROM jl RIGHT JOIN jr ON jl.k < jr.k",
				want:  max(baseJoined+rightKeyLen, baseJoined+matchedKeyLen),
			},
			{
				name:  "hash_inner",
				query: "EXPLAIN ANALYZE FORMAT=JSON SELECT jl.id, jr.id FROM jl JOIN jr ON jl.k = jr.k",
				want:  hashBuildBytes + baseJoined + matchedKeyLen,
			},
			{
				name:  "nested_all_false_on",
				query: "EXPLAIN ANALYZE FORMAT=JSON SELECT jl.id, jr.id FROM jl JOIN jr ON jl.k < jr.k AND 1 = 0",
				want:  baseJoined + rightKeyLen,
			},
			{
				name:  "nested_eq_all_false_on",
				query: "EXPLAIN ANALYZE FORMAT=JSON SELECT jl.id, jr.id FROM jl JOIN jr ON jl.k = jr.k AND 1 = 0",
				want:  baseJoined + rightKeyLen,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res, err := executeStatement(executor, tc.query)
				if err != nil {
					t.Fatalf("explain analyze %s: %v", tc.name, err)
				}
				var doc map[string]any
				if err := json.Unmarshal([]byte(res.rows[0][0]), &doc); err != nil {
					t.Fatalf("unmarshal explain: %v", err)
				}
				got, found := findJoinPeakMemory(doc["plan"].(map[string]any))
				if !found {
					t.Fatalf("join operator not found in plan: %v", res.rows[0][0])
				}
				if got != tc.want {
					t.Fatalf("%s join peak_memory_bytes = %d, want %d", tc.name, got, tc.want)
				}
			})
		}
	})
}

func findJoinPeakMemory(node map[string]any) (int, bool) {
	if kind, _ := node["kind"].(string); kind == "join" {
		if actual, ok := node["actual"].(map[string]any); ok {
			if mem, ok := actual["peak_memory_bytes"].(float64); ok {
				return int(mem), true
			}
		}
	}
	for _, key := range []string{"inputs", "children"} {
		items, _ := node[key].([]any)
		for _, item := range items {
			if child, ok := item.(map[string]any); ok {
				if mem, found := findJoinPeakMemory(child); found {
					return mem, true
				}
			}
		}
	}
	return 0, false
}

func waitForExecutionMemoryZero(t *testing.T, readUsage func() ResourceUsage) ResourceUsage {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		usage := readUsage()
		if usage.ExecutionMemoryBytes == 0 || !time.Now().Before(deadline) {
			return usage
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestIssue662ConcurrentCartesianJoinRespectsAggregateMemoryLimit(t *testing.T) {
	const (
		aggregateLimitBytes = 64 << 20
		statementLimitBytes = 48 << 20
		// Default GOGC=100 targets 2x marked live heap. Eight workers growing
		// []relationRow slices concurrently leave prior backing arrays as
		// floating garbage during concurrent mark (~90 MiB marked -> ~180 MiB
		// GC target), plus concurrent-mark overshoot and connection buffers.
		heapAllowanceBytes = 160 << 20
		concurrency        = 8
		tableRows          = 1500
	)

	store, err := catalog.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Rows().Close() })
	admin := catalog.InitialAdministrator("admin", credential.PasswordHash("issue662-secret"))
	if err := store.CreateAccount(admin); err != nil {
		t.Fatal(err)
	}

	server, err := NewWithConfig("127.0.0.1:0", Config{
		Catalog: store,
		ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          statementLimitBytes,
			AggregateExecutionMemoryLimitBytes: aggregateLimitBytes,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve()
	t.Cleanup(func() { _ = server.CloseGracefully() })

	cfg := driver.NewConfig()
	cfg.User, cfg.Passwd = "admin", "issue662-secret"
	cfg.Net, cfg.Addr = "tcp", server.Listener.Addr().String()
	cfg.Timeout, cfg.ReadTimeout, cfg.WriteTimeout = 60*time.Second, 60*time.Second, 60*time.Second
	db, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(concurrency + 2)
	db.SetMaxIdleConns(concurrency + 2)
	t.Cleanup(func() { _ = db.Close() })

	for _, stmt := range []string{
		"CREATE DATABASE issue662",
		"CREATE TABLE issue662.nums (id INT PRIMARY KEY)",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	values := make([]string, tableRows)
	for i := range values {
		values[i] = fmt.Sprintf("(%d)", i+1)
	}
	if _, err := db.Exec("INSERT INTO issue662.nums VALUES " + strings.Join(values, ",")); err != nil {
		t.Fatalf("seed rows: %v", err)
	}

	runtime.GC()
	runtime.GC()
	baseline := heapObjectsBytes()

	var peakHeap atomic.Uint64
	peakHeap.Store(baseline)
	stopSampler := make(chan struct{})
	samplerDone := make(chan struct{})
	go func() {
		defer close(samplerDone)
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			cur := heapObjectsBytes()
			for {
				prev := peakHeap.Load()
				if cur <= prev || peakHeap.CompareAndSwap(prev, cur) {
					break
				}
			}
			select {
			case <-stopSampler:
				return
			case <-ticker.C:
			}
		}
	}()

	start := make(chan struct{})
	errs := make([]error, concurrency)
	var wg sync.WaitGroup
	for i := 0; i < concurrency; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			var count int64
			errs[idx] = db.QueryRow("SELECT COUNT(*) FROM issue662.nums a CROSS JOIN issue662.nums b").Scan(&count)
		}(i)
	}
	close(start)
	wg.Wait()
	close(stopSampler)
	<-samplerDone

	aggregateRejects := 0
	for i, qErr := range errs {
		if qErr == nil {
			t.Errorf("worker %d succeeded, want MySQL error 1114 (HY000)", i)
			continue
		}
		var myErr *driver.MySQLError
		if !errors.As(qErr, &myErr) || myErr.Number != 1114 || myErr.SQLState != [5]byte{'H', 'Y', '0', '0', '0'} {
			t.Errorf("worker %d error = %v, want MySQL error 1114 SQLSTATE HY000", i, qErr)
			continue
		}
		if strings.Contains(myErr.Message, "aggregate execution memory limit exceeded") {
			aggregateRejects++
		}
	}

	usage := waitForExecutionMemoryZero(t, server.Diagnostics.Usage)
	peak := peakHeap.Load()
	ceiling := baseline + aggregateLimitBytes + heapAllowanceBytes
	t.Logf("baseline=%d MiB peak_objects=%d MiB delta=%d MiB ceiling_delta=%d MiB server_peak_reserved=%d MiB aggregate_rejects=%d",
		baseline>>20, peak>>20, (peak-baseline)>>20, (aggregateLimitBytes+heapAllowanceBytes)>>20,
		usage.PeakExecutionMemoryBytes>>20, aggregateRejects)
	if aggregateRejects == 0 {
		t.Errorf("no worker hit aggregate execution memory limit; errors = %v", errs)
	}
	if usage.PeakExecutionMemoryBytes <= statementLimitBytes {
		t.Errorf("PeakExecutionMemoryBytes = %d <= per-statement limit %d; did not prove aggregate enforcement",
			usage.PeakExecutionMemoryBytes, statementLimitBytes)
	}
	if peak > ceiling {
		t.Errorf("peak /memory/classes/heap/objects:bytes = %d (%d MiB above baseline), exceeded ceiling %d (baseline %d + aggregate limit %d + allowance %d)",
			peak, (peak-baseline)>>20, ceiling, baseline, aggregateLimitBytes, heapAllowanceBytes)
	}
	if usage.PeakExecutionMemoryBytes > aggregateLimitBytes {
		t.Errorf("PeakExecutionMemoryBytes = %d, exceeded aggregate limit %d", usage.PeakExecutionMemoryBytes, aggregateLimitBytes)
	}
	if usage.ExecutionMemoryBytes != 0 {
		t.Errorf("post-run ExecutionMemoryBytes = %d, want 0", usage.ExecutionMemoryBytes)
	}
}

func TestIssue662ChainedJoinMiddlePayloadNoDoubleCharge(t *testing.T) {
	executor := relationalSelectExecutor(t)
	seedSQL(t, executor,
		"CREATE TABLE cj1 (id INT PRIMARY KEY)",
		"CREATE TABLE cj2 (id INT PRIMARY KEY, pad VARCHAR(70000))",
		"CREATE TABLE cj3 (id INT PRIMARY KEY)",
		fmt.Sprintf("INSERT INTO cj1 VALUES (1)"),
		fmt.Sprintf("INSERT INTO cj2 VALUES (1, '%s')", strings.Repeat("m", 64<<10)),
		"INSERT INTO cj3 VALUES (1)",
	)

	runCount := func(query string, limit int64) (string, ResourceUsage, int64, error) {
		cfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          limit,
			AggregateExecutionMemoryLimitBytes: limit,
		}}
		mgr := newResourceManager(cfg)
		resources := newStatementResources(mgr, cfg, nil)
		executor.session.resources = resources
		res, err := executeStatement(executor, query)
		if res != nil {
			res.close()
		}
		beforeClose := mgr.usage().ExecutionMemoryBytes
		closeStatementResources(resources)
		executor.session.resources = nil
		if err != nil {
			return "", mgr.usage(), beforeClose, err
		}
		return res.rows[0][0], mgr.usage(), beforeClose, nil
	}

	query := "SELECT COUNT(*) FROM cj1 CROSS JOIN cj2 CROSS JOIN cj3"
	got, usage, beforeClose, err := runCount(query, 160<<10)
	if err != nil || got != "1" {
		t.Fatalf("3-way 64KiB middle payload under 160KiB = (%q, %v), want (\"1\", nil)", got, err)
	}
	if usage.PeakExecutionMemoryBytes >= 160<<10 {
		t.Fatalf("3-way peak = %d, want < %d", usage.PeakExecutionMemoryBytes, 160<<10)
	}
	if beforeClose != 0 || usage.ExecutionMemoryBytes != 0 {
		t.Fatalf("3-way leaked bytes: beforeClose=%d afterClose=%d", beforeClose, usage.ExecutionMemoryBytes)
	}

	_, failUsage, failBeforeClose, err := runCount(query, 100<<10)
	if !isFailureCode(err, 1114) {
		t.Fatalf("3-way 64KiB middle payload under 100KiB err = %v, want 1114", err)
	}
	if failBeforeClose != 0 || failUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("3-way failure leaked bytes: beforeClose=%d afterClose=%d", failBeforeClose, failUsage.ExecutionMemoryBytes)
	}

	seedSQL(t, executor, "INSERT INTO cj3 VALUES (2)")
	got, usage, beforeClose, err = runCount(query, 160<<10)
	if err != nil || got != "2" {
		t.Fatalf("3-way 2-row cj3 under 160KiB = (%q, %v), want (\"2\", nil)", got, err)
	}
	if usage.PeakExecutionMemoryBytes >= 160<<10 || beforeClose != 0 || usage.ExecutionMemoryBytes != 0 {
		t.Fatalf("3-way 2-row cj3 usage = %#v beforeClose=%d", usage, beforeClose)
	}

	got, usage, beforeClose, err = runCount("SELECT COUNT(*) FROM cj1 CROSS JOIN cj2 CROSS JOIN cj3 WHERE cj3.id = 2", 160<<10)
	if err != nil || got != "1" || beforeClose != 0 || usage.ExecutionMemoryBytes != 0 {
		t.Fatalf("3-way filtered row 2 = (%q, %v, usage=%#v, beforeClose=%d)", got, err, usage, beforeClose)
	}

	got, usage, beforeClose, err = runCount("SELECT COUNT(*) FROM cj1 CROSS JOIN cj2 CROSS JOIN cj3 WHERE cj3.id = 99", 160<<10)
	if err != nil || got != "0" || beforeClose != 0 || usage.ExecutionMemoryBytes != 0 {
		t.Fatalf("3-way all filtered = (%q, %v, usage=%#v, beforeClose=%d)", got, err, usage, beforeClose)
	}
}

func TestIssue662FinalCandidateAndCorrelatedSubqueryOverlap(t *testing.T) {
	executor := relationalSelectExecutor(t)
	payload48 := strings.Repeat("c", 48<<10)
	payload32 := strings.Repeat("s", 32<<10)
	seedSQL(t, executor,
		"CREATE TABLE ol (id INT PRIMARY KEY, k INT)",
		"CREATE TABLE oright (id INT PRIMARY KEY, k INT, pad VARCHAR(60000))",
		"CREATE TABLE sub (id INT PRIMARY KEY, k INT, pad VARCHAR(40000))",
		"INSERT INTO ol VALUES (1, 1), (2, 2), (3, 3), (4, 4)",
		fmt.Sprintf("INSERT INTO oright VALUES (1, 1, '%s'), (2, 2, '%s'), (3, 3, '%s'), (4, 4, '%s')", payload48, payload48, payload48, payload48),
		fmt.Sprintf("INSERT INTO sub VALUES (1, 1, '%s'), (2, 2, '%s'), (3, 3, '%s'), (4, 4, '%s')", payload32, payload32, payload32, payload32),
	)

	runQuery := func(query string, limit int64) ([][]string, ResourceUsage, int64, error) {
		cfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          limit,
			AggregateExecutionMemoryLimitBytes: limit,
		}}
		mgr := newResourceManager(cfg)
		resources := newStatementResources(mgr, cfg, nil)
		executor.session.resources = resources
		res, err := executeStatement(executor, query)
		var rows [][]string
		if err == nil {
			rows = res.rows
		}
		if res != nil {
			res.close()
		}
		beforeClose := mgr.usage().ExecutionMemoryBytes
		closeStatementResources(resources)
		executor.session.resources = nil
		return rows, mgr.usage(), beforeClose, err
	}

	whereQuery := "SELECT ol.id FROM ol JOIN oright ON ol.k = oright.k WHERE ol.id = 1 AND (SELECT COUNT(*) FROM sub WHERE sub.k = ol.k) = 2"
	_, failUsage, failBefore, err := runQuery(whereQuery, 110<<10)
	if !isFailureCode(err, 1114) {
		t.Fatalf("live final join candidate + correlated WHERE subquery under 110KiB err = %v, want 1114", err)
	}
	if failBefore != 0 || failUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("correlated WHERE failure leaked bytes: before=%d after=%d", failBefore, failUsage.ExecutionMemoryBytes)
	}

	rows, okUsage, okBefore, err := runQuery(whereQuery, 160<<10)
	if err != nil || len(rows) != 0 {
		t.Fatalf("live final join candidate + correlated WHERE subquery under 160KiB = (%#v, %v), want empty rows", rows, err)
	}
	if okUsage.PeakExecutionMemoryBytes <= 110<<10 {
		t.Fatalf("correlated WHERE peak %d <= 110KiB; final candidate or subquery buffer was dropped early", okUsage.PeakExecutionMemoryBytes)
	}
	if okBefore != 0 || okUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("correlated WHERE success leaked bytes: before=%d after=%d", okBefore, okUsage.ExecutionMemoryBytes)
	}

	selectQuery := "SELECT DISTINCT ol.id, (SELECT COUNT(*) FROM sub WHERE sub.k = ol.k) FROM ol JOIN oright ON ol.k = oright.k ORDER BY ol.id"
	_, singleUsage, singleBefore, err := runQuery(selectQuery, 390<<10)
	if !isFailureCode(err, 1114) {
		t.Fatalf("outer buffer + correlated SELECT subquery under 390KiB err = %v, want 1114", err)
	}
	if singleBefore != 0 || singleUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("correlated SELECT failure leaked bytes: before=%d after=%d", singleBefore, singleUsage.ExecutionMemoryBytes)
	}

	rows, multiUsage, multiBefore, err := runQuery(selectQuery, 520<<10)
	wantRows := [][]string{{"1", "1"}, {"2", "1"}, {"3", "1"}, {"4", "1"}}
	if err != nil || !reflect.DeepEqual(rows, wantRows) {
		t.Fatalf("outer buffer + 4 correlated SELECT subqueries under 520KiB = (%#v, %v)", rows, err)
	}
	if multiUsage.PeakExecutionMemoryBytes <= 390<<10 || multiUsage.PeakExecutionMemoryBytes > 520<<10 {
		t.Fatalf("correlated SELECT peak = %d, want in (390KiB, 520KiB] proving inner release between rows", multiUsage.PeakExecutionMemoryBytes)
	}
	if multiBefore != 0 || multiUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("correlated SELECT success leaked bytes: before=%d after=%d", multiBefore, multiUsage.ExecutionMemoryBytes)
	}
}

func TestIssue662BuildRightHashBucketsExactCapacity513Duplicates(t *testing.T) {
	executor := relationalSelectExecutor(t)
	seedSQL(t, executor,
		"CREATE TABLE hl513 (id INT PRIMARY KEY, k INT)",
		"CREATE TABLE hr513 (id INT PRIMARY KEY, k INT)",
		"INSERT INTO hl513 VALUES (1, 7)",
	)
	vals := make([]string, 513)
	for i := range vals {
		vals[i] = fmt.Sprintf("(%d, 7)", i+1)
	}
	seedSQL(t, executor, "INSERT INTO hr513 VALUES "+strings.Join(vals, ","))

	plan, err := parseRelationalSelect(&relationExecutor{session: executor.session}, "SELECT hl513.id, hr513.id FROM hl513 JOIN hr513 ON hl513.k = hr513.k")
	if err != nil {
		t.Fatalf("parseRelationalSelectPlan: %v", err)
	}
	cfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          1 << 20,
		AggregateExecutionMemoryLimitBytes: 1 << 20,
	}}
	mgr := newResourceManager(cfg)
	resources := newStatementResources(mgr, cfg, nil)
	buckets, reserved, err := buildRightHashBuckets(plan.source.joins[0], len(plan.source.tables[0].columns), resources)
	if err != nil {
		t.Fatalf("buildRightHashBuckets: %v", err)
	}
	wantKey := "num:7"
	wantExact := 513 + len(wantKey) + hashBucketEntryOverhead + cap(buckets[wantKey])*hashBucketIndexBytes
	if reserved != wantExact {
		t.Fatalf("buildRightHashBuckets 513 duplicates reserved = %d, want exact %d (cap=%d)", reserved, wantExact, cap(buckets[wantKey]))
	}
	if got := mgr.usage().ExecutionMemoryBytes; got != int64(wantExact) {
		t.Fatalf("buildRightHashBuckets live memory = %d, want %d", got, wantExact)
	}
	releaseStatementMemory(resources, int64(reserved))
	closeStatementResources(resources)
	if got := mgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("buildRightHashBuckets leaked %d bytes", got)
	}
}

func TestIssue662MutationCoverageBoundaries(t *testing.T) {
	executor := relationalSelectExecutor(t)
	seedSQL(t, executor,
		"CREATE TABLE mc (id INT PRIMARY KEY, v INT)",
		"INSERT INTO mc VALUES (1, 10), (2, 20), (3, 30), (4, 40)",
	)

	t.Run("locking_select_releases_on_close_and_conflict", func(t *testing.T) {
		cfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          64 << 10,
			AggregateExecutionMemoryLimitBytes: 64 << 10,
		}}
		mgr := newResourceManager(cfg)
		resources := newStatementResources(mgr, cfg, nil)
		executor.session.resources = resources
		res, err := executeStatement(executor, "SELECT id FROM mc FOR UPDATE")
		if err != nil || len(res.rows) != 4 {
			t.Fatalf("SELECT FOR UPDATE = (%#v, %v)", res, err)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got == 0 {
			t.Fatal("SELECT FOR UPDATE reserved 0 bytes before close")
		}
		res.close()
		if got := mgr.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("SELECT FOR UPDATE left %d bytes after close", got)
		}
		closeStatementResources(resources)
		executor.session.resources = nil

		holder := &textStatementExecutor{session: newTestSession(executor.session.server, testSessionOptions{database: executor.session.database, connectionID: 2})}
		if _, err := executeStatement(holder, "BEGIN"); err != nil {
			t.Fatalf("holder BEGIN: %v", err)
		}
		if _, err := executeStatement(holder, "SELECT id FROM mc WHERE id = 1 FOR UPDATE"); err != nil {
			t.Fatalf("holder lock: %v", err)
		}
		defer executeStatement(holder, "ROLLBACK")

		conflictRes := newStatementResources(mgr, cfg, nil)
		executor.session.resources = conflictRes
		_, err = executeStatement(executor, "SELECT id FROM mc FOR UPDATE NOWAIT")
		beforeClose := mgr.usage().ExecutionMemoryBytes
		closeStatementResources(conflictRes)
		executor.session.resources = nil
		if !isFailureCode(err, 3572) {
			t.Fatalf("FOR UPDATE NOWAIT err = %v, want 3572", err)
		}
		if beforeClose != 0 {
			t.Fatalf("FOR UPDATE NOWAIT conflict leaked %d bytes before close", beforeClose)
		}
	})

	t.Run("aggregate_and_materialized_error_paths_and_explain_where", func(t *testing.T) {
		cfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          64 << 10,
			AggregateExecutionMemoryLimitBytes: 64 << 10,
		}}
		mgr := newResourceManager(cfg)
		for _, tc := range []struct {
			name  string
			query string
		}{
			{"aggregate_projection_error", "SELECT COUNT(*), (SELECT id FROM mc) FROM mc"},
			{"aggregate_where_error", "SELECT COUNT(*) FROM mc WHERE (SELECT id FROM mc) = 1"},
			{"distinct_where_error", "SELECT DISTINCT id FROM mc WHERE (SELECT id FROM mc) = 1"},
		} {
			resources := newStatementResources(mgr, cfg, nil)
			executor.session.resources = resources
			_, err := executeStatement(executor, tc.query)
			beforeClose := mgr.usage().ExecutionMemoryBytes
			closeStatementResources(resources)
			executor.session.resources = nil
			if !isFailureCode(err, 1242) {
				t.Fatalf("%s err = %v, want 1242", tc.name, err)
			}
			if beforeClose != 0 {
				t.Fatalf("%s leaked %d bytes before close", tc.name, beforeClose)
			}
		}

		res, err := executeStatement(executor, "EXPLAIN ANALYZE FORMAT=JSON SELECT COUNT(*) FROM mc WHERE v > 10")
		if err != nil {
			t.Fatalf("explain analyze aggregate where: %v", err)
		}
		if !strings.Contains(res.rows[0][0], `"filtered_rows":1`) {
			t.Fatalf("explain analyze aggregate where missing filtered_rows=1: %s", res.rows[0][0])
		}
	})

	t.Run("append_right_hash_bucket_error_boundaries", func(t *testing.T) {
		longKey := strings.Repeat("h", 128)
		tinyCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          10,
			AggregateExecutionMemoryLimitBytes: 10,
		}}
		tinyMgr := newResourceManager(tinyCfg)
		tinyRes := newStatementResources(tinyMgr, tinyCfg, nil)
		buckets := make(map[string][]int)
		if n, err := appendRightHashBucket(buckets, longKey, 0, tinyRes); !isFailureCode(err, 1114) || n != 0 {
			t.Fatalf("entryBytes failure = (%d, %v), want (0, 1114)", n, err)
		}
		if got := tinyMgr.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("entryBytes failure leaked %d bytes", got)
		}
		closeStatementResources(tinyRes)

		exactOne := int64(len(longKey) + hashBucketEntryOverhead + hashBucketIndexBytes)
		growCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          exactOne,
			AggregateExecutionMemoryLimitBytes: exactOne,
		}}
		growMgr := newResourceManager(growCfg)
		growRes := newStatementResources(growMgr, growCfg, nil)
		buckets2 := make(map[string][]int)
		if n, err := appendRightHashBucket(buckets2, longKey, 0, growRes); err != nil || int64(n) != exactOne {
			t.Fatalf("first insert = (%d, %v), want (%d, nil)", n, err, exactOne)
		}
		if n, err := appendRightHashBucket(buckets2, longKey, 1, growRes); !isFailureCode(err, 1114) || n != 0 {
			t.Fatalf("second insert grow failure = (%d, %v), want (0, 1114)", n, err)
		}
		if got := growMgr.usage().ExecutionMemoryBytes; got != exactOne {
			t.Fatalf("existing bucket grow failure corrupted reservation: got %d, want %d", got, exactOne)
		}
		closeStatementResources(growRes)
	})

	t.Run("pending_join_handoff_and_spiller_cancel_boundaries", func(t *testing.T) {
		cancel := make(chan struct{})
		close(cancel)
		cancelCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          1024,
			AggregateExecutionMemoryLimitBytes: 1024,
		}}
		cancelMgr := newResourceManager(cancelCfg)
		cancelRes := newStatementResources(cancelMgr, cancelCfg, cancel)
		spillerCalls := 0
		cancelRes.setSpiller(func() error {
			spillerCalls++
			return nil
		})
		if err := reserveStatementMemory(cancelRes, 100); !isFailureCode(err, 1317) {
			t.Fatalf("cancelled reserveStatementMemory with spiller err = %v, want 1317", err)
		}
		if spillerCalls != 0 {
			t.Fatalf("cancelled reserveStatementMemory called spiller %d times, want 0", spillerCalls)
		}
		if _, ok, err := tryAcquireRetainedResult(cancelRes, relationalResultRow{}); ok || !isFailureCode(err, 1317) {
			t.Fatalf("cancelled tryAcquireRetainedResult = (%v, %v), want (false, 1317)", ok, err)
		}
		if err := cancelRes.acquireString(freshString("cancelled")); !isFailureCode(err, 1317) {
			t.Fatalf("cancelled acquireString err = %v, want 1317", err)
		}
		if spillerCalls != 0 {
			t.Fatalf("cancelled acquireString called spiller %d times, want 0", spillerCalls)
		}
		closeStatementResources(cancelRes)

		cfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          2048,
			AggregateExecutionMemoryLimitBytes: 2048,
		}}
		mgr := newResourceManager(cfg)
		res := newStatementResources(mgr, cfg, nil)

		kOuter := freshString("outer-lock-key")
		kInner := freshString("inner-lock-key")
		vOuter := freshString("ov")
		vInner := freshString("iv")
		vTrail := freshString("tv")
		outer := relationRow{values: []string{vOuter}, lockKeys: []string{"", kOuter}}
		inner := relationRow{values: []string{vInner}, lockKeys: []string{kOuter, kInner}}
		trailingEmpty := relationRow{values: []string{vTrail}, lockKeys: []string{kOuter, ""}}

		relTrail, err := reserveTransientRow(res, trailingEmpty)
		if err != nil {
			t.Fatalf("reserveTransientRow trailingEmpty: %v", err)
		}
		if got := mgr.usage().ExecutionMemoryBytes; got != int64(relationRowHeaderMemory(trailingEmpty)) {
			t.Fatalf("trailingEmpty reserved = %d, want %d", got, relationRowHeaderMemory(trailingEmpty))
		}
		relTrail()
		if got := mgr.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("trailingEmpty unclaimed release left %d bytes", got)
		}

		relOuter, err := reserveTransientRow(res, outer)
		if err != nil {
			t.Fatalf("reserveTransientRow outer: %v", err)
		}
		relInner, err := reserveTransientRow(res, inner)
		if err != nil {
			t.Fatalf("reserveTransientRow inner: %v", err)
		}
		relInner()
		if got := mgr.usage().ExecutionMemoryBytes; got != int64(joinedRowMemory(outer)) {
			t.Fatalf("after inner unclaimed release = %d, want %d", got, joinedRowMemory(outer))
		}

		sameValsDiffLocks := relationRow{values: outer.values, lockKeys: []string{"", freshString("other")}}
		diffValsSameLocks := relationRow{values: []string{freshString("other")}, lockKeys: outer.lockKeys}
		if got, _ := pendingRowPreview(res, sameValsDiffLocks); got != 0 {
			t.Fatalf("mismatched lockPtr claimed %d, want 0", got)
		}
		if got, _ := pendingRowPreview(res, diffValsSameLocks); got != 0 {
			t.Fatalf("mismatched valuesPtr claimed %d, want 0", got)
		}

		owned, err := acquireRetainedRow(res, outer)
		if err != nil {
			t.Fatalf("acquireRetainedRow restored outer: %v", err)
		}
		relOuter()
		wantLive := int64(relationRowHeaderMemory(outer) + len(vOuter) + len(kOuter))
		if got := mgr.usage().ExecutionMemoryBytes; got != wantLive {
			t.Fatalf("after restored outer claim = %d, want %d", got, wantLive)
		}
		releaseStatementMemory(res, owned)
		releaseRetainedRow(res, outer)
		if got := mgr.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("after outer retained release = %d, want 0", got)
		}
		closeStatementResources(res)

		relStale, err := reserveTransientRow(res, outer)
		if err != nil {
			t.Fatalf("reserveTransientRow before close: %v", err)
		}
		closeStatementResources(res)
		if got, _ := pendingRowPreview(res, outer); got != 0 {
			t.Fatalf("stale pendingRowPreview after close = %d, want 0", got)
		}
		relStale()

		outerResult := relationalResultRow{source: outer, values: []string{freshString("res-val")}}
		exactTryLimit := int64(resultRowHeaderMemory(outerResult) + len(vOuter) + len(kOuter) + len("res-val"))
		tryCfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          exactTryLimit,
			AggregateExecutionMemoryLimitBytes: exactTryLimit,
		}}
		tryMgr := newResourceManager(tryCfg)
		tryRes := newStatementResources(tryMgr, tryCfg, nil)
		relTry, err := reserveTransientRow(tryRes, outer)
		if err != nil {
			t.Fatalf("reserveTransientRow for tryAcquireRetainedResult: %v", err)
		}
		resOwned, ok, err := tryAcquireRetainedResult(tryRes, outerResult)
		if err != nil || !ok {
			t.Fatalf("tryAcquireRetainedResult exact limit = (%d, %v, %v), want ok", resOwned, ok, err)
		}
		relTry()
		if got := tryMgr.usage().ExecutionMemoryBytes; got != exactTryLimit {
			t.Fatalf("tryAcquireRetainedResult live memory = %d, want %d", got, exactTryLimit)
		}
		releaseStatementMemory(tryRes, resOwned)
		releaseResultStrings(tryRes, outerResult)
		if got := tryMgr.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("tryAcquireRetainedResult release leaked %d bytes", got)
		}
		closeStatementResources(tryRes)
	})
}

func TestIssue662SpillFlushPreservesLiveParentIntermediateLockKey(t *testing.T) {
	executor := relationalSelectExecutor(t)
	seedSQL(t, executor,
		"CREATE TABLE sp1 (id INT PRIMARY KEY)",
		"CREATE TABLE sp2 (id INT PRIMARY KEY, pad VARCHAR(70000))",
		"CREATE TABLE sp3 (id INT PRIMARY KEY, pad1 VARCHAR(70000), pad2 VARCHAR(70000))",
		"INSERT INTO sp1 VALUES (1)",
		fmt.Sprintf("INSERT INTO sp2 VALUES (1, '%s')", strings.Repeat("m", 64<<10)),
		fmt.Sprintf("INSERT INTO sp3 VALUES (1, 'a', 'b'), (2, '%s', '%s')", strings.Repeat("x", 64<<10), strings.Repeat("y", 64<<10)),
	)

	runQuery := func(limit int64) ([][]string, ResourceUsage, int64, error) {
		cfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:           limit,
			AggregateExecutionMemoryLimitBytes:  limit,
			TemporaryStorageLimitBytes:          4 << 20,
			AggregateTemporaryStorageLimitBytes: 4 << 20,
		}}
		mgr := newResourceManager(cfg)
		resources := newStatementResources(mgr, cfg, nil)
		executor.session.resources = resources
		executor.streamRows = true
		res, err := executeStatement(executor, "SELECT sp1.id, sp3.id FROM sp1 CROSS JOIN sp2 CROSS JOIN sp3 ORDER BY sp3.id DESC")
		var rows [][]string
		if err == nil && res != nil {
			if res.stream != nil {
				err = res.stream(func(values []string, _ []bool) error {
					rows = append(rows, append([]string(nil), values...))
					return nil
				})
			} else {
				rows = res.rows
			}
			res.close()
		}
		beforeClose := mgr.usage().ExecutionMemoryBytes
		closeStatementResources(resources)
		executor.session.resources = nil
		executor.streamRows = false
		return rows, mgr.usage(), beforeClose, err
	}

	_, failUsage, failBefore, err := runQuery(160 << 10)
	if !isFailureCode(err, 1114) {
		t.Fatalf("3-way spill flush under 160KiB err = %v, want 1114 (middle 64KiB key must stay reserved across flush)", err)
	}
	if failUsage.SpillCount == 0 {
		t.Fatalf("3-way spill flush under 160KiB SpillCount = 0, want >= 1 proving child run flushed mid-join")
	}
	if failBefore != 0 || failUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("3-way spill flush failure leaked bytes: before=%d after=%d", failBefore, failUsage.ExecutionMemoryBytes)
	}

	rows, okUsage, okBefore, err := runQuery(560 << 10)
	want := [][]string{{"1", "2"}, {"1", "1"}}
	if err != nil || !reflect.DeepEqual(rows, want) {
		t.Fatalf("3-way spill flush under 560KiB = (%#v, %v), want %#v", rows, err, want)
	}
	if okBefore != 0 || okUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("3-way spill flush success leaked bytes: before=%d after=%d", okBefore, okUsage.ExecutionMemoryBytes)
	}
}

func TestIssue662OverlappingBuffersDoNotDoubleChargeSharedCatalogStrings(t *testing.T) {
	executor := relationalSelectExecutor(t)
	seedSQL(t, executor,
		"CREATE TABLE sh (id INT PRIMARY KEY, grp INT, pad VARCHAR(70000))",
		fmt.Sprintf("INSERT INTO sh VALUES (1, 1, '%s'), (2, 1, 'x')", strings.Repeat("s", 64<<10)),
	)

	runQuery := func(query string, limit int64) ([][]string, ResourceUsage, int64, error) {
		cfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          limit,
			AggregateExecutionMemoryLimitBytes: limit,
		}}
		mgr := newResourceManager(cfg)
		resources := newStatementResources(mgr, cfg, nil)
		executor.session.resources = resources
		res, err := executeStatement(executor, query)
		var rows [][]string
		if err == nil && res != nil {
			res, err = materializeQueryResult(res)
			if err == nil && res != nil {
				rows = res.rows
			}
		}
		if res != nil {
			res.close()
		}
		beforeClose := mgr.usage().ExecutionMemoryBytes
		closeStatementResources(resources)
		executor.session.resources = nil
		return rows, mgr.usage(), beforeClose, err
	}

	subquery := "SELECT DISTINCT o.id, (SELECT COUNT(*) FROM sh i WHERE i.id = 1 AND o.id = 2) FROM sh o ORDER BY o.id"
	rows, usage, beforeClose, err := runQuery(subquery, 215<<10)
	want := [][]string{{"1", "0"}, {"2", "1"}}
	if err != nil || !reflect.DeepEqual(rows, want) {
		t.Fatalf("overlapping outer + correlated subquery under 215KiB = (%#v, %v), want %#v", rows, err, want)
	}
	if usage.PeakExecutionMemoryBytes < 185<<10 || usage.PeakExecutionMemoryBytes > 215<<10 {
		t.Fatalf("overlapping shared catalog peak = %d, want in [185KiB, 215KiB]", usage.PeakExecutionMemoryBytes)
	}
	if beforeClose != 0 || usage.ExecutionMemoryBytes != 0 {
		t.Fatalf("overlapping shared catalog leaked bytes: before=%d after=%d", beforeClose, usage.ExecutionMemoryBytes)
	}

	cteQuery := "WITH cte AS (SELECT id, pad FROM sh) SELECT DISTINCT a.id, (SELECT COUNT(*) FROM cte b WHERE b.id = 1 AND a.id = 2) FROM cte a ORDER BY a.id"
	cteRows, cteUsage, _, err := runQuery(cteQuery, 215<<10)
	if err != nil || !reflect.DeepEqual(cteRows, want) {
		t.Fatalf("overlapping CTE query under 215KiB = (%#v, %v), want %#v", cteRows, err, want)
	}
	if cteUsage.PeakExecutionMemoryBytes > 215<<10 || cteUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("overlapping CTE query usage = %#v", cteUsage)
	}

	dupRows, dupUsage, dupBefore, err := runQuery("SELECT DISTINCT grp FROM sh", 200<<10)
	if err != nil || !reflect.DeepEqual(dupRows, [][]string{{"1"}}) {
		t.Fatalf("SELECT DISTINCT with duplicates = (%#v, %v)", dupRows, err)
	}
	if dupBefore != 0 || dupUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("SELECT DISTINCT with duplicates leaked bytes: before=%d after=%d", dupBefore, dupUsage.ExecutionMemoryBytes)
	}

	seedSQL(t, executor,
		"CREATE TABLE sh_swap (id INT PRIMARY KEY, grp INT)",
		"INSERT INTO sh_swap VALUES (1, 1), (2, 1), (3, 2)",
		"CREATE TABLE sh_outer (id INT PRIMARY KEY, tag VARCHAR(16))",
		"INSERT INTO sh_outer VALUES (1,'a'),(2,'b'),(3,'c'),(4,'d'),(5,'e'),(6,'f'),(7,'g'),(8,'h'),(9,'i'),(10,'j'),(11,'k'),(12,'l')",
	)
	swapRows, swapUsage, swapBefore, err := runQuery("SELECT DISTINCT grp FROM sh_swap ORDER BY grp", 4096)
	if err != nil || !reflect.DeepEqual(swapRows, [][]string{{"1"}, {"2"}}) {
		t.Fatalf("SELECT DISTINCT [1,1,2] swap = (%#v, %v)", swapRows, err)
	}
	if swapBefore != 0 || swapUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("SELECT DISTINCT [1,1,2] leaked bytes: before=%d after=%d", swapBefore, swapUsage.ExecutionMemoryBytes)
	}

	inUnionQuery := "SELECT o.id FROM sh_outer o WHERE o.id IN (SELECT s.id FROM sh s WHERE s.id = o.id UNION SELECT s2.id FROM sh s2 WHERE s2.id = 1) ORDER BY o.id"
	inRows, inUsage, inBefore, err := runQuery(inUnionQuery, 200<<10)
	if err != nil || !reflect.DeepEqual(inRows, [][]string{{"1"}, {"2"}}) {
		t.Fatalf("correlated IN UNION query under 200KiB = (%#v, %v)", inRows, err)
	}
	if inBefore != 0 || inUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("correlated IN UNION leaked bytes: before=%d after=%d", inBefore, inUsage.ExecutionMemoryBytes)
	}

	inUnionWideQuery := "SELECT o.id FROM sh_outer o WHERE o.tag IN (SELECT CONCAT(s.pad, o.tag) FROM sh s WHERE s.id = 1 UNION SELECT o.tag FROM sh s2 WHERE s2.id = 2) ORDER BY o.id"
	inWideRows, inWideUsage, inWideBefore, err := runQuery(inUnionWideQuery, 200<<10)
	if err != nil || len(inWideRows) != 12 {
		t.Fatalf("correlated IN UNION wide query under 200KiB = (%d rows, %v)", len(inWideRows), err)
	}
	if inWideBefore != 0 || inWideUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("correlated IN UNION wide leaked bytes: before=%d after=%d", inWideBefore, inWideUsage.ExecutionMemoryBytes)
	}

	scalarUnionQuery := "SELECT o.id, (SELECT CONCAT(s.pad, o.tag) FROM sh s WHERE s.id = 1 UNION SELECT CONCAT(s2.pad, o.tag) FROM sh s2 WHERE s2.id = 2 LIMIT 1) FROM sh_outer o ORDER BY o.id"
	scalarRows, scalarUsage, scalarBefore, err := runQuery(scalarUnionQuery, 250<<10)
	if err != nil || len(scalarRows) != 12 {
		t.Fatalf("correlated scalar UNION query under 250KiB = (%d rows, %v)", len(scalarRows), err)
	}
	if scalarBefore != 0 || scalarUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("correlated scalar UNION leaked bytes: before=%d after=%d", scalarBefore, scalarUsage.ExecutionMemoryBytes)
	}

	cteUnionQuery := "WITH u AS (SELECT id, pad FROM sh WHERE id = 1 UNION ALL SELECT id, pad FROM sh WHERE id = 2) SELECT id FROM u ORDER BY id"
	cteURows, cteUUsage, cteUBefore, err := runQuery(cteUnionQuery, 215<<10)
	if err != nil || !reflect.DeepEqual(cteURows, [][]string{{"1"}, {"2"}}) {
		t.Fatalf("CTE UNION query under 215KiB = (%#v, %v)", cteURows, err)
	}
	if cteUBefore != 0 || cteUUsage.PeakExecutionMemoryBytes > 215<<10 || cteUUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("CTE UNION query usage: before=%d usage=%#v", cteUBefore, cteUUsage)
	}
}

func TestIssue662SetOperationsNestedCachesAndDerivedTableCleanup(t *testing.T) {
	executor := relationalSelectExecutor(t)
	seedSQL(t, executor,
		"CREATE TABLE sh (id INT PRIMARY KEY, pad VARCHAR(70000))",
		fmt.Sprintf("INSERT INTO sh VALUES (1, '%s'), (2, 'x')", strings.Repeat("s", 64<<10)),
		"CREATE TABLE sh_outer (id INT PRIMARY KEY, tag VARCHAR(16))",
		"INSERT INTO sh_outer VALUES (1,'a'),(2,'b'),(3,'c'),(4,'d'),(5,'e'),(6,'f'),(7,'g'),(8,'h'),(9,'i'),(10,'j'),(11,'k'),(12,'l')",
		"CREATE TABLE ts_items (id INT PRIMARY KEY, created_at TIMESTAMP)",
		"INSERT INTO ts_items VALUES (1, '2026-01-15 10:00:00'), (2, '2026-01-15 11:00:00')",
		"CREATE TABLE sh_ltrim (id INT PRIMARY KEY, pad VARCHAR(70000))",
		fmt.Sprintf("INSERT INTO sh_ltrim VALUES (1, ' %s')", strings.Repeat("l", 64<<10)),
	)

	runQuery := func(query string, limit int64, stream bool) ([][]string, ResourceUsage, int64, error) {
		prevStream := executor.streamRows
		executor.streamRows = stream
		defer func() { executor.streamRows = prevStream }()
		cfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          limit,
			AggregateExecutionMemoryLimitBytes: limit,
		}}
		mgr := newResourceManager(cfg)
		resources := newStatementResources(mgr, cfg, nil)
		executor.session.resources = resources
		res, err := executeStatement(executor, query)
		var rows [][]string
		if err == nil && res != nil {
			res, err = materializeQueryResult(res)
			if err == nil && res != nil {
				rows = res.rows
			}
		}
		if res != nil {
			res.close()
		}
		beforeClose := mgr.usage().ExecutionMemoryBytes
		closeStatementResources(resources)
		executor.session.resources = nil
		return rows, mgr.usage(), beforeClose, err
	}

	intersectQuery := "SELECT o.id FROM sh_outer o WHERE CONCAT(o.tag, '') IN (SELECT CONCAT(s.pad, o.tag) FROM sh s WHERE s.id <= 1 INTERSECT SELECT CONCAT(s2.pad, o.tag) FROM sh s2 WHERE s2.id <= 1) ORDER BY o.id"
	interRows, interUsage, interBefore, err := runQuery(intersectQuery, 384<<10, false)
	if err != nil || len(interRows) != 0 {
		t.Fatalf("correlated IN INTERSECT under 384KiB = (%#v, %v)", interRows, err)
	}
	if interBefore != 0 || interUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("correlated IN INTERSECT leaked bytes: before=%d after=%d", interBefore, interUsage.ExecutionMemoryBytes)
	}

	_, errUsage, errBefore, err := runQuery("SELECT pad FROM sh WHERE id <= 1 INTERSECT SELECT pad FROM sh WHERE id <= 1 INTERSECT SELECT id FROM sh WHERE id <= 1", 384<<10, false)
	var metaFailure sqlFailure
	if !errors.As(err, &metaFailure) || metaFailure.code != 1292 || metaFailure.state != "22007" {
		t.Fatalf("chained INTERSECT metadata mismatch error = %v, want 1292/22007", err)
	}
	if errBefore != 0 || errUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("chained INTERSECT metadata error leaked bytes: before=%d after=%d", errBefore, errUsage.ExecutionMemoryBytes)
	}

	cachedPKInQuery := "SELECT o.id FROM sh_outer o CROSS JOIN sh j WHERE CONCAT(o.tag, '') IN (SELECT CONCAT(s.pad, 'k') FROM sh s WHERE s.id = 1)"
	_, cpkUsage, cpkBefore, err := runQuery(cachedPKInQuery, 96<<10, false)
	if !isFailureCode(err, 1114) {
		t.Fatalf("cached PK IN + wide join under 96KiB = %v, want 1114", err)
	}
	if cpkBefore != 0 || cpkUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("cached PK IN leaked bytes: before=%d after=%d", cpkBefore, cpkUsage.ExecutionMemoryBytes)
	}

	orderedSubqueryAlone := "SELECT CONCAT(s.pad, 'k') FROM sh s WHERE s.id <= 1 ORDER BY s.id"
	outerJoinAlone := "SELECT o.id FROM sh_outer o CROSS JOIN sh j1 CROSS JOIN sh_ltrim j2 CROSS JOIN sh j3 WHERE j1.id = 1 AND j3.id = 1 AND o.id = 1 AND o.tag = 'never'"
	_, aloneProbe, _, err := runQuery(orderedSubqueryAlone, 1<<20, false)
	if err != nil {
		t.Fatalf("probe ordered subquery: %v", err)
	}
	_, ojProbe, _, err := runQuery(outerJoinAlone, 1<<20, false)
	if err != nil {
		t.Fatalf("probe outer join: %v", err)
	}
	tightOrderedLimit := max(aloneProbe.PeakExecutionMemoryBytes, ojProbe.PeakExecutionMemoryBytes) + (16 << 10)
	aloneRows, aloneUsage, aloneBefore, err := runQuery(orderedSubqueryAlone, tightOrderedLimit, false)
	if err != nil || len(aloneRows) != 1 {
		t.Fatalf("ordered subquery alone under %d = (%d rows, %v)", tightOrderedLimit, len(aloneRows), err)
	}
	if aloneBefore != 0 || aloneUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("ordered subquery alone leaked bytes: before=%d after=%d", aloneBefore, aloneUsage.ExecutionMemoryBytes)
	}
	ojRows, ojUsage, ojBefore, err := runQuery(outerJoinAlone, tightOrderedLimit, false)
	if err != nil || len(ojRows) != 0 {
		t.Fatalf("outer join alone under %d = (%d rows, %v)", tightOrderedLimit, len(ojRows), err)
	}
	if ojBefore != 0 || ojUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("outer join alone leaked bytes: before=%d after=%d", ojBefore, ojUsage.ExecutionMemoryBytes)
	}
	cachedOrderedInQuery := "SELECT o.id FROM sh_outer o CROSS JOIN sh j1 CROSS JOIN sh_ltrim j2 CROSS JOIN sh j3 WHERE j1.id = 1 AND j3.id = 1 AND o.id = 1 AND CONCAT(o.tag, '') IN (SELECT CONCAT(s.pad, 'k') FROM sh s WHERE s.id <= 1 ORDER BY s.id)"
	_, coUsage, coBefore, err := runQuery(cachedOrderedInQuery, tightOrderedLimit, false)
	if !isFailureCode(err, 1114) {
		t.Fatalf("cached ordered IN + wide join under %d = %v, want 1114", tightOrderedLimit, err)
	}
	if coBefore != 0 || coUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("cached ordered IN leaked bytes: before=%d after=%d", coBefore, coUsage.ExecutionMemoryBytes)
	}

	streamedSetLimitQuery := "SELECT CONCAT(s.pad, o.tag) AS p FROM sh_outer o CROSS JOIN sh s UNION ALL SELECT tag FROM sh_outer LIMIT 1"
	_, slUsage, slBefore, err := runQuery(streamedSetLimitQuery, 200<<10, true)
	if !isFailureCode(err, 1114) {
		t.Fatalf("streamed set input under 200KiB = %v, want 1114", err)
	}
	if slBefore != 0 || slUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("streamed set input error leaked bytes: before=%d after=%d", slBefore, slUsage.ExecutionMemoryBytes)
	}

	limitedSetRes, err := executeStatement(executor, "SELECT id FROM sh_outer UNION ALL SELECT id FROM sh_outer LIMIT 1")
	if err != nil {
		t.Fatalf("limited UNION ALL: %v", err)
	}
	if len(limitedSetRes.rows) != 1 || cap(limitedSetRes.rows) != 1 || cap(limitedSetRes.nulls) != 1 {
		limitedSetRes.close()
		t.Fatalf("limited UNION ALL retained backing capacity: len=%d cap(rows)=%d cap(nulls)=%d", len(limitedSetRes.rows), cap(limitedSetRes.rows), cap(limitedSetRes.nulls))
	}
	limitedSetRes.close()

	var gbValues []string
	for id := 1; id <= 500; id++ {
		gbValues = append(gbValues, fmt.Sprintf("(%d, %d)", id, id%50))
	}
	seedSQL(t, executor,
		"CREATE TABLE gb_hdr (id INT PRIMARY KEY, grp INT)",
		"INSERT INTO gb_hdr VALUES "+strings.Join(gbValues, ","),
	)
	_, noGroupUsage, _, err := runQuery("SELECT COUNT(*) FROM gb_hdr", 2<<20, false)
	if err != nil {
		t.Fatalf("baseline aggregate gb_hdr: %v", err)
	}
	gbRows, gbUsage, gbBefore, err := runQuery("SELECT grp, COUNT(*) FROM gb_hdr GROUP BY grp", 2<<20, false)
	if err != nil || len(gbRows) != 50 {
		t.Fatalf("GROUP BY gb_hdr = (%d rows, %v)", len(gbRows), err)
	}
	minExpectedGroupOverhead := int64(500 * 48)
	if gbUsage.PeakExecutionMemoryBytes-noGroupUsage.PeakExecutionMemoryBytes < minExpectedGroupOverhead {
		t.Fatalf("GROUP BY peak=%d vs ungrouped aggregate peak=%d did not account for grouped relationRow headers (delta=%d < %d)",
			gbUsage.PeakExecutionMemoryBytes, noGroupUsage.PeakExecutionMemoryBytes,
			gbUsage.PeakExecutionMemoryBytes-noGroupUsage.PeakExecutionMemoryBytes, minExpectedGroupOverhead)
	}
	if gbBefore != 0 || gbUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("GROUP BY leaked bytes: before=%d after=%d", gbBefore, gbUsage.ExecutionMemoryBytes)
	}
	_, gbTightUsage, gbTightBefore, err := runQuery("SELECT grp, COUNT(*) FROM gb_hdr GROUP BY grp", noGroupUsage.PeakExecutionMemoryBytes+1000, false)
	if !isFailureCode(err, 1114) {
		t.Fatalf("GROUP BY under tight ungrouped peak+1000 error = %v, want 1114", err)
	}
	if gbTightBefore != 0 || gbTightUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("failed GROUP BY leaked bytes: before=%d after=%d", gbTightBefore, gbTightUsage.ExecutionMemoryBytes)
	}

	seedSQL(t, executor, "SET time_zone = '+02:00'")
	tsQuery := "SELECT o.id FROM sh_outer o WHERE '2026-01-15 10:00:00' IN (SELECT t.created_at FROM ts_items t WHERE t.id = 1 UNION SELECT t2.created_at FROM ts_items t2 WHERE t2.id = o.id) ORDER BY o.id"
	tsRows, tsUsage, tsBefore, err := runQuery(tsQuery, 4096, false)
	if err != nil || len(tsRows) != 12 {
		t.Fatalf("correlated TIMESTAMP UNION under +02:00 = (%d rows, %v)", len(tsRows), err)
	}
	if tsBefore != 0 || tsUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("correlated TIMESTAMP UNION leaked bytes: before=%d after=%d", tsBefore, tsUsage.ExecutionMemoryBytes)
	}

	nestedInQuery := "SELECT o.id FROM sh_outer o WHERE o.id IN (SELECT i.id FROM sh_outer i WHERE i.id = o.id AND i.id IN (SELECT id FROM sh)) ORDER BY o.id"
	nestedRows, nestedUsage, nestedBefore, err := runQuery(nestedInQuery, 150<<10, false)
	if err != nil || !reflect.DeepEqual(nestedRows, [][]string{{"1"}, {"2"}}) {
		t.Fatalf("nested cached IN query = (%#v, %v)", nestedRows, err)
	}
	if nestedBefore != 0 || nestedUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("nested cached IN leaked bytes: before=%d after=%d", nestedBefore, nestedUsage.ExecutionMemoryBytes)
	}

	nestedWideInQuery := "SELECT o.id FROM sh_outer o WHERE o.id IN (SELECT i.id FROM sh_outer i WHERE i.id = o.id AND CONCAT(i.tag, '') IN (SELECT CONCAT(s.pad, 'k') FROM sh s WHERE s.id = 1)) ORDER BY o.id"
	_, nwUsage, nwBefore, err := runQuery(nestedWideInQuery, 200<<10, false)
	if err != nil {
		t.Fatalf("nested wide cached IN query under 200KiB = %v", err)
	}
	if nwBefore != 0 || nwUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("nested wide cached IN leaked bytes: before=%d after=%d", nwBefore, nwUsage.ExecutionMemoryBytes)
	}

	nestedCTEQuery := "WITH outer_c AS (SELECT id, pad FROM sh) SELECT o.id FROM sh_outer o WHERE EXISTS (WITH inner_c AS (SELECT id, CONCAT(pad, 'x') AS p FROM outer_c WHERE id = 1) SELECT 1 FROM inner_c WHERE inner_c.id = o.id OR o.id > 0) ORDER BY o.id"
	ncRows, ncUsage, ncBefore, err := runQuery(nestedCTEQuery, 250<<10, false)
	if err != nil || len(ncRows) != 12 {
		t.Fatalf("nested local CTE + shared outer CTE under 250KiB = (%d rows, %v)", len(ncRows), err)
	}
	if ncBefore != 0 || ncUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("nested local CTE leaked bytes: before=%d after=%d", ncBefore, ncUsage.ExecutionMemoryBytes)
	}

	derivedQuery := "SELECT d.p FROM (SELECT CONCAT(pad, 'd') AS p FROM sh WHERE id = 1) d"
	_, dFailUsage, dFailBefore, err := runQuery(derivedQuery, 50<<10, false)
	if !isFailureCode(err, 1114) {
		t.Fatalf("derived table under 50KiB error = %v, want 1114", err)
	}
	if dFailBefore != 0 || dFailUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("failed derived table leaked bytes: before=%d after=%d", dFailBefore, dFailUsage.ExecutionMemoryBytes)
	}
	dRows, dUsage, dBefore, err := runQuery(derivedQuery, 200<<10, false)
	if err != nil || len(dRows) != 1 {
		t.Fatalf("derived table under 200KiB = (%d rows, %v)", len(dRows), err)
	}
	if dUsage.PeakExecutionMemoryBytes < 64<<10 {
		t.Fatalf("derived table peak = %d, want >= 64KiB", dUsage.PeakExecutionMemoryBytes)
	}
	if dBefore != 0 || dUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("derived table leaked bytes: before=%d after=%d", dBefore, dUsage.ExecutionMemoryBytes)
	}

	streamCTEQuery := "WITH u AS (SELECT id, pad FROM sh WHERE id = 1 UNION ALL SELECT id, pad FROM sh WHERE id = 2) SELECT id, pad FROM u"
	sRows, sUsage, sBefore, err := runQuery(streamCTEQuery, 150<<10, true)
	if err != nil || len(sRows) != 2 {
		t.Fatalf("streamed CTE UNION under 150KiB = (%d rows, %v)", len(sRows), err)
	}
	if sUsage.PeakExecutionMemoryBytes > 150<<10 || sBefore != 0 || sUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("streamed CTE UNION usage: before=%d usage=%#v", sBefore, sUsage)
	}

	windowQuery := "SELECT CONCAT(s.pad, o.tag), ROW_NUMBER() OVER (ORDER BY o.id) FROM sh s CROSS JOIN sh_outer o WHERE s.id = 1"
	_, winUsage, winBefore, err := runQuery(windowQuery, 200<<10, false)
	if !isFailureCode(err, 1114) {
		t.Fatalf("window projection 12x64KiB under 200KiB = %v, want 1114", err)
	}
	if winBefore != 0 || winUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("failed window projection leaked bytes: before=%d after=%d", winBefore, winUsage.ExecutionMemoryBytes)
	}

	dedupRes, err := executeStatement(executor, "SELECT id FROM sh_outer UNION SELECT id FROM sh_outer")
	if err != nil {
		t.Fatalf("UNION deduplication: %v", err)
	}
	if len(dedupRes.rows) != 12 {
		dedupRes.close()
		t.Fatalf("UNION deduplication len = %d, want 12", len(dedupRes.rows))
	}
	for index, slot := range dedupRes.rows[len(dedupRes.rows):cap(dedupRes.rows)] {
		if slot != nil {
			dedupRes.close()
			t.Fatalf("UNION deduplication retained non-nil row in tail slot %d", index)
		}
	}
	for index, slot := range dedupRes.nulls[len(dedupRes.nulls):cap(dedupRes.nulls)] {
		if slot != nil {
			dedupRes.close()
			t.Fatalf("UNION deduplication retained non-nil nulls in tail slot %d", index)
		}
	}
	dedupRes.close()

	ltrimRows, ltrimUsage, ltrimBefore, err := runQuery("SELECT pad, LTRIM(pad) FROM sh_ltrim", 250<<10, false)
	if err != nil || len(ltrimRows) != 1 || len(ltrimRows[0][1]) != 64<<10 {
		t.Fatalf("LTRIM detached substring under 250KiB = (%d rows, %v)", len(ltrimRows), err)
	}
	if ltrimBefore != 0 || ltrimUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("LTRIM query leaked bytes: before=%d after=%d", ltrimBefore, ltrimUsage.ExecutionMemoryBytes)
	}
	largeTrimInput := freshString(" " + strings.Repeat("l", 64<<10))
	largeTrimVal, err := ltrimValue(stringValue(largeTrimInput))
	if err != nil || len(largeTrimVal.s) != 64<<10 {
		t.Fatalf("ltrimValue(large) = (%d, %v)", len(largeTrimVal.s), err)
	}
	largeOrigStart := uintptr(unsafe.Pointer(unsafe.StringData(largeTrimInput)))
	largeOrigEnd := largeOrigStart + uintptr(len(largeTrimInput))
	largeDetStart := uintptr(unsafe.Pointer(unsafe.StringData(largeTrimVal.s)))
	if largeDetStart >= largeOrigStart && largeDetStart < largeOrigEnd {
		t.Fatalf("strict large LTRIM substring still points inside original backing buffer")
	}

	narrowRows, narrowUsage, narrowBefore, err := runQuery("SELECT id, grp FROM gb_hdr UNION ALL SELECT id, grp FROM gb_hdr", 2<<20, true)
	if err != nil || len(narrowRows) != 1000 {
		t.Fatalf("narrow streamed UNION ALL = (%d rows, %v)", len(narrowRows), err)
	}
	minNarrowHeaderBytes := int64(1000 * (48 + 4*16))
	if narrowUsage.PeakExecutionMemoryBytes < minNarrowHeaderBytes {
		t.Fatalf("narrow streamed UNION ALL peak = %d, want >= %d (two header arrays + outer slices)", narrowUsage.PeakExecutionMemoryBytes, minNarrowHeaderBytes)
	}
	if narrowBefore != 0 || narrowUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("narrow streamed UNION ALL leaked bytes: before=%d after=%d", narrowBefore, narrowUsage.ExecutionMemoryBytes)
	}

	spillPayload := strings.Repeat("p", 64<<10)
	spillCfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:           1 << 20,
		AggregateExecutionMemoryLimitBytes:  1 << 20,
		TemporaryStorageLimitBytes:          2 << 20,
		AggregateTemporaryStorageLimitBytes: 2 << 20,
	}}
	spillMgr := newResourceManager(spillCfg)
	resSpill := newStatementResources(spillMgr, spillCfg, nil)
	executor.session.resources = resSpill
	plan, err := parseRelationalSelect(&relationExecutor{session: executor.session}, "SELECT id, pad FROM sh ORDER BY pad DESC")
	if err != nil {
		t.Fatalf("parse spill plan: %v", err)
	}
	sorter := relationalSpillSorter{
		plan: plan,
		rows: []relationalResultRow{{
			values: []string{"1", spillPayload},
			nulls:  []bool{false, false},
		}},
		delivery: relationalSpillDelivery{plan: plan},
	}
	if err := sorter.writeRun(sorter.rows); err != nil {
		t.Fatalf("write spill run: %v", err)
	}
	defer sorter.close()
	reader, err := newRelationalSpillReader(resSpill, sorter.runs[0])
	if err != nil {
		t.Fatalf("open spill reader: %v", err)
	}
	defer func() { _ = reader.close() }()
	afterDecode := spillMgr.usage().ExecutionMemoryBytes
	var delivered [][]string
	if err := sorter.delivery.yield(reader.row, func(row []string, _ []bool) error {
		delivered = append(delivered, append([]string(nil), row...))
		return nil
	}, true); err != nil {
		t.Fatalf("deliver spilled row: %v", err)
	}
	if delta := spillMgr.usage().PeakExecutionMemoryBytes - afterDecode; delta > 4096 {
		t.Fatalf("spill delivery double-charged decoded payload: afterDecode=%d peak=%d delta=%d",
			afterDecode, spillMgr.usage().PeakExecutionMemoryBytes, delta)
	}
	if err := reader.advance(); err != nil {
		t.Fatalf("advance spill reader to EOF: %v", err)
	}
	if reader.present || len(reader.row.values) != 0 || reader.memory != 0 || spillMgr.usage().ExecutionMemoryBytes != 0 {
		t.Fatalf("spill reader retained row or bytes at EOF: present=%v vals=%d mem=%d live=%d",
			reader.present, len(reader.row.values), reader.memory, spillMgr.usage().ExecutionMemoryBytes)
	}
	if len(delivered) != 1 || len(delivered[0][1]) != 64<<10 {
		t.Fatalf("delivered spill rows = %d", len(delivered))
	}
	closeStatementResources(resSpill)
	executor.session.resources = nil

	groupedWinQuery := "SELECT CONCAT(s.pad, o.tag), ROW_NUMBER() OVER (ORDER BY o.id) FROM sh s CROSS JOIN sh_outer o WHERE s.id = 1 GROUP BY s.id, o.id"
	_, gwUsage, gwBefore, err := runQuery(groupedWinQuery, 200<<10, false)
	if !isFailureCode(err, 1114) {
		t.Fatalf("grouped window projection 12x64KiB under 200KiB = %v, want 1114", err)
	}
	if gwBefore != 0 || gwUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("failed grouped window projection leaked bytes: before=%d after=%d", gwBefore, gwUsage.ExecutionMemoryBytes)
	}

	lagPoisonQuery := "SELECT LAG(SUBSTRING(CONCAT(s.pad, o.tag), 1, 65537 + ((9223372036854775807 + (o.id - 10)) - 9223372036854775807))) OVER (ORDER BY o.id) FROM sh s CROSS JOIN sh_outer o WHERE s.id = 1"
	_, _, _, poisonErr := runQuery(lagPoisonQuery, 2<<20, false)
	if !isFailureCode(poisonErr, 1690) {
		t.Fatalf("LAG poison query under 2MiB = %v, want 1690 (BIGINT overflow at row 11)", poisonErr)
	}
	_, lagUsage, lagBefore, err := runQuery(lagPoisonQuery, 200<<10, false)
	if !isFailureCode(err, 1114) {
		t.Fatalf("LAG computed window under 200KiB = %v, want 1114 before poison row 11", err)
	}
	if lagBefore != 0 || lagUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("failed LAG window leaked bytes: before=%d after=%d", lagBefore, lagUsage.ExecutionMemoryBytes)
	}

	groupedOrderQuery := "SELECT o.id, COUNT(*) FROM sh s CROSS JOIN sh_outer o WHERE s.id = 1 GROUP BY s.id, o.id ORDER BY CONCAT(s.pad, o.tag)"
	_, goUsage, goBefore, err := runQuery(groupedOrderQuery, 200<<10, false)
	if !isFailureCode(err, 1114) {
		t.Fatalf("grouped ORDER BY 12x64KiB under 200KiB = %v, want 1114", err)
	}
	if goBefore != 0 || goUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("failed grouped ORDER BY leaked bytes: before=%d after=%d", goBefore, goUsage.ExecutionMemoryBytes)
	}

	exceptQuery := "SELECT id, grp FROM gb_hdr EXCEPT SELECT id, grp FROM gb_hdr"
	_, exceptProbe, _, err := runQuery(exceptQuery, 2<<20, true)
	if err != nil {
		t.Fatalf("probe EXCEPT baseline: %v", err)
	}
	tightUnionLimit := exceptProbe.PeakExecutionMemoryBytes + (8 << 10)
	if exRows, _, exBefore, err := runQuery(exceptQuery, tightUnionLimit, true); err != nil || len(exRows) != 0 || exBefore != 0 {
		t.Fatalf("EXCEPT baseline under %d = (%d rows, before=%d, err=%v)", tightUnionLimit, len(exRows), exBefore, err)
	}
	largeUnionLimitQuery := "SELECT id, grp FROM gb_hdr UNION ALL SELECT id, grp FROM gb_hdr LIMIT 1"
	_, lulUsage, lulBefore, err := runQuery(largeUnionLimitQuery, tightUnionLimit, true)
	if !isFailureCode(err, 1114) {
		t.Fatalf("UNION ALL LIMIT 1 intermediate reduction under %d = %v, want 1114", tightUnionLimit, err)
	}
	if lulBefore != 0 || lulUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("failed UNION ALL LIMIT 1 leaked bytes: before=%d after=%d", lulBefore, lulUsage.ExecutionMemoryBytes)
	}

	seedSQL(t, executor,
		"CREATE TABLE sh_spaces (id INT PRIMARY KEY, pad VARCHAR(70000))",
		fmt.Sprintf("INSERT INTO sh_spaces VALUES (1, '%s')", strings.Repeat(" ", 64<<10)),
	)
	ltrimSpaceQuery := "SELECT LTRIM(CONCAT(s.pad, o.tag)), ROW_NUMBER() OVER (ORDER BY o.id) FROM sh_spaces s CROSS JOIN sh_outer o WHERE s.id = 1"
	lsRows, lsUsage, lsBefore, err := runQuery(ltrimSpaceQuery, 350<<10, false)
	if err != nil || len(lsRows) != 12 || lsRows[0][0] != "a" {
		t.Fatalf("LTRIM 64KiB spaces window query = (%d rows, %v)", len(lsRows), err)
	}
	if lsBefore != 0 || lsUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("LTRIM 64KiB spaces leaked bytes: before=%d after=%d", lsBefore, lsUsage.ExecutionMemoryBytes)
	}
	spaceInput := freshString(strings.Repeat(" ", 64<<10) + "a")
	detachedVal, err := ltrimValue(stringValue(spaceInput))
	if err != nil || detachedVal.s != "a" {
		t.Fatalf("ltrimValue(64KiB spaces + a) = (%q, %v)", detachedVal.s, err)
	}
	origStart := uintptr(unsafe.Pointer(unsafe.StringData(spaceInput)))
	origEnd := origStart + uintptr(len(spaceInput))
	detStart := uintptr(unsafe.Pointer(unsafe.StringData(detachedVal.s)))
	if detStart >= origStart && detStart < origEnd {
		t.Fatalf("small LTRIM substring still points inside 64KiB backing buffer")
	}

	allSpaces := freshString(strings.Repeat(" ", 64<<10))
	emptyTrimVal, err := rtrimValue(stringValue(allSpaces))
	if err != nil || emptyTrimVal.s != "" || unsafe.StringData(emptyTrimVal.s) == unsafe.StringData(allSpaces) {
		t.Fatalf("rtrimValue(64KiB spaces) retained backing pointer: val=%q", emptyTrimVal.s)
	}

	windowOrderSortQuery := "SELECT o.id, ROW_NUMBER() OVER (ORDER BY CONCAT(s.pad, o.tag)) FROM sh s CROSS JOIN sh_outer o WHERE s.id = 1"
	_, wosUsage, wosBefore, err := runQuery(windowOrderSortQuery, 200<<10, false)
	if !isFailureCode(err, 1114) {
		t.Fatalf("window sortWindowPartition computed ORDER BY under 200KiB = %v, want 1114", err)
	}
	if wosBefore != 0 || wosUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("failed window sort leaked bytes: before=%d after=%d", wosBefore, wosUsage.ExecutionMemoryBytes)
	}

	seedSQL(t, executor,
		"CREATE TABLE empty_wide (c1 INT PRIMARY KEY, c2 INT, c3 INT, c4 INT, c5 INT, c6 INT, c7 INT, c8 INT, c9 INT, c10 INT, c11 INT, c12 INT, c13 INT, c14 INT, c15 INT, c16 INT, c17 INT, c18 INT, c19 INT, c20 INT)",
	)
	emptyAggRows, emptyAggUsage, emptyAggBefore, err := runQuery("SELECT COUNT(*) FROM sh_outer WHERE id < 0", 4096, false)
	if err != nil || !reflect.DeepEqual(emptyAggRows, [][]string{{"0"}}) {
		t.Fatalf("empty global aggregate = (%#v, %v)", emptyAggRows, err)
	}
	emptyWideRows, emptyWideUsage, emptyWideBefore, err := runQuery("SELECT COUNT(*) FROM empty_wide", 4096, false)
	if err != nil || !reflect.DeepEqual(emptyWideRows, [][]string{{"0"}}) {
		t.Fatalf("empty wide global aggregate = (%#v, %v)", emptyWideRows, err)
	}
	minExtraColsDelta := int64(18 * relationStringHeaderBytes)
	if emptyWideUsage.PeakExecutionMemoryBytes-emptyAggUsage.PeakExecutionMemoryBytes < minExtraColsDelta {
		t.Fatalf("empty aggregate wide peak=%d vs narrow peak=%d missing sampleRelationRow columns (delta=%d < %d)",
			emptyWideUsage.PeakExecutionMemoryBytes, emptyAggUsage.PeakExecutionMemoryBytes,
			emptyWideUsage.PeakExecutionMemoryBytes-emptyAggUsage.PeakExecutionMemoryBytes, minExtraColsDelta)
	}
	if emptyAggBefore != 0 || emptyAggUsage.ExecutionMemoryBytes != 0 || emptyWideBefore != 0 || emptyWideUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("empty global aggregate leaked bytes: narrow=(%d,%d) wide=(%d,%d)",
			emptyAggBefore, emptyAggUsage.ExecutionMemoryBytes, emptyWideBefore, emptyWideUsage.ExecutionMemoryBytes)
	}

	windowPartKeyQuery := "SELECT o.id, ROW_NUMBER() OVER (PARTITION BY CONCAT(s.pad, o.tag)) FROM sh s CROSS JOIN sh_outer o WHERE s.id = 1"
	_, wpkUsage, wpkBefore, err := runQuery(windowPartKeyQuery, 200<<10, false)
	if !isFailureCode(err, 1114) {
		t.Fatalf("window PARTITION BY 12x64KiB keys under 200KiB = %v, want 1114", err)
	}
	if wpkBefore != 0 || wpkUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("failed window PARTITION BY leaked bytes: before=%d after=%d", wpkBefore, wpkUsage.ExecutionMemoryBytes)
	}

	windowAggInputQuery := "SELECT o.id, COUNT(CONCAT(s.pad, o.tag)) OVER (PARTITION BY o.id) FROM sh s CROSS JOIN sh_outer o WHERE s.id = 1"
	waiRows, waiUsage, waiBefore, err := runQuery(windowAggInputQuery, 250<<10, false)
	if err != nil || len(waiRows) != 12 {
		t.Fatalf("window aggregate per-partition input release under 250KiB = (%d rows, %v)", len(waiRows), err)
	}
	if waiBefore != 0 || waiUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("window aggregate inputs leaked bytes: before=%d after=%d", waiBefore, waiUsage.ExecutionMemoryBytes)
	}

	composedWinQuery := "SELECT o.id, LENGTH(FIRST_VALUE(CONCAT(s.pad, o.tag)) OVER (PARTITION BY o.id)), LENGTH(FIRST_VALUE(CONCAT(s.pad, o.tag)) OVER (PARTITION BY o.id)) FROM sh s CROSS JOIN sh_outer o WHERE s.id = 1 AND o.id <= 4"
	cwRows, cwUsage, cwBefore, err := runQuery(composedWinQuery, 500<<10, false)
	if err != nil || len(cwRows) != 4 {
		t.Fatalf("composed window intermediate release under 500KiB = (%d rows, %v)", len(cwRows), err)
	}
	if cwBefore != 0 || cwUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("composed window leaked bytes: before=%d after=%d", cwBefore, cwUsage.ExecutionMemoryBytes)
	}

	rangeRows, rangeUsage, rangeBefore, err := runQuery("SELECT id, SUM(grp) OVER (ORDER BY id RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM gb_hdr", 2<<20, false)
	if err != nil || len(rangeRows) != 500 {
		t.Fatalf("window numeric RANGE frame = (%d rows, %v)", len(rangeRows), err)
	}
	peerRows, peerUsage, peerBefore, err := runQuery("SELECT id, SUM(grp) OVER (ORDER BY id RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM gb_hdr", 2<<20, false)
	if err != nil || len(peerRows) != 500 {
		t.Fatalf("window peer RANGE frame = (%d rows, %v)", len(peerRows), err)
	}
	if rangeBefore != 0 || peerBefore != 0 || rangeUsage.ExecutionMemoryBytes != 0 || peerUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("window RANGE frames leaked bytes: range=(%d,%d) peer=(%d,%d)",
			rangeBefore, rangeUsage.ExecutionMemoryBytes, peerBefore, peerUsage.ExecutionMemoryBytes)
	}
	frameRows := make([]relationalResultRow, 500)
	framePart := make([]int, 500)
	for i := range 500 {
		frameRows[i] = relationalResultRow{
			source:      relationRow{values: []string{fmt.Sprintf("%d", i+1), fmt.Sprintf("%d", i%50)}},
			projections: []exprValue{intValue(int64(i + 1)), intValue(int64(i % 50))},
		}
		framePart[i] = i
	}
	measureRangeSQL := func(query string) int64 {
		p, err := parseRelationalSelect(&relationExecutor{session: executor.session}, query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		cfg := Config{ResourceLimits: ResourceLimits{ExecutionMemoryLimitBytes: 2 << 20, AggregateExecutionMemoryLimitBytes: 2 << 20}}
		mgr := newResourceManager(cfg)
		res := newStatementResources(mgr, cfg, nil)
		tr := &windowMemoryTracker{resources: res}
		_, rel, err := p.windowFrameRanges(frameRows, framePart, p.projection[1].window.spec, tr)
		if err != nil {
			t.Fatalf("windowFrameRanges(%q): %v", query, err)
		}
		rel()
		tr.release()
		if got := mgr.usage().ExecutionMemoryBytes; got != 0 {
			t.Fatalf("windowFrameRanges leaked %d bytes", got)
		}
		peak := mgr.usage().PeakExecutionMemoryBytes
		closeStatementResources(res)
		return peak
	}
	rowsFramePeak := measureRangeSQL("SELECT id, SUM(grp) OVER (ORDER BY id ROWS BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM gb_hdr")
	peerFramePeak := measureRangeSQL("SELECT id, SUM(grp) OVER (ORDER BY id RANGE BETWEEN UNBOUNDED PRECEDING AND CURRENT ROW) FROM gb_hdr")
	numFramePeak := measureRangeSQL("SELECT id, SUM(grp) OVER (ORDER BY id RANGE BETWEEN 1 PRECEDING AND 1 FOLLOWING) FROM gb_hdr")
	minPeerBytes := int64(2 * 500 * unsafe.Sizeof(0))
	if peerFramePeak-rowsFramePeak < minPeerBytes {
		t.Fatalf("peer RANGE peak=%d vs ROWS peak=%d missed peer arrays (delta=%d < %d)", peerFramePeak, rowsFramePeak, peerFramePeak-rowsFramePeak, minPeerBytes)
	}
	minNumBytes := minPeerBytes + int64(500*exprValueBytes)
	if numFramePeak-rowsFramePeak < minNumBytes {
		t.Fatalf("numeric RANGE peak=%d vs ROWS peak=%d missed orderValues+peer arrays (delta=%d < %d)", numFramePeak, rowsFramePeak, numFramePeak-rowsFramePeak, minNumBytes)
	}

	seedSQL(t, executor,
		"CREATE TABLE set_dates (id INT PRIMARY KEY, d DATE)",
		"INSERT INTO set_dates VALUES (1, '2026-01-15'), (2, '2026-01-15')",
		"CREATE TABLE set_times (id INT PRIMARY KEY, dt DATETIME)",
	)
	exceptDateRows, exceptDateUsage, exceptDateBefore, err := runQuery("SELECT d FROM set_dates EXCEPT SELECT dt FROM set_times", 64<<10, false)
	if err != nil || !reflect.DeepEqual(exceptDateRows, [][]string{{"2026-01-15 00:00:00"}}) {
		t.Fatalf("mixed DATE/DATETIME EXCEPT DISTINCT = (%#v, %v), want 1 row", exceptDateRows, err)
	}
	if exceptDateBefore != 0 || exceptDateUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("mixed DATE/DATETIME EXCEPT leaked bytes: before=%d after=%d", exceptDateBefore, exceptDateUsage.ExecutionMemoryBytes)
	}

	unionWideQuery := "SELECT o.id, s.pad FROM sh s CROSS JOIN sh_outer o WHERE s.id = 1 UNION SELECT o.id, s.pad FROM sh s CROSS JOIN sh_outer o WHERE s.id = 1"
	uwRows, uwUsage, uwBefore, err := runQuery(unionWideQuery, 300<<10, true)
	if err != nil || len(uwRows) != 12 {
		t.Fatalf("wide UNION without key copies under 300KiB = (%d rows, %v)", len(uwRows), err)
	}
	if uwBefore != 0 || uwUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("wide UNION leaked bytes: before=%d after=%d", uwBefore, uwUsage.ExecutionMemoryBytes)
	}
	unionDistinctRows, unionDistinctUsage, unionDistinctBefore, err := runQuery("SELECT id, grp FROM gb_hdr UNION SELECT id, grp FROM gb_hdr WHERE id < 0", 2<<20, true)
	if err != nil || len(unionDistinctRows) != 500 {
		t.Fatalf("UNION index reservation baseline = (%d rows, %v)", len(unionDistinctRows), err)
	}
	unionAllRows, unionAllUsage, unionAllBefore, err := runQuery("SELECT id, grp FROM gb_hdr UNION ALL SELECT id, grp FROM gb_hdr WHERE id < 0", 2<<20, true)
	if err != nil || len(unionAllRows) != 500 {
		t.Fatalf("UNION ALL baseline = (%d rows, %v)", len(unionAllRows), err)
	}
	minSetIndexBytes := int64(500) * int64(unsafe.Sizeof(setRowBucketEntry{}))
	if unionDistinctUsage.PeakExecutionMemoryBytes-unionAllUsage.PeakExecutionMemoryBytes < minSetIndexBytes {
		t.Fatalf("UNION peak=%d vs UNION ALL peak=%d missed setRowIndex reservation (delta=%d < %d)",
			unionDistinctUsage.PeakExecutionMemoryBytes, unionAllUsage.PeakExecutionMemoryBytes,
			unionDistinctUsage.PeakExecutionMemoryBytes-unionAllUsage.PeakExecutionMemoryBytes, minSetIndexBytes)
	}
	if unionDistinctBefore != 0 || unionAllBefore != 0 || unionDistinctUsage.ExecutionMemoryBytes != 0 || unionAllUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("UNION index test leaked bytes")
	}

	groupKeyReleaseRows, groupKeyReleaseUsage, groupKeyReleaseBefore, err := runQuery("SELECT CONCAT(pad, 'x'), COUNT(*) FROM sh WHERE id = 1 GROUP BY id, pad", 224<<10, false)
	if err != nil || len(groupKeyReleaseRows) != 1 || groupKeyReleaseRows[0][1] != "1" {
		t.Fatalf("GROUP BY key release before projection under 224KiB = (%d rows, %v)", len(groupKeyReleaseRows), err)
	}
	if groupKeyReleaseBefore != 0 || groupKeyReleaseUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("GROUP BY key release leaked bytes: before=%d after=%d", groupKeyReleaseBefore, groupKeyReleaseUsage.ExecutionMemoryBytes)
	}
	_, groupKeyTightUsage, groupKeyTightBefore, err := runQuery("SELECT COUNT(*) FROM sh WHERE id = 1 GROUP BY id, pad", 160<<10, false)
	if !isFailureCode(err, 1114) {
		t.Fatalf("GROUP BY live key under 160KiB error = %v, want 1114", err)
	}
	if groupKeyTightBefore != 0 || groupKeyTightUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("GROUP BY live key failure leaked bytes: before=%d after=%d", groupKeyTightBefore, groupKeyTightUsage.ExecutionMemoryBytes)
	}

	seedSQL(t, executor,
		"CREATE TABLE set_l (v INT NULL)",
		"CREATE TABLE set_r (v INT NULL)",
		"INSERT INTO set_l VALUES (1), (1), (2), (NULL), (NULL)",
		"INSERT INTO set_r VALUES (1), (1), (NULL)",
	)
	intersectAllRows, _, intersectAllBefore, err := runQuery("SELECT v FROM set_l INTERSECT ALL SELECT v FROM set_r ORDER BY v", 1<<20, false)
	wantIntersectAll := [][]string{{"NULL"}, {"1"}, {"1"}}
	if err != nil || !reflect.DeepEqual(intersectAllRows, wantIntersectAll) || intersectAllBefore != 0 {
		t.Fatalf("INTERSECT ALL = (%#v, %v, leaked=%d), want %#v", intersectAllRows, err, intersectAllBefore, wantIntersectAll)
	}
	exceptAllRows, _, exceptAllBefore, err := runQuery("SELECT v FROM set_l EXCEPT ALL SELECT v FROM set_r ORDER BY v", 1<<20, false)
	wantExceptAll := [][]string{{"NULL"}, {"2"}}
	if err != nil || !reflect.DeepEqual(exceptAllRows, wantExceptAll) || exceptAllBefore != 0 {
		t.Fatalf("EXCEPT ALL = (%#v, %v, leaked=%d), want %#v", exceptAllRows, err, exceptAllBefore, wantExceptAll)
	}
	intersectDistinctRows, _, intersectDistinctBefore, err := runQuery("SELECT v FROM set_l INTERSECT SELECT v FROM set_r ORDER BY v", 1<<20, false)
	wantIntersectDistinct := [][]string{{"NULL"}, {"1"}}
	if err != nil || !reflect.DeepEqual(intersectDistinctRows, wantIntersectDistinct) || intersectDistinctBefore != 0 {
		t.Fatalf("INTERSECT DISTINCT = (%#v, %v, leaked=%d), want %#v", intersectDistinctRows, err, intersectDistinctBefore, wantIntersectDistinct)
	}
	exceptDistinctRows, _, exceptDistinctBefore, err := runQuery("SELECT v FROM set_l EXCEPT SELECT v FROM set_r ORDER BY v", 1<<20, false)
	wantExceptDistinct := [][]string{{"2"}}
	if err != nil || !reflect.DeepEqual(exceptDistinctRows, wantExceptDistinct) || exceptDistinctBefore != 0 {
		t.Fatalf("EXCEPT DISTINCT = (%#v, %v, leaked=%d), want %#v", exceptDistinctRows, err, exceptDistinctBefore, wantExceptDistinct)
	}
	if rowNullsAt([][]bool{{true}}, -1) != nil || rowNullsAt([][]bool{{true}}, 1) != nil || !rowNullsAt([][]bool{{true}}, 0)[0] {
		t.Fatalf("rowNullsAt bounds mismatch")
	}
	metaInt := []columnMetadata{{typ: mysqlTypeLong}}
	if setRowsEqual([]string{"1"}, nil, []string{"1", "2"}, nil, metaInt) {
		t.Fatalf("setRowsEqual matched different lengths")
	}
	if setRowsEqual([]string{""}, []bool{true}, []string{"1"}, []bool{false}, metaInt) {
		t.Fatalf("setRowsEqual matched null against non-null")
	}
	if !setRowsEqual([]string{""}, []bool{true}, []string{"x"}, []bool{true}, metaInt) {
		t.Fatalf("setRowsEqual failed to match two nulls")
	}
	if setRowsEqual([]string{"1"}, []bool{false}, []string{"2"}, []bool{false}, metaInt) {
		t.Fatalf("setRowsEqual matched distinct values")
	}

	bktCfg := Config{ResourceLimits: ResourceLimits{ExecutionMemoryLimitBytes: 1 << 20, AggregateExecutionMemoryLimitBytes: 1 << 20}}
	bktMgr := newResourceManager(bktCfg)
	bktRes := newStatementResources(bktMgr, bktCfg, nil)
	bktIdx := newSetRowIndex(bktRes, nil)
	if err := bktIdx.appendEntry(42, setRowBucketEntry{rowIndex: 0, count: 1}); err != nil {
		t.Fatalf("setRowIndex first entry: %v", err)
	}
	firstBktBytes := bktMgr.usage().ExecutionMemoryBytes
	if err := bktIdx.appendEntry(42, setRowBucketEntry{rowIndex: 1, count: 1}); err != nil {
		t.Fatalf("setRowIndex collision growth: %v", err)
	}
	if growth := bktMgr.usage().ExecutionMemoryBytes - firstBktBytes; growth < int64(unsafe.Sizeof(setRowBucketEntry{})) {
		t.Fatalf("setRowIndex bucket element growth = %d, want >= %d", growth, unsafe.Sizeof(setRowBucketEntry{}))
	}
	bktIdx.release()
	if got := bktMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("setRowIndex release left %d bytes", got)
	}
	closeStatementResources(bktRes)

	leftEmptyQuery := "SELECT l.id, r.id FROM sh_outer l LEFT JOIN gb_hdr r ON l.id = r.id AND l.id > r.id WHERE l.id < 0"
	rightEmptyQuery := "SELECT l.id, r.id FROM sh_outer l RIGHT JOIN gb_hdr r ON l.id = r.id AND l.id > r.id WHERE r.id < 0"
	_, leProbe, _, err := runQuery(leftEmptyQuery, 2<<20, true)
	if err != nil {
		t.Fatalf("probe streaming LEFT JOIN: %v", err)
	}
	_, reProbe, _, err := runQuery(rightEmptyQuery, 2<<20, true)
	if err != nil {
		t.Fatalf("probe streaming RIGHT JOIN: %v", err)
	}
	if reProbe.PeakExecutionMemoryBytes-leProbe.PeakExecutionMemoryBytes < 500 {
		t.Fatalf("nested-loop RIGHT JOIN peak=%d vs LEFT JOIN peak=%d did not isolate 500B bitmap (delta=%d)",
			reProbe.PeakExecutionMemoryBytes, leProbe.PeakExecutionMemoryBytes,
			reProbe.PeakExecutionMemoryBytes-leProbe.PeakExecutionMemoryBytes)
	}
	bitmapLimit := leProbe.PeakExecutionMemoryBytes + 200
	if _, _, leBefore, err := runQuery(leftEmptyQuery, bitmapLimit, true); err != nil || leBefore != 0 {
		t.Fatalf("LEFT JOIN without bitmap under %d = (before=%d, err=%v)", bitmapLimit, leBefore, err)
	}
	_, rjFailUsage, rjFailBefore, err := runQuery(rightEmptyQuery, bitmapLimit, true)
	if !isFailureCode(err, 1114) {
		t.Fatalf("nested-loop RIGHT JOIN bitmap under %d = %v, want 1114", bitmapLimit, err)
	}
	if rjFailBefore != 0 || rjFailUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("failed nested-loop RIGHT JOIN leaked bytes: before=%d after=%d", rjFailBefore, rjFailUsage.ExecutionMemoryBytes)
	}

	orderedUnionRows, orderedUnionUsage, orderedUnionBefore, err := runQuery("SELECT id, grp FROM gb_hdr UNION ALL SELECT id, grp FROM gb_hdr ORDER BY id DESC", 2<<20, false)
	if err != nil || len(orderedUnionRows) != 1000 || orderedUnionRows[0][0] != "500" || orderedUnionRows[999][0] != "1" {
		t.Fatalf("in-place ordered UNION ALL = (%d rows, %v)", len(orderedUnionRows), err)
	}
	if orderedUnionBefore != 0 || orderedUnionUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("ordered UNION ALL leaked bytes: before=%d after=%d", orderedUnionBefore, orderedUnionUsage.ExecutionMemoryBytes)
	}

	rbVal := freshString("rb")
	rbLock := freshString("rb-lock-key")
	rbRow := relationRow{values: []string{rbVal}, lockKeys: []string{rbLock}}
	rbResult := relationalResultRow{values: []string{rbVal}, nulls: []bool{false}, source: rbRow}
	if diff := resultRowHeaderMemory(rbResult) - projectedResultRowHeaderMemory(rbResult); diff != (cap(rbRow.values)+cap(rbRow.lockKeys))*relationStringHeaderBytes {
		t.Fatalf("projectedResultRowHeaderMemory diff = %d, want borrowed source arrays %d", diff, (cap(rbRow.values)+cap(rbRow.lockKeys))*relationStringHeaderBytes)
	}
	rbLimit := int64(relationRowHeaderMemory(rbRow)+len(rbLock)) + int64(resultRowHeaderMemory(rbResult)) + int64(len(rbVal))
	rbCfg := Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          rbLimit,
		AggregateExecutionMemoryLimitBytes: rbLimit,
	}}
	rbMgr := newResourceManager(rbCfg)
	rbRes := newStatementResources(rbMgr, rbCfg, nil)
	executor.session.resources = rbRes
	rbSorter := relationalSpillSorter{
		plan: &relationalSelectPlan{relationalSelectEnvironment: relationalSelectEnvironment{session: executor.session}},
		rows: make([]relationalResultRow, 2, 2),
	}
	rbPrevCap := cap(rbSorter.rows)
	rbPrevData := unsafe.SliceData(rbSorter.rows)
	rbRelease, err := reserveTransientRow(rbRes, rbRow)
	if err != nil {
		t.Fatalf("reserveTransientRow for rollback: %v", err)
	}
	beforeRollback := rbMgr.usage().ExecutionMemoryBytes
	buffered, err := tryBufferSpillRow(&rbSorter, rbResult)
	if err != nil || buffered {
		t.Fatalf("tryBufferSpillRow over spare limit = (%v, %v), want (false, nil)", buffered, err)
	}
	if len(rbSorter.rows) != 2 || cap(rbSorter.rows) != rbPrevCap || unsafe.SliceData(rbSorter.rows) != rbPrevData {
		t.Fatalf("spill spare rollback mutated s.rows backing array: len=%d cap=%d (want 2/%d)", len(rbSorter.rows), cap(rbSorter.rows), rbPrevCap)
	}
	if got := rbMgr.usage().ExecutionMemoryBytes; got != beforeRollback {
		t.Fatalf("spill spare rollback dropped live candidate reservation: got=%d want=%d", got, beforeRollback)
	}
	rbRelease()
	if got := rbMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("spill rollback candidate release left %d bytes", got)
	}
	closeStatementResources(rbRes)
	executor.session.resources = nil

	spanMgr := newResourceManager(Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          1 << 20,
		AggregateExecutionMemoryLimitBytes: 1 << 20,
	}})
	spanRes := newStatementResources(spanMgr, Config{ResourceLimits: ResourceLimits{
		ExecutionMemoryLimitBytes:          1 << 20,
		AggregateExecutionMemoryLimitBytes: 1 << 20,
	}}, nil)
	base200 := freshString(" " + strings.Repeat("x", 199))
	if err := spanRes.acquireString(base200); err != nil {
		t.Fatalf("acquire 200B: %v", err)
	}
	if err := spanRes.acquireString(strings.TrimLeft(base200, " ")); err != nil {
		t.Fatalf("acquire 199B LTRIM: %v", err)
	}
	if got := spanMgr.usage().ExecutionMemoryBytes; got != 200 {
		t.Fatalf("200B + 199B LTRIM charged %d, want 200", got)
	}
	spanRes.releaseString(strings.TrimLeft(base200, " "))
	spanRes.releaseString(base200)
	if got := spanMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("200B LTRIM release left %d bytes", got)
	}

	base400 := freshString(strings.Repeat("z", 400))
	for _, sub := range []string{base400[:300], base400[200:210], base400[200:400]} {
		if err := spanRes.acquireString(sub); err != nil {
			t.Fatalf("acquire overlap: %v", err)
		}
	}
	if got := spanMgr.usage().ExecutionMemoryBytes; got != 400 {
		t.Fatalf("overlapping 400B slices charged %d, want 400", got)
	}
	spanRes.releaseString(base400[200:210])
	spanRes.releaseString(base400[:300])
	spanRes.releaseString(base400[200:400])
	if got := spanMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("overlapping 400B release left %d bytes before cleanup", got)
	}

	if err := spanRes.acquireString(base400[200:210]); err != nil {
		t.Fatalf("acquire short first: %v", err)
	}
	if err := spanRes.acquireString(base400); err != nil {
		t.Fatalf("acquire parent second: %v", err)
	}
	if got := spanMgr.usage().ExecutionMemoryBytes; got != 400 {
		t.Fatalf("short-then-parent charged %d, want 400", got)
	}
	spanRes.releaseString(base400)
	spanRes.releaseString(base400[200:210])
	if got := spanMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("short-then-parent release left %d bytes", got)
	}

	wideBlock := freshString(strings.Repeat("b", 1200))
	pieces := make([]string, 0, 200)
	for offset := 0; offset < 1200; offset += 6 {
		pieces = append(pieces, wideBlock[offset:offset+4])
		if err := spanRes.acquireString(wideBlock[offset : offset+4]); err != nil {
			t.Fatalf("acquire piece %d: %v", offset, err)
		}
	}
	if err := spanRes.acquireString(wideBlock); err != nil {
		t.Fatalf("acquire cross-block enclosing span: %v", err)
	}
	if got := spanMgr.usage().ExecutionMemoryBytes; got != 1200 {
		t.Fatalf("cross-block merged span charged %d, want 1200", got)
	}
	spanRes.releaseString(wideBlock)
	for _, piece := range pieces {
		spanRes.releaseString(piece)
	}
	if got := spanMgr.usage().ExecutionMemoryBytes; got != 0 {
		t.Fatalf("cross-block release left %d bytes", got)
	}
	closeStatementResources(spanRes)

	var capVals []string
	for id := 1; id <= 513; id++ {
		capVals = append(capVals, fmt.Sprintf("(%d)", id))
	}
	seedSQL(t, executor,
		"CREATE TABLE cap_growth (id INT PRIMARY KEY)",
		"INSERT INTO cap_growth VALUES "+strings.Join(capVals, ","),
	)
	probeSlice := make([]relationalResultRow, 0)
	jumpN, jumpSpare := 0, 0
	for len(probeSlice) < 512 {
		prevCap := cap(probeSlice)
		probeSlice = append(probeSlice, relationalResultRow{})
		if prevCap >= 64 && cap(probeSlice) > prevCap {
			jumpN = len(probeSlice) - 1
			jumpSpare = cap(probeSlice) - len(probeSlice)
			break
		}
	}
	_, capBeforeUsage, _, err := runQuery(fmt.Sprintf("SELECT id FROM cap_growth WHERE id <= %d", jumpN), 2<<20, false)
	if err != nil {
		t.Fatalf("%d narrow rows: %v", jumpN, err)
	}
	_, capAfterUsage, capAfterBefore, err := runQuery(fmt.Sprintf("SELECT id FROM cap_growth WHERE id <= %d", jumpN+1), 2<<20, false)
	if err != nil {
		t.Fatalf("%d narrow rows: %v", jumpN+1, err)
	}
	minSpareJump := int64(jumpSpare) * int64(unsafe.Sizeof(relationalResultRow{}))
	if capAfterUsage.PeakExecutionMemoryBytes-capBeforeUsage.PeakExecutionMemoryBytes < minSpareJump {
		t.Fatalf("%d->%d row capacity jump = %d (before=%d, after=%d), want >= %d",
			jumpN, jumpN+1, capAfterUsage.PeakExecutionMemoryBytes-capBeforeUsage.PeakExecutionMemoryBytes,
			capBeforeUsage.PeakExecutionMemoryBytes, capAfterUsage.PeakExecutionMemoryBytes, minSpareJump)
	}
	if capAfterBefore != 0 || capAfterUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("%d narrow rows leaked bytes: before=%d after=%d", jumpN+1, capAfterBefore, capAfterUsage.ExecutionMemoryBytes)
	}
}

func TestIssue662FirstTableLockKeyReservedOnFilteredStreamingJoin(t *testing.T) {
	executor := relationalSelectExecutor(t)
	seedSQL(t, executor,
		"CREATE TABLE wide_first (id INT PRIMARY KEY, pad VARCHAR(70000))",
		"CREATE TABLE narrow_second (id INT PRIMARY KEY)",
		fmt.Sprintf("INSERT INTO wide_first VALUES (1, '%s')", strings.Repeat("w", 64<<10)),
		"INSERT INTO narrow_second VALUES (1)",
	)

	runQuery := func(limit int64) (int, ResourceUsage, int64, error) {
		cfg := Config{ResourceLimits: ResourceLimits{
			ExecutionMemoryLimitBytes:          limit,
			AggregateExecutionMemoryLimitBytes: limit,
		}}
		mgr := newResourceManager(cfg)
		resources := newStatementResources(mgr, cfg, nil)
		executor.session.resources = resources
		executor.streamRows = true
		res, err := executeStatement(executor, "SELECT a.id FROM wide_first a CROSS JOIN narrow_second b WHERE 1 = 0")
		count := 0
		if err == nil && res != nil {
			if res.stream != nil {
				count, _, err = discardResultRows(res)
			} else {
				count = len(res.rows)
			}
			res.close()
		}
		beforeClose := mgr.usage().ExecutionMemoryBytes
		closeStatementResources(resources)
		executor.session.resources = nil
		executor.streamRows = false
		return count, mgr.usage(), beforeClose, err
	}

	_, failUsage, failBefore, err := runQuery(40 << 10)
	if !isFailureCode(err, 1114) {
		t.Fatalf("filtered streaming join under 40KiB err = %v, want 1114 (first table 64KiB lock key must be reserved)", err)
	}
	if failBefore != 0 || failUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("filtered streaming join failure leaked bytes: before=%d after=%d", failBefore, failUsage.ExecutionMemoryBytes)
	}

	count, okUsage, okBefore, err := runQuery(96 << 10)
	if err != nil || count != 0 {
		t.Fatalf("filtered streaming join under 96KiB = (%d, %v), want (0, nil)", count, err)
	}
	if okUsage.PeakExecutionMemoryBytes < 64<<10 {
		t.Fatalf("filtered streaming join peak = %d, want >= 64KiB", okUsage.PeakExecutionMemoryBytes)
	}
	if okBefore != 0 || okUsage.ExecutionMemoryBytes != 0 {
		t.Fatalf("filtered streaming join success leaked bytes: before=%d after=%d", okBefore, okUsage.ExecutionMemoryBytes)
	}
}
