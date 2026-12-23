package mysql

import (
	"errors"
	"hash/fnv"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/jonbaldie/database/internal/catalog"
	"github.com/jonbaldie/database/internal/queryexplanation"
)

const maximumComposedQueryDepth = 64

type composedQueryContext struct {
	executor      *relationExecutor
	ctes          map[string]composedRelation
	runtimeKeys   map[string]int
	runtimePrefix string
	runtimeNext   int
	depth         int
	planning      bool
	rendering     bool
	strictScope   bool
	scope         *composedQueryScope
}

type composedQueryScope struct {
	closers []func()
}

func (s *composedQueryScope) add(fn func()) {
	if s == nil || fn == nil {
		return
	}
	s.closers = append(s.closers, fn)
}

func (s *composedQueryScope) close() {
	if s == nil {
		return
	}
	closers := s.closers
	s.closers = nil
	for index := len(closers) - 1; index >= 0; index-- {
		closers[index]()
	}
}

func addComposedCloser(context *composedQueryContext, fn func()) {
	if context != nil && context.scope != nil {
		context.scope.add(fn)
	}
}

func attachResultRelease(result *queryResult, fn func()) {
	if result == nil || fn == nil {
		return
	}
	previous := result.release
	result.release = func() {
		if previous != nil {
			previous()
		}
		fn()
	}
}

type predicateRuntimeKeys struct {
	prefix string
	next   int
}

func (keys *predicateRuntimeKeys) nextRuntimeKey() string {
	if keys == nil {
		return ""
	}
	key := queryexplanation.RuntimeOperatorKey(keys.prefix, "predicate_subquery", keys.next)
	keys.next++
	return key
}

type composedRelation struct {
	name           string
	query          string
	reason         string
	result         *queryResult
	ctes           map[string]composedRelation
	references     int
	state          *composedRelationState
	materializeKey string
	runtimePrefix  string
}

type composedRelationState struct{ result *queryResult }

type outerRelationScope struct {
	columns []relationColumn
	row     relationRow
	parent  *outerRelationScope
}

type setQuery struct {
	terms      []string
	operations []setQueryOperation
	order      string
	limit      string
	runtimeKey string
}

type setQueryOperation struct {
	kind       setOperationKind
	all        bool
	runtimeKey string
}

type setOperationKind string

const (
	setUnion     setOperationKind = "union"
	setIntersect setOperationKind = "intersect"
	setExcept    setOperationKind = "except"
)

func newComposedQueryContext(executor *relationExecutor) *composedQueryContext {
	return &composedQueryContext{executor: executor, ctes: make(map[string]composedRelation), runtimeKeys: make(map[string]int)}
}

func (context *composedQueryContext) child() (*composedQueryContext, error) {
	if context.depth >= maximumComposedQueryDepth {
		return nil, sqlFailure{1473, "HY000", "query nesting exceeds the v0.1 limit"}
	}
	executor := *context.executor
	executor.streamRows = false
	return &composedQueryContext{executor: &executor, ctes: context.ctes, runtimeKeys: context.runtimeKeys, runtimePrefix: context.runtimePrefix, runtimeNext: context.runtimeNext, depth: context.depth + 1, planning: context.planning, rendering: context.rendering, strictScope: context.strictScope}, nil
}

func (context *composedQueryContext) selectRuntimeKey(query string) string {
	base := relationalRuntimeKey(query)
	if context == nil {
		return base
	}
	if context.planning && !context.rendering {
		return base
	}
	if context.runtimePrefix != "" {
		key := context.runtimePrefix + "/term/" + strconv.Itoa(context.runtimeNext)
		context.runtimeNext++
		return key
	}
	if context.runtimeKeys == nil {
		context.runtimeKeys = make(map[string]int)
	}
	index := context.runtimeKeys[base]
	context.runtimeKeys[base] = index + 1
	return base + "/term/" + strconv.Itoa(index)
}

func cloneRuntimeKeys(source map[string]int) map[string]int {
	copy := make(map[string]int, len(source))
	for key, value := range source {
		copy[key] = value
	}
	return copy
}

func (context *composedQueryContext) withRuntimePrefix(prefix string) *composedQueryContext {
	if context == nil || prefix == "" {
		return context
	}
	copy := *context
	copy.runtimeKeys = cloneRuntimeKeys(context.runtimeKeys)
	copy.runtimePrefix, copy.runtimeNext = prefix, 0
	return &copy
}

func (context *composedQueryContext) inputChild() (*composedQueryContext, string, error) {
	child, err := context.child()
	if err != nil {
		return nil, "", err
	}
	prefix := context.nextInputRuntimePrefix()
	return child.withRuntimePrefix(prefix), prefix, nil
}

func (context *composedQueryContext) nextInputRuntimePrefix() string {
	if context.runtimePrefix != "" {
		prefix := queryexplanation.RuntimeOperatorKey(context.runtimePrefix, "input", context.runtimeNext)
		context.runtimeNext++
		return prefix
	}
	if context.runtimeKeys == nil {
		context.runtimeKeys = make(map[string]int)
	}
	index := context.runtimeKeys["input"]
	context.runtimeKeys["input"] = index + 1
	return queryexplanation.RuntimeOperatorKey("input", "scope", index)
}

func executeComposedSelect(context *composedQueryContext, query string, outer *outerRelationScope) (*queryResult, error) {
	query = stripWholeQueryParentheses(strings.TrimSpace(strings.TrimSuffix(query, ";")))
	scope := &composedQueryScope{}
	scoped := *context
	scoped.scope = scope
	local, body, err := parseAndMaterializeCTEs(&scoped, query, outer)
	if err != nil {
		scope.close()
		return nil, err
	}
	result, err := executeComposedBody(local, body, outer)
	if err != nil || result == nil {
		scope.close()
		return result, err
	}
	attachResultRelease(result, scope.close)
	return result, nil
}

func executeComposedBody(local *composedQueryContext, body string, outer *outerRelationScope) (*queryResult, error) {
	if parsed, ok, err := parseSetQuery(local, body); err != nil {
		return nil, err
	} else if ok {
		return executeSetQuery(local, parsed, outer)
	}
	return executeSelectTerm(local, body, outer)
}

// describeComposedSelect plans a composed query and returns only its result
// shape. It never visits source rows or evaluates subqueries.
func describeComposedSelect(context *composedQueryContext, query string, outer *outerRelationScope) (*queryResult, error) {
	if context == nil {
		return nil, unsupportedExpression()
	}
	planning := *context
	planning.planning = true
	planning.rendering = false
	planning.scope = nil
	planning.ctes = cloneComposedRelations(context.ctes)
	query = stripWholeQueryParentheses(strings.TrimSpace(strings.TrimSuffix(query, ";")))
	local, body, err := parseAndMaterializeCTEs(&planning, query, outer)
	if err != nil {
		return nil, err
	}
	if parsed, ok, err := parseSetQuery(local, body); err != nil {
		return nil, err
	} else if ok {
		return describeSetQuery(local, parsed, outer)
	}
	return describeSelectTerm(local, body, outer)
}

func composedQueryIsCorrelated(context *composedQueryContext, query string, outer *outerRelationScope) bool {
	if outer == nil {
		return false
	}
	probe := *context
	probe.strictScope = true
	_, err := describeComposedSelect(&probe, query, nil)
	var failure sqlFailure
	if !errors.As(err, &failure) || failure.code != 1054 {
		return false
	}
	_, err = describeComposedSelect(&probe, query, outer)
	return err == nil
}

func describeSelectTerm(context *composedQueryContext, query string, outer *outerRelationScope) (*queryResult, error) {
	query = stripWholeQueryParentheses(strings.TrimSpace(query))
	if strings.HasPrefix(strings.ToLower(query), "with ") {
		return describeComposedSelect(context, query, outer)
	}
	if !strings.HasPrefix(strings.ToLower(query), "select ") {
		return nil, sqlFailure{1064, "42000", "composed query term must be SELECT"}
	}
	expression := strings.TrimSpace(query[len("SELECT "):])
	if keywordAt(expression, "from") < 0 {
		return describeScalarSelect(context, expression, outer)
	}
	executor := *context.executor
	executor.composed = context
	plan, err := parseRelationalSelectContext(&executor, query, outer)
	if err != nil {
		return nil, err
	}
	columns, metadata := plan.resultColumns()
	return &queryResult{columns: columns, metadata: metadata}, nil
}

func firstScalarClauseAt(expression string) int {
	clauses := selectClauses(expression)
	if len(clauses) == 0 {
		return -1
	}
	minAt := clauses[0].at
	for _, c := range clauses[1:] {
		if c.at < minAt {
			minAt = c.at
		}
	}
	return minAt
}

func splitScalarSelect(expression string) (string, string, string, error) {
	_, rest := parseDistinctProjection(expression)
	clauses := selectClauses(rest)
	sort.Slice(clauses, func(i, j int) bool { return clauses[i].at < clauses[j].at })
	if len(clauses) == 0 {
		return strings.TrimSpace(rest), "", "", nil
	}
	if clauses[0].at == 0 {
		return "", "", "", sqlFailure{1064, "42000", "malformed SELECT projection"}
	}
	values := map[string]string{}
	for index, current := range clauses {
		end := len(rest)
		if index+1 < len(clauses) {
			end = clauses[index+1].at
		}
		value, err := selectClauseValue(rest, current.name, current.at, end)
		if err != nil {
			return "", "", "", err
		}
		values[current.name] = value
	}
	return strings.TrimSpace(rest[:clauses[0].at]), values["where"], values["limit"], nil
}

func validateScalarWhere(context *composedQueryContext, whereText string, outer *outerRelationScope) error {
	if whereText == "" {
		return nil
	}
	prefix := ""
	if context != nil {
		prefix = context.runtimePrefix
	}
	runtimeKeys := &predicateRuntimeKeys{prefix: prefix}
	var session *session
	if context != nil && context.executor != nil {
		session = context.executor.session
	}
	_, err := compileRelationPredicateContext(whereText, nil, session, context, outer, runtimeKeys)
	return predicateAmbiguityInClause(err, "where clause")
}

func describeScalarSubqueryItem(context *composedQueryContext, query string, outer *outerRelationScope) (columnMetadata, error) {
	result, err := describeComposedSelect(context, query, outer)
	if err != nil {
		return columnMetadata{}, err
	}
	if len(result.columns) != 1 {
		return columnMetadata{}, sqlFailure{1241, "21000", "operand should contain 1 column"}
	}
	metadata := resultColumnDefinition(result.columns[0], 0, result.metadata)
	metadata.flags &^= mysqlNotNullFlag
	return metadata, nil
}

