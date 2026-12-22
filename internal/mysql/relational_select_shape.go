package mysql

import (
	"hash/fnv"
	"sort"
	"strconv"
	"strings"
	"time"
	"unsafe"
)

func parseRelationalProjection(text string, columns []relationColumn, context *composedQueryContext, outer *outerRelationScope) ([]relationalProjection, bool, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, false, sqlFailure{1064, "42000", "empty SELECT list"}
	}
	if text == "*" {
		projections := projectionsForColumns(columns)
		return projections, len(projections) == len(columns), nil
	}
	projections, err := parseProjectionItems(text, columns, context, outer)
	if err != nil {
		return nil, false, err
	}
	return projections, false, nil
}

func parseProjectionItems(text string, columns []relationColumn, context *composedQueryContext, outer *outerRelationScope) ([]relationalProjection, error) {
	projections := make([]relationalProjection, 0)
	for _, item := range splitCSV(text) {
		parsed, err := parseProjectionItem(item, columns, context, outer)
		if err != nil {
			return nil, err
		}
		projections = append(projections, parsed...)
	}
	if len(projections) == 0 {
		return nil, sqlFailure{1064, "42000", "empty SELECT list"}
	}
	return projections, nil
}

func parseProjectionItem(item string, columns []relationColumn, context *composedQueryContext, outer *outerRelationScope) ([]relationalProjection, error) {
	expression, alias, err := splitProjectionAlias(item)
	if err != nil {
		return nil, err
	}
	if strings.HasSuffix(strings.TrimSpace(expression), ".*") {
		return wildcardProjections(expression, columns)
	}
	if query, ok := scalarSubquerySQL(expression); ok {
		return subqueryProjection(query, expression, alias, columns, context, outer)
	}
	if projection, found, err := parseAnyWindowProjection(expression, alias, columns); found {
		return projection, err
	}
	if projection, found, err := parseAggregateProjection(expression, alias, columns); found {
		return projection, err
	}
	if column, resolveErr := resolveRelationColumn(expression, columns); resolveErr == nil {
		projection := relationProjection(column, alias)
		projection.expression = expression
		return []relationalProjection{projection}, nil
	}
	if projection, scalarErr := scalarProjection(expression, alias); scalarErr == nil {
		return projection, nil
	}
	return computedProjection(expression, alias, columns, outer, projectionSession(context))
}

func projectionSession(context *composedQueryContext) *session {
	if context == nil || context.executor == nil {
		return nil
	}
	return context.executor.session
}

func parseAnyWindowProjection(expression, alias string, columns []relationColumn) ([]relationalProjection, bool, error) {
	if projection, found, err := parseWindowProjection(expression, alias, columns); found {
		return projection, true, err
	}
	return parseComposedWindowProjection(expression, alias, columns)
}

func subqueryProjection(query, expression, alias string, columns []relationColumn, context *composedQueryContext, outer *outerRelationScope) ([]relationalProjection, error) {
	scope := &outerRelationScope{columns: columns, row: sampleRelationRow(columns), parent: outer}
	result, err := describeComposedSelect(context, query, scope)
	if err != nil {
		return nil, err
	}
	if len(result.columns) != 1 {
		return nil, sqlFailure{1241, "21000", "operand should contain 1 column"}
	}
	metadata := resultColumnDefinition(result.columns[0], 0, result.metadata)
	correlated := composedQueryIsCorrelated(context, query, scope)
	name := expression
	if alias != "" {
		name = alias
	}
	metadata.name = name
	metadata.flags &^= mysqlNotNullFlag
	return []relationalProjection{{
		expression: expression, name: name, alias: alias, column: -1,
		subquery: query, context: context, metadata: metadata, scalar: !correlated,
	}}, nil
}

func wildcardProjections(expression string, columns []relationColumn) ([]relationalProjection, error) {
	trimmed := strings.TrimSpace(expression)
	qualifier, valid := singleIdentifier(strings.TrimSpace(trimmed[:len(trimmed)-2]))
	if !valid {
		return nil, sqlFailure{1146, "42S02", "unknown table '" + expression + "'"}
	}
	projections := make([]relationalProjection, 0)
	for index, column := range columns {
		if identifiersEqual(column.qualifier, qualifier) {
			projections = append(projections, relationProjection(index, ""))
		}
	}
	if len(projections) == 0 {
		return nil, sqlFailure{1146, "42S02", "unknown table '" + qualifier + "'"}
	}
	return projections, nil
}