func describeScalarPlannedItem(context *composedQueryContext, itemExpr string, outer *outerRelationScope) (columnMetadata, error) {
	session := (*session)(nil)
	strictScope := false
	if context != nil {
		strictScope = context.strictScope
		if context.executor != nil {
			session = context.executor.session
		}
	}
	return plannedScalarMetadataForSession(itemExpr, strictScope, outer, session)
}

func describeScalarProjectionItem(context *composedQueryContext, item string, outer *outerRelationScope) (string, columnMetadata, error) {
	itemExpr, alias, err := splitProjectionAlias(item)
	if err != nil {
		return "", columnMetadata{}, err
	}
	name := itemExpr
	if alias != "" {
		name = alias
	}
	var metadata columnMetadata
	if query, ok := scalarSubquerySQL(itemExpr); ok {
		metadata, err = describeScalarSubqueryItem(context, query, outer)
	} else {
		metadata, err = describeScalarPlannedItem(context, itemExpr, outer)
	}
	if err != nil {
		return "", columnMetadata{}, err
	}
	metadata.name = name
	return name, metadata, nil
}

func describeScalarSelect(context *composedQueryContext, expression string, outer *outerRelationScope) (*queryResult, error) {
	projectionText, whereText, _, err := splitScalarSelect(expression)
	if err != nil {
		return nil, err
	}
	if err := validateScalarWhere(context, whereText, outer); err != nil {
		return nil, err
	}
	items := splitCSV(projectionText)
	columns := make([]string, len(items))
	metadata := make([]columnMetadata, len(items))
	for index, item := range items {
		name, meta, err := describeScalarProjectionItem(context, item, outer)
		if err != nil {
			return nil, err
		}
		columns[index], metadata[index] = name, meta
	}
	return &queryResult{columns: columns, metadata: metadata}, nil
}

func plannedScalarMetadata(expression string, strictScope bool, outer *outerRelationScope) (columnMetadata, error) {
	return plannedScalarMetadataForSession(expression, strictScope, outer, nil)
}

func plannedScalarMetadataForSession(expression string, strictScope bool, outer *outerRelationScope, session *session) (columnMetadata, error) {
	trimmed := strings.TrimSpace(expression)
	if session != nil {
		if metadata, handled, err := sessionVariableMetadata(session, trimmed); handled {
			return metadata, err
		}
	}
	if value, err := evaluateScalarResolved(trimmed, nil, session); err == nil {
		return scalarMetadata(trimmed, value.render(), value), nil
	}
	if outer != nil {
		if value, err := evaluateScalarWithResolver(trimmed, func(name string) (exprValue, error) { return outerRelationValue(name, outer) }); err == nil {
			metadata := scalarMetadata(trimmed, value.render(), value)
			metadata.flags &^= mysqlNotNullFlag
			return metadata, nil
		}
	}
	if strictScope {
		_, err := evaluateScalarWithResolver(trimmed, func(name string) (exprValue, error) { return exprValue{}, unknownColumnError(name) })
		var failure sqlFailure
		if errors.As(err, &failure) && failure.code == 1054 {
			return columnMetadata{}, err
		}
	}
	return columnMetadata{catalog: "def", name: trimmed, characterSet: mysqlCharsetUTF8MB40900AICI, length: 255, typ: mysqlTypeVarString}, nil
}

func describeSetQuery(context *composedQueryContext, query setQuery, outer *outerRelationScope) (*queryResult, error) {
	results := make([]*queryResult, len(query.terms))
	for index, term := range query.terms {
		result, err := describeComposedSelect(setTermContext(context, query.runtimeKey, index), term, outer)
		if err != nil {
			return nil, err
		}
		results[index] = result
	}
	return reduceSetResults(context, results, append([]setQueryOperation(nil), query.operations...))
}

func executeSelectTerm(context *composedQueryContext, query string, outer *outerRelationScope) (*queryResult, error) {
	query = stripWholeQueryParentheses(strings.TrimSpace(query))
	lower := strings.ToLower(query)
	if strings.HasPrefix(lower, "with ") {
		return executeComposedSelect(context, query, outer)
	}
	if !strings.HasPrefix(lower, "select ") {
		return nil, sqlFailure{1064, "42000", "composed query term must be SELECT"}
	}
	executor := *context.executor
	executor.composed = context
	expression := strings.TrimSpace(query[len("SELECT "):])
	if from := keywordAt(expression, "from"); from >= 0 {
		return executeRelationalSelectContext(&executor, query, outer)
	}
	return executeScalarSelectContext(context, query, expression, outer)
}

func matchScalarWhere(context *composedQueryContext, whereText, termKey string, outer *outerRelationScope) (bool, error) {
	runtimeKeys := &predicateRuntimeKeys{prefix: termKey}
	var session *session
	if context != nil && context.executor != nil {
		session = context.executor.session
	}
	predicate, err := compileRelationPredicateContext(whereText, nil, session, context, outer, runtimeKeys)
	if err != nil {
		return false, predicateAmbiguityInClause(err, "where clause")
	}
	return predicateMatches(predicate, relationRow{})
}

func scalarLimitIsEmpty(limitText string) (bool, error) {
	limit, err := parseRelationalLimit(limitText)
	if err != nil {
		return false, err
	}
	return limit.present && (limit.count == 0 || limit.offset > 0), nil
}

func shouldReturnEmptyScalar(context *composedQueryContext, whereText, limitText, termKey string, outer *outerRelationScope) (bool, error) {
	if whereText != "" {
		matched, err := matchScalarWhere(context, whereText, termKey, outer)
		if err != nil || !matched {
			return true, err
		}
	}
	if limitText != "" {
		return scalarLimitIsEmpty(limitText)
	}
	return false, nil
}

func emptyScalarResult(context *composedQueryContext, expression, termKey string, outer *outerRelationScope, started time.Time) (*queryResult, error) {
	described, err := describeScalarSelect(context, expression, outer)
	if err != nil {
		return nil, err
	}
	result := &queryResult{columns: described.columns, rows: [][]string{}, nulls: [][]bool{}, metadata: described.metadata}
	recordScalarSelect(context, termKey, result, time.Since(started))
	return result, nil
}

func executeScalarProjectionItem(context *composedQueryContext, item, termKey string, index int, outer *outerRelationScope) (string, columnMetadata, string, bool, error) {
	itemExpr, alias, err := splitProjectionAlias(item)
	if err != nil {
		return "", columnMetadata{}, "", false, err
	}
	subqueryKey := queryexplanation.RuntimeOperatorKey(termKey, "subquery", index)
	value, definition, err := evaluateComposedScalar(context, itemExpr, outer, subqueryKey)
	if err != nil {
		return "", columnMetadata{}, "", false, err
	}
	name := itemExpr
	if alias != "" {
		name = alias
	}
	definition.name = name
	if value.isNull() {
		return name, definition, storedSQLNullValue, true, nil
	}
	return name, definition, value.render(), false, nil
}

func executeScalarRowResult(context *composedQueryContext, termKey, projectionText string, outer *outerRelationScope, started time.Time) (*queryResult, error) {
	items := splitCSV(projectionText)
	columns := make([]string, len(items))
	row := make([]string, len(items))
	nulls := make([]bool, len(items))
	metadata := make([]columnMetadata, len(items))
	for index, item := range items {
		name, def, val, isNull, err := executeScalarProjectionItem(context, item, termKey, index, outer)
		if err != nil {
			return nil, err
		}
		columns[index], metadata[index] = name, def
		nulls[index] = isNull
		row[index] = val
	}
	result := &queryResult{columns: columns, rows: [][]string{row}, nulls: [][]bool{nulls}, metadata: metadata}
	renderTimestampResult(result, contextTimeZoneOffset(context))
	recordScalarSelect(context, termKey, result, time.Since(started))
	return result, nil
}

func executeScalarSelectContext(context *composedQueryContext, query, expression string, outer *outerRelationScope) (*queryResult, error) {
	started := time.Now()
	termKey := context.selectRuntimeKey(query)
	projectionText, whereText, limitText, err := splitScalarSelect(expression)
	if err != nil {
		return nil, err
	}
	empty, err := shouldReturnEmptyScalar(context, whereText, limitText, termKey, outer)
	if err != nil {
		return nil, err
	}
	if empty {
		return emptyScalarResult(context, expression, termKey, outer, started)
	}
	return executeScalarRowResult(context, termKey, projectionText, outer, started)
}

func evaluateComposedScalar(context *composedQueryContext, expression string, outer *outerRelationScope, runtimePrefixes ...string) (exprValue, columnMetadata, error) {
	if query, ok := scalarSubquerySQL(expression); ok {
		return executeScalarSubquery(context, query, outer, runtimePrefixes...)
	}
	if value, handled, err := sessionVariableExpression(context.executor.session, expression); handled {
		if err != nil {
			return exprValue{}, columnMetadata{}, err
		}
		return value, scalarMetadata(expression, value.render(), value), nil
	}
	value, err := evaluateScalarResolved(expression, func(name string) (exprValue, error) {
		return outerRelationValue(name, outer)
	}, context.executor.session)
	if err != nil {
		return exprValue{}, columnMetadata{}, err
	}
	return value, scalarMetadata(expression, value.render(), value), nil
}

// unrenderTimestampResult converts TIMESTAMP cells of an inner result back
// from session-local presentation text to the stored UTC form, so composed
// operators compare and pass through instants rather than rendered text.
func unrenderTimestampResult(result *queryResult, offset int) {
	shiftTimestampResult(result, -offset)
}

func renderTimestampResult(result *queryResult, offset int) {
	shiftTimestampResult(result, offset)
}

func shiftTimestampResult(result *queryResult, offset int) {
	if result == nil || offset == 0 {
		return
	}
	for column := range result.columns {
		definition := resultColumnDefinition(result.columns[column], column, result.metadata)
		if definition.typ != mysqlTypeTimestamp {
			continue
		}
		for row := range result.rows {
			if resultValueIsNull(row, column, result.nulls) {
				continue
			}
			if converted, err := renderTimestampFixedOffset(result.rows[row][column], offset, int(definition.decimals)); err == nil {
				result.rows[row][column] = converted
			}
		}
	}
}

func executorTimeZoneOffset(s *relationExecutor) int {
	if s == nil || s.session == nil {
		return 0
	}
	offset, err := sessionTimeZoneOffset(s.session)
	if err != nil {
		return 0
	}
	return offset
}

func contextTimeZoneOffset(context *composedQueryContext) int {
	if context == nil || context.executor == nil || context.executor.session == nil {
		return 0
	}
	offset, err := sessionTimeZoneOffset(context.executor.session)
	if err != nil {
		return 0
	}
	return offset
}

func executeScalarSubquery(context *composedQueryContext, query string, outer *outerRelationScope, runtimePrefixes ...string) (exprValue, columnMetadata, error) {
	if context == nil {
		return exprValue{}, columnMetadata{}, unsupportedExpression()
	}
	result, runtimeKey, elapsed, err := runScalarSubquery(context, query, outer, runtimePrefixes)
	if err != nil {
		return exprValue{}, columnMetadata{}, err
	}
	result, err = materializeQueryResultContext(context, result)
	if err != nil {
		return exprValue{}, columnMetadata{}, err
	}
	defer result.close()
	unrenderTimestampResult(result, contextTimeZoneOffset(context))
	value, definition, err := scalarSubqueryValue(result)
	if err != nil {
		return exprValue{}, columnMetadata{}, err
	}
	recordScalarSubquery(context, runtimeKey, outer != nil, result, elapsed)
	return value, definition, nil
}

func runScalarSubquery(context *composedQueryContext, query string, outer *outerRelationScope, runtimePrefixes []string) (*queryResult, string, time.Duration, error) {
	started := time.Now()
	child, err := context.child()
	if err != nil {
		return nil, "", 0, err
	}
	runtimeKey := scalarSubqueryRuntimeKey(query, outer != nil, runtimePrefixes)
	if len(runtimePrefixes) > 0 && runtimePrefixes[0] != "" {
		child = child.withRuntimePrefix(runtimePrefixes[0])
	}
	result, err := executeComposedSelect(child, query, outer)
	if err != nil {
		return nil, "", 0, err
	}
	return result, runtimeKey, time.Since(started), nil
}

func recordScalarSubquery(context *composedQueryContext, runtimeKey string, dependent bool, result *queryResult, elapsed time.Duration) {
	if dependent {
		recordDependentSubquery(context, runtimeKey, result, elapsed)
		return
	}
	recordMaterializedResult(context, runtimeKey, result, elapsed)
}

func scalarSubqueryValue(result *queryResult) (exprValue, columnMetadata, error) {
	defer result.close()
	if len(result.columns) != 1 {
		return exprValue{}, columnMetadata{}, sqlFailure{1241, "21000", "operand should contain 1 column"}
	}
	definition := resultColumnDefinition(result.columns[0], 0, result.metadata)
	if result.stream != nil {
		return scalarStreamValue(result, definition)
	}
	if len(result.rows) > 1 {
		return exprValue{}, columnMetadata{}, sqlFailure{1242, "21000", "subquery returns more than 1 row"}
	}
	if len(result.rows) == 0 || resultValueIsNull(0, 0, result.nulls) {
		definition.flags &^= mysqlNotNullFlag
		return nullValue(), definition, nil
	}
	value, err := decodeResultValue(result.rows[0][0], definition)
	return value, definition, err
}

func scalarStreamValue(result *queryResult, definition columnMetadata) (exprValue, columnMetadata, error) {
	var rows [][]string
	var nulls [][]bool
	err := result.stream(func(row []string, rowNulls []bool) error {
		if len(rows) == 1 {
			return errScalarSubqueryMultipleRows
		}
		rows = append(rows, append([]string(nil), row...))
		nulls = append(nulls, append([]bool(nil), rowNulls...))
		return nil
	})
	if errors.Is(err, errScalarSubqueryMultipleRows) {
		return exprValue{}, columnMetadata{}, sqlFailure{1242, "21000", "subquery returns more than 1 row"}
	}
	if err != nil {
		return exprValue{}, columnMetadata{}, err
	}
	result.rows, result.nulls, result.stream = rows, nulls, nil
	if len(rows) == 0 || resultValueIsNull(0, 0, nulls) {
		definition.flags &^= mysqlNotNullFlag
		return nullValue(), definition, nil
	}
	value, err := decodeResultValue(rows[0][0], definition)
	return value, definition, err
}

var errScalarSubqueryMultipleRows = errors.New("scalar subquery returned multiple rows")

func scalarSubqueryRuntimeKey(query string, dependent bool, runtimePrefixes []string) string {
	if len(runtimePrefixes) > 0 && runtimePrefixes[0] != "" {
		kind := "materialize"
		if dependent {
			kind = "dependent"
		}
		return runtimePrefixes[0] + "/" + kind
	}
	return composedSubqueryRuntimeKey(query, dependent)
}

func recordScalarSelect(context *composedQueryContext, termKey string, result *queryResult, elapsed time.Duration) {
	if context == nil || context.executor == nil || context.executor.session == nil || result == nil {
		return
	}
	metrics := context.executor.recorder
	metrics.RecordOperator(metrics.OperatorID(queryexplanation.RuntimeOperatorKey(termKey, "values", 0)), 0, len(result.rows), 0, 0, 0, queryResultMemory(result.rows, result.nulls), elapsed)
}

func composedSubqueryRuntimeKey(query string, dependent bool) string {
	kind := "materialize"
	if dependent {
		kind = "dependent"
	}
	return kind + ":" + relationalRuntimeKey(query)
}

func recordDependentSubquery(context *composedQueryContext, key string, result *queryResult, elapsed time.Duration) {
	if context == nil || context.executor == nil || context.executor.session == nil || result == nil {
		return
	}
	metrics := context.executor.recorder
	metrics.RecordOperator(metrics.OperatorID(key), 1, len(result.rows), 0, 0, 0, queryResultMemory(result.rows, result.nulls), elapsed)
}

func compileExistsSubquery(text string, columns []relationColumn, context *composedQueryContext, outer *outerRelationScope, runtimeKeys *predicateRuntimeKeys) (relationPredicate, bool, error) {
	trimmed := strings.TrimSpace(text)
	if !strings.HasPrefix(strings.ToLower(trimmed), "exists ") {
		return nil, false, nil
	}
	query, ok := scalarSubquerySQL(strings.TrimSpace(trimmed[len("EXISTS "):]))
	if !ok || context == nil {
		return nil, true, unsupportedExpression()
	}
	scope, err := validatedExistsScope(context, query, columns, outer)
	if err != nil {
		return nil, true, err
	}
	runtimeKey := runtimeKeys.nextRuntimeKey()
	if !context.planning && !composedQueryIsCorrelated(context, existsProjectionQuery(query), scope) {
		predicate, err := compileCachedExists(context, query, runtimeKey)
		if err != nil {
			return nil, true, err
		}
		return predicate, true, nil
	}
	return func(row relationRow) (exprValue, error) {
		child, err := context.child()
		if err != nil {
			return exprValue{}, err
		}
		scope := &outerRelationScope{columns: columns, row: row, parent: outer}
		found, err := executeExistsSubquery(child.withRuntimePrefix(runtimeKey), query, scope)
		return boolValue(found), err
	}, true, nil
}

func validatedExistsScope(context *composedQueryContext, query string, columns []relationColumn, outer *outerRelationScope) (*outerRelationScope, error) {
	scope := &outerRelationScope{columns: columns, row: sampleRelationRow(columns), parent: outer}
	if err := validateSubqueryScope(context, query, scope); err != nil {
		return nil, err
	}
	if _, err := describeComposedSelect(context, existsProjectionQuery(query), scope); err != nil {
		return nil, err
	}
	return scope, nil
}

func compileCachedExists(context *composedQueryContext, query, runtimeKey string) (relationPredicate, error) {
	child, err := context.child()
	if err != nil {
		return nil, err
	}
	found, err := executeExistsSubquery(child.withRuntimePrefix(runtimeKey), query, nil)
	if err != nil {
		return nil, err
	}
	return func(relationRow) (exprValue, error) { return boolValue(found), nil }, nil
}

func validateSubqueryScope(context *composedQueryContext, query string, outer *outerRelationScope) error {
	probe := *context
	probe.strictScope = true
	_, err := describeComposedSelect(&probe, query, outer)
	var failure sqlFailure
	if errors.As(err, &failure) && failure.code == 1054 {
		return err
	}
	return nil
}

var errExistsRow = errors.New("EXISTS found a row")

func executeExistsSubquery(context *composedQueryContext, query string, outer *outerRelationScope) (bool, error) {
	started := time.Now()
	scope := &composedQueryScope{}
	defer scope.close()
	scoped := *context
	scoped.scope = scope
	local, body, err := parseAndMaterializeCTEs(&scoped, strings.TrimSpace(query), outer)
	if err != nil {
		return false, err
	}
	body = existsProjectionQuery(body)
	local.executor.streamRows = true
	result, err := executeComposedSelect(local, body, outer)
	if err != nil {
		return false, err
	}
	defer result.close()
	if result.stream == nil {
		found := len(result.rows) > 0
		recordExistsSubquery(context, existsProjectionQuery(query), outer != nil, found, time.Since(started))
		return found, nil
	}
	err = result.stream(func([]string, []bool) error { return errExistsRow })
	if errors.Is(err, errExistsRow) {
		recordExistsSubquery(context, existsProjectionQuery(query), outer != nil, true, time.Since(started))
		return true, nil
	}
	if err == nil {
		recordExistsSubquery(context, existsProjectionQuery(query), outer != nil, false, time.Since(started))
	}
	return false, err
}

func recordExistsSubquery(context *composedQueryContext, query string, dependent, found bool, elapsed time.Duration) {
	if context == nil || context.executor == nil || context.executor.session == nil {
		return
	}
	inputRows := 0
	if dependent {
		inputRows = 1
	}
	outputRows := 0
	if found {
		outputRows = 1
	}
	metrics := context.executor.recorder
	key := scalarSubqueryRuntimeKey(query, dependent, []string{context.runtimePrefix})
	metrics.RecordOperator(metrics.OperatorID(key), inputRows, outputRows, 0, 0, 0, 0, elapsed)
}

func existsProjectionQuery(query string) string {
	query = stripWholeQueryParentheses(strings.TrimSpace(query))
	if parsed, set, _ := parseSetQuery(nil, query); set {
		if rewritten, ok := existsUnionQuery(parsed); ok {
			return rewritten
		}
		return query
	}
	if !strings.HasPrefix(strings.ToLower(query), "select ") {
		return query
	}
	expression := strings.TrimSpace(query[len("SELECT "):])
	from := keywordAt(expression, "from")
	if from < 0 {
		if at := firstScalarClauseAt(expression); at >= 0 {
			return "SELECT 1 " + strings.TrimSpace(expression[at:])
		}
		return "SELECT 1"
	}
	return "SELECT 1 " + strings.TrimSpace(expression[from:])
}