func scalarProjection(expression, alias string) ([]relationalProjection, error) {
	value, _, metadata, scalarErr := scalarColumnValue(expression)
	if scalarErr != nil {
		return nil, scalarErr
	}
	name := expression
	if alias != "" {
		name = alias
		metadata.originalName = metadata.name
	}
	metadata.name = name
	return []relationalProjection{{
		expression: expression, name: name, alias: alias, column: -1,
		scalar: true, value: value, metadata: metadata,
	}}, nil
}

func computedProjection(expression, alias string, columns []relationColumn, outer *outerRelationScope, session *session) ([]relationalProjection, error) {
	metadata, err := relationExpressionMetadataContext(expression, columns, outer, session)
	if err != nil {
		return nil, unknownColumnInClause(err, "field list")
	}
	name := expression
	if alias != "" {
		name = alias
	}
	metadata.name = name
	return []relationalProjection{{
		expression: expression, name: name, alias: alias, column: -1,
		computed: true, metadata: metadata, outer: outer,
	}}, nil
}

func projectionsForColumns(columns []relationColumn) []relationalProjection {
	projections := make([]relationalProjection, 0, len(columns))
	for index := range columns {
		if columns[index].hidden {
			continue
		}
		projections = append(projections, relationProjection(index, ""))
	}
	return projections
}

func relationProjection(column int, alias string) relationalProjection {
	return relationalProjection{column: column, alias: alias}
}

func splitProjectionAlias(item string) (string, string, error) {
	item = strings.TrimSpace(item)
	if item == "" {
		return "", "", sqlFailure{1064, "42000", "empty SELECT projection"}
	}
	if found, expression, alias := splitRelationKeywordOnce(item, "AS"); found {
		name, valid := singleIdentifier(alias)
		if !valid {
			return "", "", sqlFailure{1064, "42000", "invalid SELECT alias"}
		}
		if err := validateIdentifierLength(name); err != nil {
			return "", "", err
		}
		return strings.TrimSpace(expression), name, nil
	}
	return item, "", nil
}

func (p relationalProjection) resolveName(columns []relationColumn) relationalProjection {
	if p.scalar || p.computed || p.subquery != "" || p.aggregate != nil || p.window != nil {
		return p
	}
	column := columns[p.column]
	name := column.name
	if p.alias != "" {
		name = p.alias
	}
	metadata := column.metadata
	metadata.name = name
	p.name, p.metadata = name, metadata
	return p
}

func (p *relationalSelectPlan) projectRow(row relationRow) (relationalResultRow, error) {
	result := relationalResultRow{
		values: make([]string, len(p.projection)), nulls: make([]bool, len(p.projection)),
		source: row, projections: make([]exprValue, len(p.projection)), orders: make([]exprValue, len(p.order)),
	}
	if err := p.projectValues(row, &result); err != nil {
		return relationalResultRow{}, err
	}
	if err := p.projectOrderValues(row, &result); err != nil {
		return relationalResultRow{}, err
	}
	return result, nil
}

func (p *relationalSelectPlan) projectValues(row relationRow, result *relationalResultRow) error {
	for index, projection := range p.projection {
		projection = projection.resolveName(p.source.columns)
		p.projection[index] = projection
		value, err := p.projectionValue(projection, row)
		if err != nil {
			return err
		}
		result.projections[index] = value
		if value.isNull() {
			result.values[index], result.nulls[index] = storedSQLNullValue, true
		} else {
			result.values[index] = value.render()
		}
	}
	return nil
}

func (p *relationalSelectPlan) projectionValue(projection relationalProjection, row relationRow) (exprValue, error) {
	if projection.subquery != "" && !projection.scalar {
		value, _, err := executeScalarSubquery(projection.context, projection.subquery, &outerRelationScope{columns: p.source.columns, row: row, parent: p.outer}, projection.runtimeKey)
		return value, err
	}
	if projection.scalar {
		if projection.subquery != "" && !projection.subquerySet {
			value, _, err := executeScalarSubquery(projection.context, projection.subquery, nil, projection.runtimeKey)
			return value, err
		}
		return projection.value, nil
	}
	if projection.computed {
		return evaluateRelationExpressionContext(projection.expression, p.source.columns, row, projection.outer, p.session)
	}
	if projection.column < 0 || projection.column >= len(row.values) {
		return exprValue{}, sqlFailure{1105, "HY000", "row shape does not match SELECT projection"}
	}
	return relationColumnValue(p.source.columns, projection.column, row)
}

func (p *relationalSelectPlan) projectOrderValues(row relationRow, result *relationalResultRow) error {
	for index, order := range p.order {
		if !order.computed {
			continue
		}
		value, err := p.evaluateOrderValue(order.expression, row, result)
		if err != nil {
			return err
		}
		result.orders[index] = value
	}
	return nil
}

// evaluateOrderValue evaluates a computed ORDER BY expression for one row. An
// identifier naming a projection resolves to that projection's value before the
// source columns, so a SELECT alias sorts the same inside a larger expression
// as it does on its own.
func (p *relationalSelectPlan) evaluateOrderValue(expression string, row relationRow, result *relationalResultRow) (exprValue, error) {
	return evaluateScalarResolved(expression, func(name string) (exprValue, error) {
		if index, found := projectionIndex(p.projection, name); found {
			return result.projections[index], nil
		}
		return evaluateRelationExpressionContext(name, p.source.columns, row, p.outer, p.session)
	}, p.session)
}

func relationExpressionMetadata(expression string, columns []relationColumn) (columnMetadata, error) {
	return relationExpressionMetadataContext(expression, columns, nil, nil)
}

func relationExpressionMetadataContext(expression string, columns []relationColumn, outer *outerRelationScope, session *session) (columnMetadata, error) {
	value, err := representativeExpressionValueContext(expression, columns, outer, session)
	if err != nil {
		return columnMetadata{}, err
	}
	metadata := scalarMetadata(expression, value.render(), value)
	metadata.flags &^= mysqlNotNullFlag
	switch value.kind {
	case valueInt, valueUint:
		metadata.length = 20
	case valueDecimal:
		metadata.length = decimalPrecisionCeiling + 2
	case valueDouble:
		metadata.length = 22
	case valueString:
		// A temporal or binary value already carries its family's wire type,
		// length, and character set, so the character tuning does not apply.
		if value.temporal != temporalNone || value.binary {
			break
		}
		metadata.length = relationStringExpressionLength(expression, columns, value.render())
		metadata.characterSet, metadata.coercibility = relationExpressionCharacterMetadata(expression, columns)
	}
	return metadata, nil
}

func relationExpressionCharacterMetadata(expression string, columns []relationColumn) (uint16, byte) {
	characterSet := mysqlCharsetUTF8MB40900AICI
	coercibility := byte(4)
	tokens, _ := tokenizeExpression(expression)
	for _, token := range tokens {
		if token.kind != tokenIdent {
			continue
		}
		index, err := resolveRelationColumn(token.text, columns)
		// A numeric or temporal column converts to a character value in the
		// connection character set, so only character columns decide it.
		if err != nil || !isCharacterWireType(columns[index].metadata.typ) {
			continue
		}
		candidate := columns[index].metadata.characterSet
		coercibility = min(coercibility, byte(2))
		if candidate == mysqlCharsetBinary {
			return candidate, coercibility
		}
		if candidate == mysqlCharsetUTF8MB4Bin {
			characterSet = candidate
		}
	}
	return characterSet, coercibility
}

func representativeExpressionValue(expression string, columns []relationColumn) (exprValue, error) {
	return representativeExpressionValueContext(expression, columns, nil, nil)
}

func representativeExpressionValueContext(expression string, columns []relationColumn, outer *outerRelationScope, session *session) (exprValue, error) {
	var firstError error
	for _, sample := range []int64{1, 2, 10, 1000, 0, -1} {
		value, err := evaluateScalarResolved(expression, func(name string) (exprValue, error) {
			index, err := resolveRelationColumn(name, columns)
			if err != nil {
				return outerRelationValue(name, outer)
			}
			return relationMetadataValue(columns[index], sample), nil
		}, session)
		if err == nil {
			return value, nil
		}
		if firstError == nil {
			firstError = err
		}
	}
	return exprValue{}, firstError
}