func existsUnionQuery(query setQuery) (string, bool) {
	allOperations := true
	for _, operation := range query.operations {
		if operation.kind != setUnion {
			return "", false
		}
		allOperations = allOperations && operation.all
	}
	if !allOperations && setLimitHasOffset(query.limit) {
		return "", false
	}
	terms := make([]string, len(query.terms))
	for index, term := range query.terms {
		trimmed := strings.TrimSpace(term)
		inner := stripWholeQueryParentheses(trimmed)
		terms[index] = existsProjectionQuery(inner)
		if inner != trimmed {
			terms[index] = "(" + terms[index] + ")"
		}
	}
	rewritten := strings.Join(terms, " UNION ALL ")
	if strings.TrimSpace(query.limit) != "" {
		rewritten += " LIMIT " + query.limit
	}
	return rewritten, true
}

func setLimitHasOffset(limit string) bool {
	lower := strings.ToLower(limit)
	return strings.Contains(limit, ",") || strings.Contains(lower, " offset ")
}

func compileInSubquery(text string, columns []relationColumn, session *session, context *composedQueryContext, outer *outerRelationScope, runtimeKeys *predicateRuntimeKeys) (relationPredicate, bool, error) {
	found, left, right := splitRelationKeywordOnce(strings.TrimSpace(text), "IN")
	if !found {
		return nil, false, nil
	}
	query, ok := scalarSubquerySQL(right)
	if !ok {
		return nil, false, nil
	}
	left, negate := stripNotIn(left)
	operand, err := compileRelationOperandContext(left, columns, session, outer, context)
	if err != nil {
		return nil, true, err
	}
	if context == nil {
		return nil, true, unsupportedExpression()
	}
	plan := inSubqueryPredicate{operand: operand, columns: columns, context: context, outer: outer, query: query, negate: negate, runtimeKey: runtimeKeys.nextRuntimeKey()}
	scope := &outerRelationScope{columns: columns, row: sampleRelationRow(columns), parent: outer}
	if _, err := describeComposedSelect(context, query, scope); err != nil {
		return nil, true, err
	}
	plan.dependent = composedQueryIsCorrelated(context, query, scope)
	if !context.planning && !plan.dependent {
		if err := plan.cacheResult(context); err != nil {
			return nil, true, err
		}
	}
	return plan.evaluate, true, nil
}

func (plan *inSubqueryPredicate) cacheResult(context *composedQueryContext) error {
	result, err := plan.executeScope(nil)
	if err != nil {
		return err
	}
	result, err = boundedMaterializedQueryResult(context, result)
	if err != nil {
		return err
	}
	addComposedCloser(context, result.close)
	plan.cached = result
	return nil
}

type inSubqueryPredicate struct {
	operand    relationOperand
	columns    []relationColumn
	context    *composedQueryContext
	outer      *outerRelationScope
	query      string
	negate     bool
	cached     *queryResult
	runtimeKey string
	dependent  bool
}

func stripNotIn(left string) (string, bool) {
	left = strings.TrimSpace(left)
	if !strings.HasSuffix(strings.ToLower(left), " not") {
		return left, false
	}
	return strings.TrimSpace(left[:len(left)-len(" not")]), true
}

func (plan inSubqueryPredicate) evaluate(row relationRow) (exprValue, error) {
	left, err := relationOperandValue(plan.operand, row)
	if err != nil {
		return exprValue{}, err
	}
	result, err := plan.execute(row)
	if err != nil {
		return exprValue{}, err
	}
	if plan.cached == nil {
		defer result.close()
	}
	return evaluateInMembership(left, result, plan.negate, plan.operand)
}

func (plan inSubqueryPredicate) execute(row relationRow) (*queryResult, error) {
	if plan.cached != nil {
		return plan.cached, nil
	}
	scope := &outerRelationScope{columns: plan.columns, row: row, parent: plan.outer}
	return plan.executeScope(scope)
}

func (plan inSubqueryPredicate) executeScope(scope *outerRelationScope) (*queryResult, error) {
	started := time.Now()
	child, err := plan.context.child()
	if err != nil {
		return nil, err
	}
	child = child.withRuntimePrefix(plan.runtimeKey)
	result, err := executeComposedSelect(child, plan.query, scope)
	if err != nil {
		return nil, err
	}
	result, err = materializeQueryResultContext(plan.context, result)
	if err != nil {
		return nil, err
	}
	unrenderTimestampResult(result, contextTimeZoneOffset(plan.context))
	if len(result.columns) != 1 {
		result.close()
		return nil, sqlFailure{1241, "21000", "operand should contain 1 column"}
	}
	recordScalarSubquery(plan.context, scalarSubqueryRuntimeKey(plan.query, plan.dependent, []string{plan.runtimeKey}), plan.dependent, result, time.Since(started))
	return result, nil
}

func evaluateInMembership(left exprValue, result *queryResult, negate bool, operand relationOperand) (exprValue, error) {
	matched, unknown := false, left.isNull()
	metadata := resultColumnDefinition(result.columns[0], 0, result.metadata)
	for index := range result.rows {
		match, rowUnknown, err := compareInRow(left, result, metadata, index, operand)
		if err != nil {
			return exprValue{}, err
		}
		matched, unknown = matched || match, unknown || rowUnknown
		if matched {
			return boolValue(!negate), nil
		}
	}
	if unknown {
		return nullValue(), nil
	}
	return boolValue(negate), nil
}

func compareInRow(left exprValue, result *queryResult, metadata columnMetadata, index int, operand relationOperand) (bool, bool, error) {
	if resultValueIsNull(index, 0, result.nulls) {
		return false, true, nil
	}
	right, err := decodeResultValue(result.rows[index][0], metadata)
	if err != nil {
		return false, false, err
	}
	comparison, err := compareInValues(left, right, metadata, operand)
	if err != nil {
		return false, false, err
	}
	known, truth, err := truthValue(comparison)
	return known && truth, !known, err
}

func compareInValues(left, right exprValue, metadata columnMetadata, operand relationOperand) (exprValue, error) {
	if useGenericInComparison(left, right) {
		return compareValues("=", left, right)
	}
	characterType := inComparisonCharacterType(metadata, operand)
	return boolValue(characterComparisonKey(characterType, left.s) == characterComparisonKey(characterType, right.s)), nil
}

func useGenericInComparison(left, right exprValue) bool {
	if left.isNull() || right.isNull() {
		return true
	}
	if left.kind != valueString || right.kind != valueString {
		return true
	}
	return left.binary || right.binary || left.temporal != temporalNone || right.temporal != temporalNone
}

func inComparisonCharacterType(metadata columnMetadata, operand relationOperand) characterType {
	characterType := defaultStringType
	if operand.isColumn {
		if parsed, err := parseCharacterType(operand.definition.typeName); err == nil && parsed.kind == characterText {
			characterType = parsed
		}
	} else if metadata.characterSet == mysqlCharsetUTF8MB4Bin {
		characterType.collation = collationBin
	}
	return characterType
}

func outerRelationValue(name string, outer *outerRelationScope) (exprValue, error) {
	if outer == nil {
		return exprValue{}, errUnknownColumn(name, "")
	}
	index, err := resolveRelationColumn(name, outer.columns)
	if err != nil {
		if outer.parent != nil {
			return outerRelationValue(name, outer.parent)
		}
		return exprValue{}, err
	}
	return relationColumnValue(outer.columns, index, outer.row)
}

// decodeResultValue rebuilds a typed value from one non-NULL result cell. The
// wire type restores the numeric or temporal domain, and the character set
// restores the binary flag or text collation, so a value that crosses a
// subquery or set-operation boundary compares as its source column does.
func decodeResultValue(raw string, metadata columnMetadata) (exprValue, error) {
	if isNumericWireType(metadata.typ) {
		return evaluateScalar(raw)
	}
	if temporal := temporalKindFromWireType(metadata.typ); temporal != temporalNone {
		return exprValue{kind: valueString, s: raw, temporal: temporal}, nil
	}
	switch metadata.characterSet {
	case mysqlCharsetBinary:
		return binaryStringValue(raw), nil
	case mysqlCharsetUTF8MB4Bin:
		return exprValue{kind: valueString, s: raw, collation: collationBin}, nil
	default:
		return stringValue(raw), nil
	}
}

func temporalKindFromWireType(typ byte) temporalKind {
	switch typ {
	case mysqlTypeDate:
		return temporalDate
	case mysqlTypeTime:
		return temporalTime
	case mysqlTypeDatetime:
		return temporalDatetime
	case mysqlTypeTimestamp:
		return temporalTimestamp
	case mysqlTypeYear:
		return temporalYear
	default:
		return temporalNone
	}
}

func isNumericWireType(typ byte) bool {
	switch typ {
	case mysqlTypeTiny, mysqlTypeShort, mysqlTypeLong, mysqlTypeLongLong, mysqlTypeInt24, mysqlTypeFloat, mysqlTypeDouble, mysqlTypeNewDecimal, mysqlTypeBit:
		return true
	default:
		return false
	}
}

func parseAndMaterializeCTEs(context *composedQueryContext, query string, _ *outerRelationScope) (*composedQueryContext, string, error) {
	if !strings.HasPrefix(strings.ToLower(query), "with ") {
		return context, query, nil
	}
	if strings.HasPrefix(strings.ToLower(query), "with recursive ") {
		return nil, "", sqlFailure{1235, "42000", "recursive CTEs are not supported in v0.1"}
	}
	local := &composedQueryContext{executor: context.executor, ctes: cloneComposedRelations(context.ctes), runtimeKeys: context.runtimeKeys, runtimePrefix: context.runtimePrefix, runtimeNext: context.runtimeNext, depth: context.depth, planning: context.planning, rendering: context.rendering, strictScope: context.strictScope, scope: context.scope}
	localNames := make(map[string]bool)
	rest := strings.TrimSpace(query[len("WITH "):])
	for {
		var err error
		rest, err = parseOneCTE(local, localNames, rest)
		if err != nil {
			return nil, "", err
		}
		if !strings.HasPrefix(rest, ",") {
			return local, rest, nil
		}
		rest = strings.TrimSpace(rest[1:])
	}
}

func registerLocalCTECloser(context *composedQueryContext, state *composedRelationState) {
	if context == nil || context.planning || state == nil {
		return
	}
	addComposedCloser(context, func() {
		if state.result != nil {
			state.result.close()
		}
	})
}

func parseOneCTE(context *composedQueryContext, localNames map[string]bool, text string) (string, error) {
	name, rest, err := parseCTEName(localNames, text)
	if err != nil {
		return "", err
	}
	query, remainder, err := parseCTEQuery(rest)
	if err != nil {
		return "", err
	}
	key := catalog.Key(name)
	state := &composedRelationState{}
	context.ctes[key] = composedRelation{name: name, query: query, reason: "cte", ctes: cloneComposedRelations(context.ctes), state: state, materializeKey: composedMaterializeKey(context, name, query, 0)}
	registerLocalCTECloser(context, state)
	localNames[key] = true
	return remainder, nil
}