func relationMetadataValue(column relationColumn, sample int64) exprValue {
	if value, ok := relationNumericMetadataValue(column, sample); ok {
		return value
	}
	if value, ok := relationTemporalMetadataValue(column); ok {
		return value
	}
	return stringValue("x")
}

// relationNumericMetadataValue spells the numeric sample a column of a numeric
// family contributes when a projection's metadata is planned before real rows
// are read.
func relationNumericMetadataValue(column relationColumn, sample int64) (exprValue, bool) {
	typ, err := parseNumericType(column.typeName)
	if err != nil {
		return exprValue{}, false
	}
	switch typ.kind {
	case numericInteger:
		if typ.unsigned {
			if sample < 0 {
				sample = -sample
			}
			return uintValue(uint64(sample)), true
		}
		return intValue(sample), true
	case numericDecimal:
		value, _ := parseDecimalText(strconv.FormatInt(sample, 10) + strings.Repeat("0", typ.scale))
		value.scale = typ.scale
		return decimalValueOf(value), true
	case numericFloat:
		return doubleValue(float64(sample)), true
	case numericBoolean, numericBit:
		return intValue(sample), true
	default:
		return exprValue{}, false
	}
}

// relationTemporalMetadataValue tags a temporal column's canonical sample value
// with its family, so metadata planning sees the shape a real row would carry.
func relationTemporalMetadataValue(column relationColumn) (exprValue, bool) {
	temporal, err := parseTemporalType(column.typeName)
	if err != nil || temporal.kind == temporalNone {
		return exprValue{}, false
	}
	return exprValue{kind: valueString, s: representativeTemporalSample(temporal.kind), temporal: temporal.kind}, true
}

// representativeTemporalSample spells the canonical sample value a temporal
// column contributes when a projection's metadata is planned before real rows
// are read.
func representativeTemporalSample(kind temporalKind) string {
	switch kind {
	case temporalDate:
		return "2000-01-01"
	case temporalDatetime, temporalTimestamp:
		return "2000-01-01 00:00:00"
	case temporalTime:
		return "01:00:00"
	case temporalYear:
		return "2000"
	default:
		return "x"
	}
}

func relationStringExpressionLength(expression string, columns []relationColumn, rendered string) uint32 {
	var length uint64
	seen := make(map[int]bool)
	tokens, _ := tokenizeExpression(expression)
	for _, token := range tokens {
		if token.kind != tokenIdent {
			continue
		}
		index, err := resolveRelationColumn(token.text, columns)
		if err == nil && !seen[index] {
			length += uint64(columns[index].metadata.length)
			seen[index] = true
		}
	}
	if length == 0 {
		return uint32(len([]rune(rendered)) * 4)
	}
	if length > uint64(^uint32(0)) {
		return ^uint32(0)
	}
	return uint32(length)
}

func parseRelationalOrder(text string, projections []relationalProjection, columns []relationColumn) ([]relationalOrder, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil, nil
	}
	orders := make([]relationalOrder, 0, len(splitCSV(text)))
	for _, item := range splitCSV(text) {
		order, err := parseRelationalOrderItem(item, projections, columns)
		if err != nil {
			return nil, err
		}
		orders = append(orders, order)
	}
	return orders, nil
}

func parseRelationalOrderItem(item string, projections []relationalProjection, columns []relationColumn) (relationalOrder, error) {
	expression, direction := splitOrderDirection(item)
	order := relationalOrder{expression: expression, direction: direction, column: -1, projection: -1}
	resolved, handled, err := relationalOrderOrdinal(expression, order, projections)
	if err != nil || handled {
		return resolved, err
	}
	if projection, ok := projectionIndex(projections, expression); ok {
		order.projection, order.fromProjection = projection, true
		if !projections[projection].scalar {
			order.column = projections[projection].column
		}
		return order, nil
	}
	if column, err := resolveRelationColumn(expression, columns); err == nil {
		order.column = column
		return order, nil
	}
	if _, err := evaluateRelationExpression(expression, columns, sampleRelationRow(columns)); err == nil {
		order.computed = true
		return order, nil
	}
	if _, err := evaluateOrderExpression(expression, projections, columns); err == nil {
		order.computed = true
		return order, nil
	}
	return relationalOrder{}, errUnknownColumn(expression, "order clause")
}

// evaluateOrderExpression validates an ORDER BY expression whose identifiers
// may name SELECT projections. A projection alias resolves before the source
// columns, matching how a bare alias sorts, so an alias sorts the same whether
// it is the whole expression or part of a larger one. Window, subquery and
// aggregate projections take their value at execution, so only the surrounding
// expression is validated here.
func evaluateOrderExpression(expression string, projections []relationalProjection, columns []relationColumn) (exprValue, error) {
	row := sampleRelationRow(columns)
	return evaluateScalarWithResolver(expression, func(name string) (exprValue, error) {
		index, found := projectionIndex(projections, name)
		if !found {
			return evaluateRelationExpression(name, columns, row)
		}
		projection := projections[index]
		if projection.window != nil || projection.subquery != "" || projection.aggregate != nil {
			return projection.value, nil
		}
		return evaluateRelationExpressionContext(projection.expression, columns, row, projection.outer, nil)
	})
}

// relationalOrderOrdinal resolves an ORDER BY item that is a whole projection
// ordinal. The second result reports whether the item was an ordinal, and the
// error carries the unknown-column failure for an ordinal outside the
// projection list.
func relationalOrderOrdinal(expression string, order relationalOrder, projections []relationalProjection) (relationalOrder, bool, error) {
	ordinal, err := strconv.Atoi(expression)
	if err != nil {
		return order, false, nil
	}
	if ordinal == 0 || ordinal > len(projections) {
		return relationalOrder{}, true, errUnknownColumn(expression, "order clause")
	}
	if ordinal < 0 {
		// A negative literal is a constant expression, not an ordinal.
		return order, false, nil
	}
	order.projection, order.fromProjection = ordinal-1, true
	return order, true, nil
}

func splitOrderDirection(item string) (string, string) {
	fields := strings.Fields(strings.TrimSpace(item))
	if len(fields) > 1 {
		last := strings.ToLower(fields[len(fields)-1])
		if last == "asc" || last == "desc" {
			return strings.TrimSpace(strings.TrimSuffix(item, fields[len(fields)-1])), strings.ToUpper(last)
		}
	}
	return strings.TrimSpace(item), "ASC"
}

func projectionIndex(projections []relationalProjection, expression string) (int, bool) {
	for index, projection := range projections {
		if strings.EqualFold(strings.TrimSpace(projection.expression), strings.TrimSpace(expression)) {
			return index, true
		}
		if name, identifier := singleIdentifier(expression); identifier &&
			(identifiersEqual(projection.alias, name) || identifiersEqual(projection.name, name)) {
			return index, true
		}
	}
	return 0, false
}

func parseRelationalLimit(text string) (relationalLimit, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return relationalLimit{}, nil
	}
	if offset := keywordAt(text, "offset"); offset >= 0 {
		count, err := nonNegativeLimitValue(strings.TrimSpace(text[:offset]))
		if err != nil {
			return relationalLimit{}, err
		}
		start, err := nonNegativeLimitValue(strings.TrimSpace(text[offset+len("offset"):]))
		if err != nil {
			return relationalLimit{}, err
		}
		return relationalLimit{present: true, offset: start, count: count}, nil
	}
	parts := splitCSV(text)
	if len(parts) == 1 {
		count, err := nonNegativeLimitValue(parts[0])
		return relationalLimit{present: true, count: count}, err
	}
	if len(parts) != 2 {
		return relationalLimit{}, sqlFailure{1064, "42000", "malformed LIMIT clause"}
	}
	offset, err := nonNegativeLimitValue(parts[0])
	if err != nil {
		return relationalLimit{}, err
	}
	count, err := nonNegativeLimitValue(parts[1])
	return relationalLimit{present: true, offset: offset, count: count}, err
}