func parseCTEName(localNames map[string]bool, text string) (string, string, error) {
	name, rest, ok := consumeIdentifier(text)
	if !ok {
		return "", "", sqlFailure{1064, "42000", "malformed CTE name"}
	}
	if err := validateIdentifierLength(name); err != nil {
		return "", "", err
	}
	if localNames[catalog.Key(name)] {
		return "", "", sqlFailure{1060, "42S21", "duplicate CTE name '" + name + "'"}
	}
	return name, strings.TrimSpace(rest), nil
}

func parseCTEQuery(text string) (string, string, error) {
	if strings.HasPrefix(text, "(") {
		return "", "", sqlFailure{1235, "42000", "CTE column lists are not supported in v0.1"}
	}
	if !strings.HasPrefix(strings.ToLower(text), "as ") {
		return "", "", sqlFailure{1064, "42000", "CTE requires AS"}
	}
	text = strings.TrimSpace(text[len("AS "):])
	if !strings.HasPrefix(text, "(") {
		return "", "", sqlFailure{1064, "42000", "CTE query must be parenthesized"}
	}
	close, found := matchingParenthesis(text, 0)
	if !found {
		return "", "", sqlFailure{1064, "42000", "unterminated CTE query"}
	}
	return strings.TrimSpace(text[1:close]), strings.TrimSpace(text[close+1:]), nil
}

func materializeCTE(context *composedQueryContext, key string, relation composedRelation) (composedRelation, error) {
	if relation.result != nil {
		return relation, nil
	}
	if relation.state != nil && relation.state.result != nil {
		relation.result = relation.state.result
		context.ctes[key] = relation
		return relation, nil
	}
	started := time.Now()
	child, runtimePrefix, err := context.inputChild()
	if err != nil {
		return composedRelation{}, err
	}
	child.ctes = relation.ctes
	var result *queryResult
	if context.planning {
		result, err = describeComposedSelect(child, relation.query, nil)
	} else {
		result, err = executeComposedSelect(child, relation.query, nil)
	}
	if err != nil {
		return composedRelation{}, err
	}
	result, err = boundedMaterializedQueryResult(context, result)
	if err != nil {
		return composedRelation{}, err
	}
	relation.result = result
	relation.runtimePrefix = runtimePrefix
	relation.materializeKey = composedMaterializeKey(child, relation.name, relation.query, 0)
	recordMaterializedResult(context, relation.materializeKey, result, time.Since(started))
	cacheCTEResult(context, relation.state, result)
	context.ctes[key] = relation
	return relation, nil
}

func cacheCTEResult(context *composedQueryContext, state *composedRelationState, result *queryResult) {
	if context != nil && !context.planning && state != nil {
		state.result = result
	}
}

func composedMaterializeKey(context *composedQueryContext, name, query string, reference int) string {
	if context != nil && context.runtimePrefix != "" {
		return context.runtimePrefix + "/materialize:" + strings.ToLower(name) + "/" + strconv.Itoa(reference)
	}
	return "materialize:" + strings.ToLower(name) + ":" + relationalRuntimeKey(query) + "/" + strconv.Itoa(reference)
}

func recordMaterializedResult(context *composedQueryContext, key string, result *queryResult, elapsed time.Duration) {
	if context == nil || context.executor == nil || context.executor.session == nil || result == nil {
		return
	}
	metrics := context.executor.recorder
	metrics.RecordOperator(metrics.OperatorID(key), 0, len(result.rows), 0, 0, 0, queryResultMemory(result.rows, result.nulls), elapsed)
}

func cloneComposedRelations(source map[string]composedRelation) map[string]composedRelation {
	copy := make(map[string]composedRelation, len(source))
	for key, relation := range source {
		copy[key] = relation
	}
	return copy
}

func materializeQueryResult(result *queryResult) (*queryResult, error) {
	return materializeQueryResultContext(nil, result)
}

func materializeQueryResultContext(context *composedQueryContext, result *queryResult) (*queryResult, error) {
	if result == nil || result.stream == nil {
		return result, nil
	}
	defer result.close()
	var resources *statementResources
	if context != nil && context.executor != nil {
		resources = context.executor.session.statementResources()
	}
	rows := make([][]string, 0)
	nulls := make([][]bool, 0)
	var acquired []string
	var reserved int64
	release := func() {
		releaseStatementStrings(resources, acquired)
		releaseStatementMemory(resources, reserved)
		acquired, reserved = nil, 0
	}
	if err := result.stream(func(row []string, rowNulls []bool) error {
		return appendMaterializedRow(resources, &acquired, &reserved, &rows, &nulls, row, rowNulls)
	}); err != nil {
		release()
		return nil, err
	}
	materialized := &queryResult{columns: result.columns, rows: rows, nulls: nulls, metadata: result.metadata}
	if resources != nil {
		materialized.release = release
	}
	return materialized, nil
}

func appendMaterializedRow(resources *statementResources, acquired *[]string, reserved *int64, rows *[][]string, nulls *[][]bool, row []string, rowNulls []bool) error {
	copiedRow := append([]string(nil), row...)
	copiedNulls := append([]bool(nil), rowNulls...)
	overhead := queryResultRowOverhead(copiedRow, copiedNulls)
	if err := reserveStatementMemory(resources, overhead); err != nil {
		return err
	}
	if _, err := acquireStatementStringsMode(resources, copiedRow, true); err != nil {
		releaseStatementMemory(resources, overhead)
		return err
	}
	prevRowsCap, prevNullsCap, prevAcquiredCap := cap(*rows), cap(*nulls), cap(*acquired)
	*acquired = append(*acquired, copiedRow...)
	*rows = append(*rows, copiedRow)
	*nulls = append(*nulls, copiedNulls)
	capDelta := queryResultSliceHeaderBytes(cap(*rows)-prevRowsCap, cap(*nulls)-prevNullsCap, cap(*acquired)-prevAcquiredCap)
	if err := reserveStatementMemory(resources, capDelta); err != nil {
		releaseStatementMemory(resources, overhead)
		return err
	}
	*reserved += overhead + capDelta
	return nil
}

func boundedMaterializedQueryResult(context *composedQueryContext, result *queryResult) (*queryResult, error) {
	result, err := materializeQueryResultContext(context, result)
	if err != nil {
		return nil, err
	}
	result.close()
	if err := observeQueryResultMemory(context, result); err != nil {
		return nil, err
	}
	return result, nil
}

func observeQueryResultMemory(context *composedQueryContext, result *queryResult) error {
	if context == nil || context.executor == nil || result == nil {
		return nil
	}
	release, err := acquireQueryResultMemory(context.executor.session.statementResources(), result.rows, result.nulls)
	if err != nil {
		return err
	}
	attachResultRelease(result, release)
	return nil
}

func parseSetQuery(context *composedQueryContext, query string) (setQuery, bool, error) {
	positions := topLevelSetOperations(query)
	if len(positions) == 0 {
		return setQuery{}, false, nil
	}
	body, order, limit, err := splitSetTail(query, positions[0])
	if err != nil {
		return setQuery{}, false, err
	}
	positions = topLevelSetOperations(body)
	parsed := setQuery{order: order, limit: limit, runtimeKey: composedSetRuntimeKey(context, body)}
	start := 0
	for _, position := range positions {
		term := strings.TrimSpace(body[start:position.start])
		if term == "" {
			return setQuery{}, false, sqlFailure{1064, "42000", "empty set-operation term"}
		}
		parsed.terms = append(parsed.terms, term)
		operation := position.operation
		operation.runtimeKey = queryexplanation.RuntimeOperatorKey(parsed.runtimeKey, "set_operation", len(parsed.operations))
		parsed.operations = append(parsed.operations, operation)
		start = position.end
	}
	parsed.terms = append(parsed.terms, strings.TrimSpace(body[start:]))
	return parsed, true, nil
}

func composedSetRuntimeKey(context *composedQueryContext, query string) string {
	if context != nil && context.runtimePrefix != "" {
		return queryexplanation.RuntimeOperatorKey(context.runtimePrefix, "set", 0)
	}
	return "set:" + strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(query)), " "))
}

type setOperationPosition struct {
	start, end int
	operation  setQueryOperation
}

func topLevelSetOperations(query string) []setOperationPosition {
	positions := make([]setOperationPosition, 0, 2)
	state := queryScanState{}
	queryLength := len(query)
	for index := 0; index < queryLength; index++ {
		index = state.advance(query, index)
		if state.depth != 0 || state.quote != 0 {
			continue
		}
		for _, keyword := range []string{"UNION", "INTERSECT", "EXCEPT"} {
			if !keywordAtIndex(query, index, keyword) {
				continue
			}
			end := index + len(keyword)
			all := false
			next := skipSQLSpace(query, end)
			if keywordAtIndex(query, next, "ALL") {
				all, end = true, next+len("ALL")
			} else if keywordAtIndex(query, next, "DISTINCT") {
				end = next + len("DISTINCT")
			}
			positions = append(positions, setOperationPosition{start: index, end: end, operation: setQueryOperation{kind: setOperationKind(strings.ToLower(keyword)), all: all}})
			index = end - 1
			break
		}
	}
	return positions
}

type queryScanState struct {
	depth int
	quote byte
}

func (state *queryScanState) advance(value string, index int) int {
	character := value[index]
	if state.quote != 0 {
		return state.advanceQuoted(value, index, character)
	}
	if isQueryQuote(character) {
		state.quote = character
		return index
	}
	state.advanceParenthesis(character)
	return index
}

func (state *queryScanState) advanceQuoted(value string, index int, character byte) int {
	if character == '\\' && state.quote != '`' && index+1 < len(value) {
		return index + 1
	}
	if character != state.quote {
		return index
	}
	if index+1 < len(value) && value[index+1] == state.quote {
		return index + 1
	}
	state.quote = 0
	return index
}

func isQueryQuote(character byte) bool {
	return isSQLQuote(character)
}

func (state *queryScanState) advanceParenthesis(character byte) {
	if character == '(' {
		state.depth++
		return
	}
	if character == ')' && state.depth > 0 {
		state.depth--
	}
}

func keywordAtIndex(value string, index int, keyword string) bool {
	if index < 0 || index+len(keyword) > len(value) || !strings.EqualFold(value[index:index+len(keyword)], keyword) {
		return false
	}
	return relationWordBoundary(value, index, len(keyword))
}

func skipSQLSpace(value string, index int) int {
	valueLength := len(value)
	for index < valueLength && isRelationSpace(value[index]) {
		index++
	}
	return index
}

func splitSetTail(query string, firstOperation setOperationPosition) (string, string, string, error) {
	orderAt, limitAt := topLevelKeywordAfter(query, "ORDER", firstOperation.end), topLevelKeywordAfter(query, "LIMIT", firstOperation.end)
	tailAt := firstNonNegative(orderAt, limitAt)
	if tailAt < 0 {
		return query, "", "", nil
	}
	body, tail := strings.TrimSpace(query[:tailAt]), strings.TrimSpace(query[tailAt:])
	if orderAt == tailAt {
		if !strings.HasPrefix(strings.ToLower(tail), "order by ") {
			return "", "", "", sqlFailure{1064, "42000", "ORDER requires BY"}
		}
		rest := strings.TrimSpace(tail[len("ORDER BY "):])
		limit := keywordAt(rest, "limit")
		if limit < 0 {
			return body, rest, "", nil
		}
		return body, strings.TrimSpace(rest[:limit]), strings.TrimSpace(rest[limit+len("limit"):]), nil
	}
	return body, "", strings.TrimSpace(tail[len("LIMIT "):]), nil
}

func topLevelKeywordAfter(value, keyword string, after int) int {
	state := queryScanState{}
	valueLength := len(value)
	for index := 0; index < valueLength; index++ {
		index = state.advance(value, index)
		if index < after || state.depth != 0 || state.quote != 0 {
			continue
		}
		if keywordAtIndex(value, index, keyword) {
			return index
		}
	}
	return -1
}

func firstNonNegative(left, right int) int {
	if left < 0 {
		return right
	}
	if right < 0 || left < right {
		return left
	}
	return right
}

func releaseQueryResult(result *queryResult) {
	if result != nil {
		result.close()
		result.rows, result.nulls = nil, nil
	}
}

func closeQueryResults(results []*queryResult) {
	for index, result := range results {
		releaseQueryResult(result)
		results[index] = nil
	}
}

func executeSetQuery(context *composedQueryContext, query setQuery, outer *outerRelationScope) (*queryResult, error) {
	results := make([]*queryResult, len(query.terms))
	defer closeQueryResults(results)
	for index, term := range query.terms {
		result, err := executeComposedSelect(setTermContext(context, query.runtimeKey, index), term, outer)
		if err != nil {
			return nil, err
		}
		results[index], err = materializeQueryResultContext(context, result)
		if err != nil {
			return nil, err
		}
	}
	result, err := reduceSetResults(context, append([]*queryResult(nil), results...), append([]setQueryOperation(nil), query.operations...))
	closeQueryResults(results)
	if err != nil {
		return nil, err
	}
	if err := finishSetQuery(context, query, result); err != nil {
		releaseQueryResult(result)
		return nil, err
	}
	return result, nil
}

func finishSetQuery(context *composedQueryContext, query setQuery, result *queryResult) error {
	started := time.Now()
	inputRows := len(result.rows)
	if err := orderSetResult(result, query.order); err != nil {
		return err
	}
	if strings.TrimSpace(query.order) != "" {
		recordSetStage(context, query.runtimeKey, "sort", inputRows, len(result.rows), queryResultMemory(result.rows, result.nulls), time.Since(started))
	}
	limit, err := parseRelationalLimit(query.limit)
	if err != nil {
		return err
	}
	if !limit.present {
		return nil
	}
	started, inputRows = time.Now(), len(result.rows)
	applySetLimit(result, limit)
	recordSetStage(context, query.runtimeKey, "limit", inputRows, len(result.rows), queryResultMemory(result.rows, result.nulls), time.Since(started))
	result.close()
	return observeQueryResultMemory(context, result)
}

func setTermContext(context *composedQueryContext, runtimeKey string, index int) *composedQueryContext {
	return context.withRuntimePrefix(queryexplanation.RuntimeOperatorKey(runtimeKey, "set_term", index))
}

func reduceSetResults(context *composedQueryContext, results []*queryResult, operations []setQueryOperation) (*queryResult, error) {
	defer closeQueryResults(results)
	var err error
	operationCount := len(operations)
	for index := 0; index < operationCount; {
		if operations[index].kind != setIntersect {
			index++
			continue
		}
		if err := validateSetArity(results[index], results[index+1]); err != nil {
			return nil, err
		}
		started := time.Now()
		left, right := results[index], results[index+1]
		out, err := applySetOperation(context, left, right, operations[index])
		if err != nil {
			return nil, err
		}
		recordSetOperation(context, operations[index], left, right, out, time.Since(started))
		releaseQueryResult(left)
		releaseQueryResult(right)
		results[index] = out
		results, operations = removeSetRightInput(results, operations, index)
		operationCount--
	}
	result := results[0]
	results[0] = nil
	for index, operation := range operations {
		if err := validateSetArity(result, results[index+1]); err != nil {
			releaseQueryResult(result)
			return nil, err
		}
		started := time.Now()
		left, right := result, results[index+1]
		result, err = applySetOperation(context, left, right, operation)
		if err != nil {
			releaseQueryResult(left)
			return nil, err
		}
		recordSetOperation(context, operation, left, right, result, time.Since(started))
		releaseQueryResult(left)
		releaseQueryResult(right)
		results[index+1] = nil
	}
	return result, nil
}

func recordSetOperation(context *composedQueryContext, operation setQueryOperation, left, right, result *queryResult, elapsed time.Duration) {
	if context == nil || context.executor == nil || context.executor.session == nil || result == nil {
		return
	}
	recordSetStage(context, operation.runtimeKey, "", len(left.rows)+len(right.rows), len(result.rows), queryResultMemory(result.rows, result.nulls), elapsed)
}

func recordSetStage(context *composedQueryContext, key, kind string, inputRows, outputRows, memory int, elapsed time.Duration) {
	if context == nil || context.executor == nil || context.executor.session == nil {
		return
	}
	if kind != "" {
		key = queryexplanation.RuntimeOperatorKey(key, kind, 0)
	}
	metrics := context.executor.recorder
	metrics.RecordOperator(metrics.OperatorID(key), inputRows, outputRows, 0, 0, 0, memory, elapsed)
}

func removeSetRightInput(results []*queryResult, operations []setQueryOperation, index int) ([]*queryResult, []setQueryOperation) {
	results = append(results[:index+1], results[index+2:]...)
	operations = append(operations[:index], operations[index+1:]...)
	return results, operations
}

func validateSetArity(left, right *queryResult) error {
	if len(left.columns) != len(right.columns) {
		return sqlFailure{1222, "21000", "used SELECT statements have a different number of columns"}
	}
	return nil
}

type setResultBuilder struct {
	resources *statementResources
	rows      [][]string
	nulls     [][]bool
	acquired  []string
	reserved  int64
}

func newSetResultBuilder(context *composedQueryContext) *setResultBuilder {
	var resources *statementResources
	if context != nil && context.executor != nil {
		resources = context.executor.session.statementResources()
	}
	return &setResultBuilder{resources: resources}
}

func (b *setResultBuilder) appendRow(row []string, rowNulls []bool) error {
	return appendMaterializedRow(b.resources, &b.acquired, &b.reserved, &b.rows, &b.nulls, row, rowNulls)
}

func (b *setResultBuilder) release() {
	releaseStatementStrings(b.resources, b.acquired)
	releaseStatementMemory(b.resources, b.reserved)
	b.acquired, b.reserved, b.rows, b.nulls = nil, 0, nil, nil
}

func (b *setResultBuilder) build(columns []string, metadata []columnMetadata) *queryResult {
	result := &queryResult{columns: columns, rows: b.rows, nulls: b.nulls, metadata: metadata}
	b.rows, b.nulls = nil, nil
	if b.resources != nil {
		result.release = b.release
	}
	return result
}

func applySetOperation(context *composedQueryContext, left, right *queryResult, operation setQueryOperation) (*queryResult, error) {
	metadata, err := reconcileSetMetadata(left, right)
	if err != nil {
		return nil, err
	}
	builder := newSetResultBuilder(context)
	switch operation.kind {
	case setUnion:
		err = buildUnionRows(builder, left, right, metadata, operation.all)
	case setIntersect:
		err = selectSetRows(builder, left, right, metadata, operation.all, true)
	case setExcept:
		err = selectSetRows(builder, left, right, metadata, operation.all, false)
	}
	if err != nil {
		builder.release()
		return nil, err
	}
	return builder.build(append([]string(nil), left.columns...), metadata), nil
}

func buildUnionRows(builder *setResultBuilder, left, right *queryResult, metadata []columnMetadata, all bool) error {
	if all {
		if err := appendResultRows(builder, left, metadata); err != nil {
			return err
		}
		return appendResultRows(builder, right, metadata)
	}
	seen := newSetRowIndex(builder.resources, metadata)
	defer seen.release()
	if err := appendDistinctResultRows(builder, left, metadata, seen); err != nil {
		return err
	}
	return appendDistinctResultRows(builder, right, metadata, seen)
}

func reconcileSetMetadata(left, right *queryResult) ([]columnMetadata, error) {
	metadata := make([]columnMetadata, len(left.columns))
	for index, name := range left.columns {
		leftColumn := resultColumnDefinition(name, index, left.metadata)
		rightColumn := resultColumnDefinition(right.columns[index], index, right.metadata)
		common, err := commonSetColumnMetadata(leftColumn, rightColumn)
		if err != nil {
			return nil, err
		}
		metadata[index] = common
	}
	return metadata, nil
}

func commonSetColumnMetadata(left, right columnMetadata) (columnMetadata, error) {
	result := left
	result = reconcileSetDimensions(result, right)
	if left.typ == mysqlTypeNull {
		return rightSetMetadata(result, right), nil
	}
	if right.typ == mysqlTypeNull {
		return result, nil
	}
	return compatibleSetMetadata(result, left, right)
}

func compatibleSetMetadata(result, left, right columnMetadata) (columnMetadata, error) {
	if isNumericWireType(left.typ) && isNumericWireType(right.typ) {
		return compatibleNumericSetMetadata(result, left, right)
	}
	if isCharacterWireType(left.typ) && isCharacterWireType(right.typ) {
		return compatibleCharacterSetMetadata(result, left, right)
	}
	if dateAndDatetime(left.typ, right.typ) {
		result.typ = mysqlTypeDatetime
		return result, nil
	}
	if left.typ == right.typ {
		return result, nil
	}
	return columnMetadata{}, strictConversionError()
}

func compatibleNumericSetMetadata(result, left, right columnMetadata) (columnMetadata, error) {
	if isApproximateWireType(left.typ) != isApproximateWireType(right.typ) || left.flags&mysqlUnsignedFlag != right.flags&mysqlUnsignedFlag {
		return columnMetadata{}, strictConversionError()
	}
	return numericSetMetadata(result, left, right), nil
}