func nonNegativeLimitValue(text string) (int, error) {
	value, err := evaluateScalar(strings.TrimSpace(text))
	if err != nil {
		return 0, sqlFailure{1064, "42000", "invalid LIMIT value"}
	}
	var result uint64
	switch value.kind {
	case valueInt:
		if value.i < 0 {
			return 0, sqlFailure{1064, "42000", "invalid LIMIT value"}
		}
		result = uint64(value.i)
	case valueUint:
		result = value.u
	default:
		return 0, sqlFailure{1064, "42000", "invalid LIMIT value"}
	}
	if result > uint64(maxIntValue()) {
		return maxIntValue(), nil
	}
	return int(result), nil
}

func maxIntValue() int { return int(^uint(0) >> 1) }

func (p *relationalSelectPlan) shapeRows(rows []relationalResultRow) ([]relationalResultRow, error) {
	if p.distinct {
		started := time.Now()
		input := len(rows)
		var err error
		rows, err = distinctRelationalRows(rows, true, p.projection, p.source.columns, p.session.statementResources())
		if err != nil {
			return nil, err
		}
		if p.runtime != nil {
			p.runtime.record(p.runtime.distinct, input, len(rows), input-len(rows), 0, 0, resultMemory(rows), time.Since(started))
		}
	}
	if len(p.order) > 0 {
		started := time.Now()
		input := len(rows)
		rows = sortRelationalRows(rows, p.order, p.source.columns)
		if p.runtime != nil {
			p.runtime.record(firstOperatorID(p.runtime.sorts), input, len(rows), 0, 0, 0, resultMemory(rows), time.Since(started))
		}
	}
	if p.limit.present {
		started := time.Now()
		input := len(rows)
		rows = limitRelationalRows(rows, p.limit)
		if p.runtime != nil {
			p.runtime.record(p.runtime.limit, input, len(rows), input-len(rows), 0, 0, 0, time.Since(started))
		}
	}
	return rows, nil
}

func firstOperatorID(ids []int) int {
	if len(ids) == 0 {
		return 0
	}
	return ids[0]
}

func lastOperatorID(ids []int) int {
	if len(ids) == 0 {
		return 0
	}
	return ids[len(ids)-1]
}

func sortRelationalRows(rows []relationalResultRow, orders []relationalOrder, columns []relationColumn) []relationalResultRow {
	if len(orders) == 0 {
		return rows
	}
	sort.SliceStable(rows, func(left, right int) bool {
		for orderIndex, order := range orders {
			comparison := compareRelationalOrder(rows[left], rows[right], orderIndex, order, columns)
			if comparison == 0 {
				continue
			}
			return orderedBefore(comparison, order.direction)
		}
		return false
	})
	return rows
}

func orderedBefore(comparison int, direction string) bool {
	if direction == "DESC" {
		return comparison > 0
	}
	return comparison < 0
}

func distinctRelationalRows(rows []relationalResultRow, distinct bool, projections []relationalProjection, columns []relationColumn, resources *statementResources) ([]relationalResultRow, error) {
	if !distinct {
		return rows, nil
	}
	buckets := make(map[uint64][]int)
	var reserved int64
	defer func() { releaseStatementMemory(resources, reserved) }()
	write := 0
	for read := range rows {
		hash := distinctRowHash(rows[read], projections, columns)
		if bucketContainsDistinctRow(rows, buckets[hash], rows[read], projections, columns) {
			continue
		}
		if err := appendDistinctBucket(resources, &reserved, buckets, hash, write); err != nil {
			return nil, err
		}
		rows[write], rows[read] = rows[read], rows[write]
		write++
	}
	return rows[:write], nil
}

func appendDistinctBucket(resources *statementResources, reserved *int64, buckets map[uint64][]int, hash uint64, rowIndex int) error {
	bucket, found := buckets[hash]
	prevCap := cap(bucket)
	bucket = append(bucket, rowIndex)
	delta := bucketSliceDeltaBytes(found, prevCap, cap(bucket), unsafe.Sizeof(uint64(0)), unsafe.Sizeof([]int{}), unsafe.Sizeof(0))
	if err := reserveStatementMemory(resources, delta); err != nil {
		return err
	}
	*reserved += delta
	buckets[hash] = bucket
	return nil
}