func compatibleCharacterSetMetadata(result, left, right columnMetadata) (columnMetadata, error) {
	leftCoercibility := setCollationCoercibility(left)
	rightCoercibility := setCollationCoercibility(right)
	if left.characterSet == right.characterSet {
		result = characterSetMetadata(result, left.characterSet)
		result.coercibility = min(leftCoercibility, rightCoercibility)
		return result, nil
	}
	if left.characterSet == mysqlCharsetBinary || right.characterSet == mysqlCharsetBinary {
		return columnMetadata{}, strictConversionError()
	}
	if leftCoercibility < rightCoercibility {
		result = characterSetMetadata(result, left.characterSet)
		result.coercibility = leftCoercibility
		return result, nil
	}
	if rightCoercibility < leftCoercibility {
		result = characterSetMetadata(result, right.characterSet)
		result.coercibility = rightCoercibility
		return result, nil
	}
	return columnMetadata{}, strictConversionError()
}

func setCollationCoercibility(metadata columnMetadata) byte {
	if metadata.coercibility != 0 {
		return metadata.coercibility
	}
	if metadata.table != "" {
		return 2
	}
	return 4
}

func dateAndDatetime(left, right byte) bool {
	return left == mysqlTypeDate && right == mysqlTypeDatetime || left == mysqlTypeDatetime && right == mysqlTypeDate
}

func reconcileSetDimensions(result, right columnMetadata) columnMetadata {
	result.length = max(result.length, right.length)
	result.decimals = max(result.decimals, right.decimals)
	if right.flags&mysqlNotNullFlag == 0 || right.typ == mysqlTypeNull || result.typ == mysqlTypeNull {
		result.flags &^= mysqlNotNullFlag
	}
	return result
}

func rightSetMetadata(leftIdentity, right columnMetadata) columnMetadata {
	name, originalName := leftIdentity.name, leftIdentity.originalName
	right.name, right.originalName = name, originalName
	right.flags &^= mysqlNotNullFlag
	return right
}

func numericSetMetadata(result, left, right columnMetadata) columnMetadata {
	result.characterSet, result.flags = mysqlCharsetBinary, result.flags|mysqlBinaryFlag
	if left.flags&mysqlUnsignedFlag == 0 || right.flags&mysqlUnsignedFlag == 0 {
		result.flags &^= mysqlUnsignedFlag
	}
	if isApproximateWireType(left.typ) || isApproximateWireType(right.typ) {
		result.typ, result.length, result.decimals = mysqlTypeDouble, 22, 0
		return result
	}
	if left.typ == mysqlTypeNewDecimal || right.typ == mysqlTypeNewDecimal {
		result.typ = mysqlTypeNewDecimal
		return result
	}
	result.typ, result.length, result.decimals = mysqlTypeLongLong, max(uint32(20), result.length), 0
	return result
}

func characterSetMetadata(result columnMetadata, characterSet uint16) columnMetadata {
	result.typ = mysqlTypeVarString
	if characterSet == mysqlCharsetBinary {
		result.characterSet, result.flags = mysqlCharsetBinary, result.flags|mysqlBinaryFlag
		return result
	}
	if characterSet == mysqlCharsetUTF8MB4Bin {
		result.characterSet = mysqlCharsetUTF8MB4Bin
		return result
	}
	result.characterSet = mysqlCharsetUTF8MB40900AICI
	return result
}

func isApproximateWireType(typ byte) bool { return typ == mysqlTypeFloat || typ == mysqlTypeDouble }

func isCharacterWireType(typ byte) bool {
	switch typ {
	case mysqlTypeVarchar, mysqlTypeVarString, mysqlTypeString, mysqlTypeBlob, mysqlTypeTinyBlob, mysqlTypeMediumBlob, mysqlTypeLongBlob:
		return true
	default:
		return false
	}
}

func appendResultRows(builder *setResultBuilder, source *queryResult, metadata []columnMetadata) error {
	for index, row := range source.rows {
		nulls := resultNullRow(source, index)
		if err := builder.appendRow(normalizeSetRow(row, nulls, metadata), nulls); err != nil {
			return err
		}
	}
	return nil
}

type setRowBucketEntry struct {
	rowIndex int
	count    int
}

type setRowIndex struct {
	resources *statementResources
	metadata  []columnMetadata
	buckets   map[uint64][]setRowBucketEntry
	reserved  int64
}

func newSetRowIndex(resources *statementResources, metadata []columnMetadata) *setRowIndex {
	return &setRowIndex{resources: resources, metadata: metadata, buckets: make(map[uint64][]setRowBucketEntry)}
}

func (idx *setRowIndex) release() {
	releaseStatementMemory(idx.resources, idx.reserved)
	idx.buckets, idx.reserved = nil, 0
}

func (idx *setRowIndex) find(rows [][]string, nulls [][]bool, hash uint64, row []string, rowNulls []bool) int {
	bucket := idx.buckets[hash]
	for pos, entry := range bucket {
		if setRowsEqual(rows[entry.rowIndex], rowNullsAt(nulls, entry.rowIndex), row, rowNulls, idx.metadata) {
			return pos
		}
	}
	return -1
}

func (idx *setRowIndex) incrementOrAdd(rows [][]string, nulls [][]bool, rowIndex int, row []string, rowNulls []bool) error {
	hash := setRowHash(row, rowNulls, idx.metadata)
	if pos := idx.find(rows, nulls, hash, row, rowNulls); pos >= 0 {
		idx.buckets[hash][pos].count++
		return nil
	}
	return idx.appendEntry(hash, setRowBucketEntry{rowIndex: rowIndex, count: 1})
}

func (idx *setRowIndex) appendEntry(hash uint64, entry setRowBucketEntry) error {
	bucket, found := idx.buckets[hash]
	prevCap := cap(bucket)
	bucket = append(bucket, entry)
	delta := bucketSliceDeltaBytes(found, prevCap, cap(bucket), unsafe.Sizeof(uint64(0)), unsafe.Sizeof([]setRowBucketEntry{}), unsafe.Sizeof(setRowBucketEntry{}))
	if err := reserveStatementMemory(idx.resources, delta); err != nil {
		return err
	}
	idx.reserved += delta
	idx.buckets[hash] = bucket
	return nil
}

func (idx *setRowIndex) consume(rows [][]string, nulls [][]bool, hash uint64, row []string, rowNulls []bool, decrement bool) bool {
	pos := idx.find(rows, nulls, hash, row, rowNulls)
	if pos < 0 || idx.buckets[hash][pos].count <= 0 {
		return false
	}
	if decrement {
		idx.buckets[hash][pos].count--
	}
	return true
}

func rowNullsAt(nulls [][]bool, index int) []bool {
	if index < 0 || index >= len(nulls) {
		return nil
	}
	return nulls[index]
}

func setRowHash(row []string, nulls []bool, metadata []columnMetadata) uint64 {
	hasher := fnv.New64a()
	var lengthBuf [20]byte
	for index, value := range row {
		if index < len(nulls) && nulls[index] {
			_, _ = hasher.Write([]byte{'N', ';'})
			continue
		}
		key := setComparisonKey(value, metadata[index])
		_, _ = hasher.Write(strconv.AppendInt(lengthBuf[:0], int64(len(key)), 10))
		_, _ = hasher.Write([]byte{':'})
		_, _ = hasher.Write([]byte(key))
		_, _ = hasher.Write([]byte{';'})
	}
	return hasher.Sum64()
}

func setRowsEqual(leftRow []string, leftNulls []bool, rightRow []string, rightNulls []bool, metadata []columnMetadata) bool {
	if len(leftRow) != len(rightRow) {
		return false
	}
	for index, leftValue := range leftRow {
		leftNull := index < len(leftNulls) && leftNulls[index]
		rightNull := index < len(rightNulls) && rightNulls[index]
		if leftNull != rightNull {
			return false
		}
		if leftNull {
			continue
		}
		if setComparisonKey(leftValue, metadata[index]) != setComparisonKey(rightRow[index], metadata[index]) {
			return false
		}
	}
	return true
}

func appendDistinctResultRows(builder *setResultBuilder, source *queryResult, metadata []columnMetadata, seen *setRowIndex) error {
	for index, row := range source.rows {
		nulls := resultNullRow(source, index)
		normalized := normalizeSetRow(row, nulls, metadata)
		hash := setRowHash(normalized, nulls, metadata)
		if seen.find(builder.rows, builder.nulls, hash, normalized, nulls) >= 0 {
			continue
		}
		if err := builder.appendRow(normalized, nulls); err != nil {
			return err
		}
		if err := seen.appendEntry(hash, setRowBucketEntry{rowIndex: len(builder.rows) - 1, count: 1}); err != nil {
			return err
		}
	}
	return nil
}

func normalizeSetRow(row []string, nulls []bool, metadata []columnMetadata) []string {
	normalized := append([]string(nil), row...)
	for index := range normalized {
		if index < len(nulls) && nulls[index] {
			continue
		}
		normalized[index] = normalizeSetValue(normalized[index], metadata[index])
	}
	return normalized
}

func normalizeSetValue(raw string, metadata columnMetadata) string {
	if metadata.typ == mysqlTypeDatetime && len(raw) == len("2000-01-01") {
		return raw + " 00:00:00"
	}
	if !isNumericWireType(metadata.typ) {
		return raw
	}
	value, err := evaluateScalar(raw)
	if err != nil {
		return raw
	}
	if metadata.typ == mysqlTypeDouble {
		return renderDouble(toFloat(value))
	}
	if metadata.typ == mysqlTypeNewDecimal {
		decimal := toDecimal(value)
		if int(metadata.decimals) >= decimal.scale {
			decimal = decimalValue{unscaled: decimal.rescaled(int(metadata.decimals)), scale: int(metadata.decimals)}
		}
		return decimal.renderDecimal()
	}
	return value.render()
}

func resultNullRow(result *queryResult, index int) []bool {
	if index >= len(result.nulls) {
		return make([]bool, len(result.columns))
	}
	return append([]bool(nil), result.nulls[index]...)
}