func bucketContainsDistinctRow(rows []relationalResultRow, bucket []int, candidate relationalResultRow, projections []relationalProjection, columns []relationColumn) bool {
	for _, existing := range bucket {
		if distinctRowsEqual(rows[existing], candidate, projections, columns) {
			return true
		}
	}
	return false
}

func distinctRowHash(row relationalResultRow, projections []relationalProjection, columns []relationColumn) uint64 {
	hasher := fnv.New64a()
	var lengthBuf [20]byte
	for index, value := range row.values {
		if row.nulls[index] {
			_, _ = hasher.Write([]byte{'N', ';'})
			continue
		}
		key := distinctValueKey(row, index, value, projections, columns)
		_, _ = hasher.Write([]byte{'V'})
		_, _ = hasher.Write(strconv.AppendInt(lengthBuf[:0], int64(len(key)), 10))
		_, _ = hasher.Write([]byte{':'})
		_, _ = hasher.Write([]byte(key))
		_, _ = hasher.Write([]byte{';'})
	}
	return hasher.Sum64()
}

func distinctRowsEqual(left, right relationalResultRow, projections []relationalProjection, columns []relationColumn) bool {
	if len(left.values) != len(right.values) {
		return false
	}
	for index, leftValue := range left.values {
		if left.nulls[index] != right.nulls[index] {
			return false
		}
		if left.nulls[index] {
			continue
		}
		if distinctValueKey(left, index, leftValue, projections, columns) != distinctValueKey(right, index, right.values[index], projections, columns) {
			return false
		}
	}
	return true
}

func limitRelationalRows(rows []relationalResultRow, limit relationalLimit) []relationalResultRow {
	if !limit.present {
		return rows
	}
	start := limit.offset
	if start > len(rows) {
		start = len(rows)
	}
	end := start + limit.count
	if end < start || end > len(rows) {
		end = len(rows)
	}
	return rows[start:end]
}

func compareRelationalOrder(left, right relationalResultRow, orderIndex int, order relationalOrder, columns []relationColumn) int {
	leftValue, rightValue := orderValues(left, right, orderIndex, order, columns)
	if leftValue.isNull() || rightValue.isNull() {
		switch {
		case leftValue.isNull() && rightValue.isNull():
			return 0
		case leftValue.isNull():
			return -1
		default:
			return 1
		}
	}
	var column *relationColumn
	if order.column >= 0 && order.column < len(columns) {
		column = &columns[order.column]
	}
	comparison, err := compareRelationalOrderValues(leftValue, rightValue, column)
	if err == nil {
		return comparison
	}
	return strings.Compare(leftValue.render(), rightValue.render())
}

func compareRelationalOrderValues(left, right exprValue, column *relationColumn) (int, error) {
	if column == nil {
		return compareOperands(left, right)
	}
	return compareRelationOperands(relationOperand{isColumn: true, definition: *column}, relationOperand{}, left, right)
}

func orderValues(left, right relationalResultRow, orderIndex int, order relationalOrder, columns []relationColumn) (exprValue, exprValue) {
	if order.fromProjection {
		return left.projections[order.projection], right.projections[order.projection]
	}
	if order.computed {
		return left.orders[orderIndex], right.orders[orderIndex]
	}
	leftValue, _ := relationColumnValue(columns, order.column, left.source)
	rightValue, _ := relationColumnValue(columns, order.column, right.source)
	return leftValue, rightValue
}

func distinctValueKey(row relationalResultRow, index int, value string, projections []relationalProjection, columns []relationColumn) string {
	if index >= len(row.projections) {
		return value
	}
	if key, ok := numericTextEqualityKey(row.projections[index].kind, value); ok {
		return key
	}
	return distinctStringValueKey(row, index, value, projections, columns)
}

func distinctStringValueKey(row relationalResultRow, index int, value string, projections []relationalProjection, columns []relationColumn) string {
	if row.projections[index].kind != valueString {
		return value
	}
	if row.projections[index].binary {
		return value
	}
	projection := projections[index]
	if projection.scalar || projection.column < 0 || projection.column >= len(columns) {
		return characterComparisonKey(defaultStringType, value)
	}
	typ, err := parseCharacterType(columns[projection.column].typeName)
	if err != nil || typ.kind != characterText {
		return value
	}
	return characterComparisonKey(typ, value)
}