func selectSetRows(builder *setResultBuilder, left, right *queryResult, metadata []columnMetadata, all, intersection bool) error {
	rightIndex := newSetRowIndex(builder.resources, metadata)
	defer rightIndex.release()
	for index, row := range right.rows {
		if err := rightIndex.incrementOrAdd(right.rows, right.nulls, index, row, resultNullRow(right, index)); err != nil {
			return err
		}
	}
	emitted := newSetRowIndex(builder.resources, metadata)
	defer emitted.release()
	for index, row := range left.rows {
		nulls := resultNullRow(left, index)
		hash := setRowHash(row, nulls, metadata)
		match := rightIndex.consume(right.rows, right.nulls, hash, row, nulls, all)
		if !shouldEmitSetRow(left, emitted, hash, row, nulls, match, all, intersection) {
			continue
		}
		if err := builder.appendRow(normalizeSetRow(row, nulls, metadata), nulls); err != nil {
			return err
		}
		if !all {
			if err := emitted.appendEntry(hash, setRowBucketEntry{rowIndex: index, count: 1}); err != nil {
				return err
			}
		}
	}
	return nil
}

func shouldEmitSetRow(left *queryResult, emitted *setRowIndex, hash uint64, row []string, nulls []bool, match, all, intersection bool) bool {
	if all {
		return match == intersection
	}
	return match == intersection && emitted.find(left.rows, left.nulls, hash, row, nulls) < 0
}

func setComparisonKey(value string, metadata columnMetadata) string {
	if isNumericWireType(metadata.typ) {
		normalized := normalizeSetValue(value, metadata)
		if metadata.typ == mysqlTypeNewDecimal {
			decimal, ok := parseDecimalText(normalized)
			if ok {
				for decimal.scale > 0 {
					quotient, remainder := new(big.Int), new(big.Int)
					quotient.QuoRem(decimal.unscaled, big.NewInt(10), remainder)
					if remainder.Sign() != 0 {
						break
					}
					decimal.unscaled, decimal.scale = quotient, decimal.scale-1
				}
				return decimal.renderDecimal()
			}
		}
		return normalized
	}
	if isCharacterWireType(metadata.typ) {
		if metadata.characterSet == mysqlCharsetBinary {
			return value
		}
		characterType := defaultStringType
		if metadata.characterSet == mysqlCharsetUTF8MB4Bin {
			characterType.collation = collationBin
		}
		return characterComparisonKey(characterType, value)
	}
	return value
}

func orderSetResult(result *queryResult, orderText string) error {
	if strings.TrimSpace(orderText) == "" {
		return nil
	}
	type setOrder struct {
		column    int
		direction string
	}
	orders := make([]setOrder, 0)
	for _, item := range splitCSV(orderText) {
		expression, direction := splitOrderDirection(item)
		column, err := setOrderColumn(expression, result.columns)
		if err != nil {
			return err
		}
		orders = append(orders, setOrder{column: column, direction: direction})
	}
	permutation := make([]int, len(result.rows))
	for index := range permutation {
		permutation[index] = index
	}
	sort.SliceStable(permutation, func(left, right int) bool {
		for _, order := range orders {
			comparison := compareSetValues(result, permutation[left], permutation[right], order.column)
			if comparison == 0 {
				continue
			}
			return orderedBefore(comparison, order.direction)
		}
		return false
	})
	reorderSetResult(result, permutation)
	return nil
}

func reorderSetResult(result *queryResult, permutation []int) {
	if len(result.nulls) < len(result.rows) {
		columnCount := len(result.columns)
		extra := make([][]bool, len(result.rows)-len(result.nulls))
		for i := range extra {
			extra[i] = make([]bool, columnCount)
		}
		result.nulls = append(result.nulls, extra...)
	}
	for start := range permutation {
		if permutation[start] < 0 || permutation[start] == start {
			continue
		}
		applyPermutationCycle(result, permutation, start)
	}
}

func applyPermutationCycle(result *queryResult, permutation []int, start int) {
	row, rowNulls := result.rows[start], result.nulls[start]
	current := start
	for {
		next := permutation[current]
		permutation[current] = -1
		if next == start {
			result.rows[current], result.nulls[current] = row, rowNulls
			return
		}
		result.rows[current], result.nulls[current] = result.rows[next], result.nulls[next]
		current = next
	}
}

func setOrderColumn(expression string, columns []string) (int, error) {
	if ordinal, err := strconv.Atoi(expression); err == nil {
		if ordinal > 0 && ordinal <= len(columns) {
			return ordinal - 1, nil
		}
		return 0, errUnknownColumn(expression, "order clause")
	}
	found := -1
	for index, name := range columns {
		if identifiersEqual(name, expression) {
			if found >= 0 {
				return 0, sqlFailure{1052, "23000", "Column '" + expression + "' in order clause is ambiguous"}
			}
			found = index
		}
	}
	if found < 0 {
		return 0, errUnknownColumn(expression, "order clause")
	}
	return found, nil
}

func compareSetValues(result *queryResult, left, right, column int) int {
	leftNull := resultValueIsNull(left, column, result.nulls)
	rightNull := resultValueIsNull(right, column, result.nulls)
	if leftNull || rightNull {
		if leftNull == rightNull {
			return 0
		}
		if leftNull {
			return -1
		}
		return 1
	}
	return compareNonNullSetValues(result, left, right, column)
}

func compareNonNullSetValues(result *queryResult, left, right, column int) int {
	metadata := resultColumnDefinition(result.columns[column], column, result.metadata)
	leftValue, leftErr := decodeResultValue(result.rows[left][column], metadata)
	rightValue, rightErr := decodeResultValue(result.rows[right][column], metadata)
	if leftErr == nil && rightErr == nil {
		if leftValue.kind == valueString && rightValue.kind == valueString {
			return strings.Compare(setComparisonKey(leftValue.s, metadata), setComparisonKey(rightValue.s, metadata))
		}
		if comparison, err := compareOperands(leftValue, rightValue); err == nil {
			return comparison
		}
	}
	return strings.Compare(result.rows[left][column], result.rows[right][column])
}

func applySetLimit(result *queryResult, limit relationalLimit) {
	if !limit.present {
		return
	}
	start := min(limit.offset, len(result.rows))
	end := min(start+limit.count, len(result.rows))
	kept := end - start
	rows := make([][]string, kept)
	copy(rows, result.rows[start:end])
	nulls := make([][]bool, kept)
	copy(nulls, result.nulls[start:end])
	clear(result.rows)
	clear(result.nulls)
	result.rows, result.nulls = rows, nulls
}

func stripWholeQueryParentheses(query string) string {
	for strings.HasPrefix(query, "(") {
		close, ok := matchingParenthesis(query, 0)
		if !ok || close != len(query)-1 {
			return query
		}
		query = strings.TrimSpace(query[1:close])
	}
	return query
}

func isComposedSelectStatement(query string) bool {
	query = strings.TrimSpace(query)
	if strings.HasPrefix(query, "(") && len(topLevelSetOperations(query)) > 0 {
		return true
	}
	query = stripWholeQueryParentheses(query)
	lower := strings.ToLower(query)
	return strings.HasPrefix(lower, "select ") || strings.HasPrefix(lower, "with ")
}

func scalarSubquerySQL(expression string) (string, bool) {
	expression = strings.TrimSpace(expression)
	if !strings.HasPrefix(expression, "(") {
		return "", false
	}
	close, ok := matchingParenthesis(expression, 0)
	if !ok || close != len(expression)-1 {
		return "", false
	}
	query := strings.TrimSpace(expression[1:close])
	lower := strings.ToLower(query)
	return query, strings.HasPrefix(lower, "select ") || strings.HasPrefix(lower, "with ")
}

func isScalarSubqueryExpression(expression string) bool {
	_, ok := scalarSubquerySQL(expression)
	return ok
}

func queryResultTable(name string, result *queryResult, offset int) (catalog.Table, error) {
	result, err := materializeQueryResult(result)
	if err != nil {
		return catalog.Table{}, err
	}
	definitions := make([]columnMetadata, len(result.columns))
	for index, column := range result.columns {
		definitions[index] = resultColumnDefinition(column, index, result.metadata)
	}
	table := catalog.Table{Name: name, Columns: append([]string(nil), result.columns...), Rows: make([][]string, len(result.rows)), ColumnTypes: make([]string, len(result.columns))}
	for index, row := range result.rows {
		table.Rows[index] = append([]string(nil), row...)
		for column := range table.Columns {
			if resultValueIsNull(index, column, result.nulls) {
				table.Rows[index][column] = storedSQLNullValue
			}
		}
	}
	for index, column := range result.columns {
		table.ColumnTypes[index] = metadataTypeName(resultColumnDefinition(column, index, result.metadata))
	}
	unrenderTimestampRows(table.Rows, definitions, offset)
	return table, nil
}

func unrenderTimestampRows(rows [][]string, definitions []columnMetadata, offset int) {
	if offset == 0 {
		return
	}
	for column, definition := range definitions {
		if definition.typ != mysqlTypeTimestamp {
			continue
		}
		for row := range rows {
			if rows[row][column] == storedSQLNullValue {
				continue
			}
			if converted, err := renderTimestampFixedOffset(rows[row][column], -offset, int(definition.decimals)); err == nil {
				rows[row][column] = converted
			}
		}
	}
}

var composedWireTypeNames = map[byte]string{
	mysqlTypeTiny:       "TINYINT",
	mysqlTypeShort:      "SMALLINT",
	mysqlTypeLong:       "INT",
	mysqlTypeInt24:      "INT",
	mysqlTypeLongLong:   "BIGINT",
	mysqlTypeFloat:      "FLOAT",
	mysqlTypeDouble:     "DOUBLE",
	mysqlTypeDate:       "DATE",
	mysqlTypeDatetime:   "DATETIME",
	mysqlTypeTimestamp:  "TIMESTAMP",
	mysqlTypeTime:       "TIME",
	mysqlTypeYear:       "YEAR",
	mysqlTypeBit:        "BIT(64)",
	mysqlTypeBlob:       "BLOB",
	mysqlTypeTinyBlob:   "BLOB",
	mysqlTypeMediumBlob: "BLOB",
	mysqlTypeLongBlob:   "BLOB",
}

func metadataTypeName(metadata columnMetadata) string {
	if metadata.typ == mysqlTypeNewDecimal {
		return "DECIMAL(65," + strconv.Itoa(int(metadata.decimals)) + ")"
	}
	if name, found := composedWireTypeNames[metadata.typ]; found {
		if metadata.flags&mysqlUnsignedFlag != 0 && isNumericWireType(metadata.typ) {
			name += " UNSIGNED"
		}
		return name
	}
	length := metadata.length
	if length == 0 {
		length = 255
	}
	if metadata.characterSet == mysqlCharsetBinary {
		return "VARBINARY(" + strconv.FormatUint(uint64(length), 10) + ")"
	}
	length = max(uint32(1), length/4)
	typeName := "VARCHAR(" + strconv.FormatUint(uint64(length), 10) + ")"
	if metadata.characterSet == mysqlCharsetUTF8MB4Bin {
		typeName += " COLLATE utf8mb4_bin"
	}
	return typeName
}
