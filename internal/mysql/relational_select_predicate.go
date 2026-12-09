package mysql

import (
	"strconv"
	"strings"
)

type relationPredicate func(relationRow) (exprValue, error)

type relationOperand struct {
	column     int
	isColumn   bool
	bound      bool
	computed   bool
	subquery   string
	raw        string
	value      exprValue
	definition relationColumn
	columns    []relationColumn
	outer      *outerRelationScope
	context    *composedQueryContext
	session    *session
}

func compileRelationPredicate(text string, columns []relationColumn, session *session) (relationPredicate, error) {
	return compileRelationPredicateContext(text, columns, session, nil, nil, nil)
}

func compileRelationPredicateContext(text string, columns []relationColumn, session *session, context *composedQueryContext, outer *outerRelationScope, runtimeKeys *predicateRuntimeKeys) (relationPredicate, error) {
	text = stripRelationParentheses(strings.TrimSpace(text))
	if text == "" {
		return nil, unsupportedExpression()
	}
	if parts := splitRelationKeyword(text, "OR"); len(parts) > 1 {
		return combineRelationPredicatesContext(parts, columns, session, context, outer, runtimeKeys, logicalOr)
	}
	if parts := splitRelationKeyword(text, "AND"); len(parts) > 1 {
		return combineRelationPredicatesContext(parts, columns, session, context, outer, runtimeKeys, logicalAnd)
	}
	if strings.HasPrefix(strings.ToLower(text), "not ") {
		return compileNegatedPredicateContext(text, columns, session, context, outer, runtimeKeys)
	}
	return compileSimpleRelationPredicateContext(text, columns, session, context, outer, runtimeKeys)
}

func compileNegatedPredicate(text string, columns []relationColumn, session *session) (relationPredicate, error) {
	return compileNegatedPredicateContext(text, columns, session, nil, nil, nil)
}

func compileNegatedPredicateContext(text string, columns []relationColumn, session *session, context *composedQueryContext, outer *outerRelationScope, runtimeKeys *predicateRuntimeKeys) (relationPredicate, error) {
	inner, err := compileRelationPredicateContext(strings.TrimSpace(text[len("not "):]), columns, session, context, outer, runtimeKeys)
	if err != nil {
		return nil, err
	}
	return func(row relationRow) (exprValue, error) {
		value, err := inner(row)
		if err != nil {
			return exprValue{}, err
		}
		return logicalNot(value)
	}, nil
}

func compileSimpleRelationPredicate(text string, columns []relationColumn, session *session) (relationPredicate, error) {
	return compileSimpleRelationPredicateContext(text, columns, session, nil, nil, nil)
}

func compileSimpleRelationPredicateContext(text string, columns []relationColumn, session *session, context *composedQueryContext, outer *outerRelationScope, runtimeKeys *predicateRuntimeKeys) (relationPredicate, error) {
	if predicate, found, err := compileExistsSubquery(text, columns, context, outer, runtimeKeys); found {
		return predicate, err
	}
	if predicate, found, err := compileInSubquery(text, columns, session, context, outer, runtimeKeys); found {
		return predicate, err
	}
	if operator, left, right, ok := findRelationComparison(text); ok {
		return compileRelationComparisonContext(operator, left, right, columns, session, outer, context)
	}
	if isPosition, left, right := splitRelationKeywordOnce(text, "IS"); isPosition {
		return compileIsPredicate(left, right, columns, session, outer, context)
	}
	operand, err := compileRelationOperandContext(text, columns, session, outer, context)
	if err != nil {
		return nil, err
	}
	return func(row relationRow) (exprValue, error) {
		return relationOperandValue(operand, row)
	}, nil
}

func compileIsPredicate(left, right string, columns []relationColumn, session *session, outer *outerRelationScope, context *composedQueryContext) (relationPredicate, error) {
	operand, err := compileRelationOperandContext(left, columns, session, outer, context)
	if err != nil {
		return nil, err
	}
	negate := false
	right = strings.TrimSpace(right)
	if strings.HasPrefix(strings.ToLower(right), "not ") {
		negate, right = true, strings.TrimSpace(right[len("not "):])
	}
	switch strings.ToLower(right) {
	case "null", "unknown":
		return relationNullPredicate(operand, negate), nil
	case "true", "false":
		return relationTruthPredicate(operand, strings.EqualFold(right, "true"), negate), nil
	default:
		return nil, unsupportedExpression()
	}
}

func relationNullPredicate(operand relationOperand, negate bool) relationPredicate {
	return func(row relationRow) (exprValue, error) {
		value, err := relationOperandValue(operand, row)
		if err != nil {
			return exprValue{}, err
		}
		return isNullPredicate(value, negate), nil
	}
}

func relationTruthPredicate(operand relationOperand, wantTrue, negate bool) relationPredicate {
	return func(row relationRow) (exprValue, error) {
		value, err := relationOperandValue(operand, row)
		if err != nil {
			return exprValue{}, err
		}
		return isTruthPredicate(value, wantTrue, negate)
	}
}

func combineRelationPredicates(parts []string, columns []relationColumn, session *session, combine func(exprValue, exprValue) (exprValue, error)) (relationPredicate, error) {
	return combineRelationPredicatesContext(parts, columns, session, nil, nil, nil, combine)
}

func combineRelationPredicatesContext(parts []string, columns []relationColumn, session *session, context *composedQueryContext, outer *outerRelationScope, runtimeKeys *predicateRuntimeKeys, combine func(exprValue, exprValue) (exprValue, error)) (relationPredicate, error) {
	predicates := make([]relationPredicate, len(parts))
	for index, part := range parts {
		predicate, err := compileRelationPredicateContext(part, columns, session, context, outer, runtimeKeys)
		if err != nil {
			return nil, err
		}
		predicates[index] = predicate
	}
	return func(row relationRow) (exprValue, error) {
		value, err := predicates[0](row)
		if err != nil {
			return exprValue{}, err
		}
		for _, predicate := range predicates[1:] {
			right, rightErr := predicate(row)
			if rightErr != nil {
				return exprValue{}, rightErr
			}
			value, err = combine(value, right)
			if err != nil {
				return exprValue{}, err
			}
		}
		return value, nil
	}, nil
}

func compileRelationComparison(operator, left, right string, columns []relationColumn, session *session) (relationPredicate, error) {
	return compileRelationComparisonContext(operator, left, right, columns, session, nil, nil)
}

func compileRelationComparisonContext(operator, left, right string, columns []relationColumn, session *session, outer *outerRelationScope, context *composedQueryContext) (relationPredicate, error) {
	leftOperand, err := compileRelationOperandContext(left, columns, session, outer, context)
	if err != nil {
		return nil, err
	}
	rightOperand, err := compileRelationOperandContext(right, columns, session, outer, context)
	if err != nil {
		return nil, err
	}
	if err := rejectQuotedNumericComparison(operator, leftOperand, rightOperand); err != nil {
		return nil, err
	}
	leftOperand, rightOperand, err = coerceRelationLiterals(leftOperand, rightOperand, columns, session)
	if err != nil {
		return nil, err
	}
	return relationComparisonPredicate(operator, leftOperand, rightOperand), nil
}

func rejectQuotedNumericComparison(operator string, left, right relationOperand) error {
	if operator == "=" {
		return nil
	}
	if quotedNumericRight(left, right) {
		return strictConversionError()
	}
	if quotedNumericLeft(left, right) {
		return strictConversionError()
	}
	return nil
}

func quotedNumericRight(left, right relationOperand) bool {
	return left.isColumn && !right.isColumn && quotedRelationLiteral(right.raw) && relationColumnIsNumeric(left.definition)
}

func quotedNumericLeft(left, right relationOperand) bool {
	return right.isColumn && !left.isColumn && quotedRelationLiteral(left.raw) && relationColumnIsNumeric(right.definition)
}

func relationComparisonPredicate(operator string, leftOperand, rightOperand relationOperand) relationPredicate {
	return func(row relationRow) (exprValue, error) {
		leftValue, err := relationOperandValue(leftOperand, row)
		if err != nil {
			return exprValue{}, err
		}
		rightValue, err := relationOperandValue(rightOperand, row)
		if err != nil {
			return exprValue{}, err
		}
		return compareRelationValues(operator, leftOperand, rightOperand, leftValue, rightValue)
	}
}

func compareRelationValues(operator string, leftOperand, rightOperand relationOperand, left, right exprValue) (exprValue, error) {
	if operator == "<=>" {
		if left.isNull() || right.isNull() {
			return boolValue(left.isNull() && right.isNull()), nil
		}
		order, err := compareRelationOperands(leftOperand, rightOperand, left, right)
		if err != nil {
			return exprValue{}, err
		}
		return boolValue(order == 0), nil
	}
	if left.isNull() || right.isNull() {
		return nullValue(), nil
	}
	order, err := compareRelationOperands(leftOperand, rightOperand, left, right)
	if err != nil {
		return exprValue{}, err
	}
	return boolValue(applyComparison(operator, order)), nil
}

func compareRelationOperands(leftOperand, rightOperand relationOperand, left, right exprValue) (int, error) {
	if left.kind == valueString && right.kind == valueString && !left.binary && !right.binary {
		typ, found, err := relationCharacterComparisonType(leftOperand, rightOperand)
		if err != nil {
			return 0, err
		}
		if found {
			if err := checkDecodedCollation(typ, left, right); err != nil {
				return 0, err
			}
			return strings.Compare(characterComparisonKey(typ, left.s), characterComparisonKey(typ, right.s)), nil
		}
	}
	return compareOperands(left, right)
}

// checkDecodedCollation rejects a utf8mb4_bin value, such as a scalar subquery
// result, against a text column with another collation, as for two columns.
func checkDecodedCollation(typ characterType, left, right exprValue) error {
	if typ.kind != characterText || typ.collation == collationBin {
		return nil
	}
	if left.collation == collationBin || right.collation == collationBin {
		return illegalMixOfCollations(typ, characterType{kind: characterText, collation: collationBin})
	}
	return nil
}

func relationCharacterComparisonType(left, right relationOperand) (characterType, bool, error) {
	var selected characterType
	found := false
	for _, operand := range []relationOperand{left, right} {
		if !operand.isColumn {
			continue
		}
		typ, err := parseCharacterType(operand.definition.typeName)
		if err != nil {
			return characterType{}, false, err
		}
		if typ.kind != characterText && typ.kind != characterBinary {
			continue
		}
		if !found {
			selected, found = typ, true
			continue
		}
		if typ.collation != selected.collation {
			return characterType{}, false, illegalMixOfCollations(selected, typ)
		}
	}
	return selected, found, nil
}

func compileRelationOperand(text string, columns []relationColumn, session *session) (relationOperand, error) {
	return compileRelationOperandContext(text, columns, session, nil, nil)
}

func compileRelationOperandContext(text string, columns []relationColumn, session *session, outer *outerRelationScope, context *composedQueryContext) (relationOperand, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return relationOperand{}, unsupportedExpression()
	}
	if operand, found, err := compileScalarSubqueryOperand(text, columns, outer, context); found {
		return operand, err
	}
	if value, err := evaluateScalarResolved(text, nil, session); err == nil {
		return relationOperand{raw: text, value: value}, nil
	}
	local := outerRelationScope{columns: columns, parent: outer}
	scope, column, err := lookupPredicateColumn(text, &local)
	if err == nil {
		if scope == &local {
			return relationOperand{column: column, isColumn: true, raw: text, definition: columns[column]}, nil
		}
		value, err := relationColumnValue(scope.columns, column, scope.row)
		return relationOperand{raw: text, value: value, bound: true}, err
	}
	local.row = sampleRelationRow(columns)
	if _, expressionErr := evaluatePredicateExpression(text, &local, session); expressionErr != nil {
		if _, ambiguous := err.(ambiguousPredicateColumn); ambiguous && expressionErr == unsupportedExpression() {
			return relationOperand{}, err
		}
		return relationOperand{}, expressionErr
	}
	return relationOperand{computed: true, raw: text, columns: columns, outer: outer, session: session}, nil
}

func compileScalarSubqueryOperand(text string, columns []relationColumn, outer *outerRelationScope, context *composedQueryContext) (relationOperand, bool, error) {
	query, ok := scalarSubquerySQL(text)
	if !ok {
		return relationOperand{}, false, nil
	}
	if context == nil {
		return relationOperand{}, true, unsupportedExpression()
	}
	scope := &outerRelationScope{columns: columns, row: sampleRelationRow(columns), parent: outer}
	if _, err := describeComposedSelect(context, query, scope); err != nil {
		return relationOperand{}, true, err
	}
	if !context.planning && !composedQueryIsCorrelated(context, query, scope) {
		value, _, err := executeScalarSubquery(context, query, nil)
		if err != nil {
			return relationOperand{}, true, err
		}
		return relationOperand{raw: text, value: value, bound: true}, true, nil
	}
	return relationOperand{raw: text, subquery: query, bound: true, columns: columns, outer: outer, context: context}, true, nil
}

func coerceRelationLiterals(left, right relationOperand, columns []relationColumn, session *session) (relationOperand, relationOperand, error) {
	var err error
	if left.isColumn && !right.isColumn && !right.bound {
		right, err = bindLiteralToColumn(right, left.definition, session)
	}
	if err == nil && right.isColumn && !left.isColumn && !left.bound {
		left, err = bindLiteralToColumn(left, right.definition, session)
	}
	return left, right, err
}

func bindLiteralToColumn(literal relationOperand, column relationColumn, session *session) (relationOperand, error) {
	if err := rejectCrossFamilyValue(column.typeName, literal.value); err != nil {
		return relationOperand{}, err
	}
	value, err := typedRelationLiteral(literal, column, session)
	if err != nil {
		return relationOperand{}, err
	}
	literal.value = value
	return literal, nil
}

func rejectCrossFamilyValue(typeName string, value exprValue) error {
	if value.isNull() {
		return nil
	}
	if columnIsCharacter(typeName) && isNumericExprKind(value.kind) || columnIsNumeric(typeName) && value.kind == valueString {
		return strictConversionError()
	}
	return nil
}

func isNumericExprKind(kind valueKind) bool {
	return kind == valueInt || kind == valueUint || kind == valueDecimal || kind == valueDouble
}

func typedRelationLiteral(operand relationOperand, column relationColumn, session *session) (exprValue, error) {
	if operand.value.isNull() {
		return operand.value, nil
	}
	if column.typeName == "" {
		return stringValue(scalar(operand.raw)), nil
	}
	offset, err := sessionTimeZoneOffset(session)
	if err != nil {
		return exprValue{}, err
	}
	canonical, err := canonicalColumnValueAtOffset(column.tableDefinition, column.index, operand.raw, 1, offset)
	if err != nil {
		return exprValue{}, err
	}
	return relationStoredValue(column, canonical)
}

func relationOperandValue(operand relationOperand, row relationRow) (exprValue, error) {
	if operand.subquery != "" {
		scope := &outerRelationScope{columns: operand.columns, row: row, parent: operand.outer}
		value, _, err := executeScalarSubquery(operand.context, operand.subquery, scope)
		return value, err
	}
	if operand.computed {
		scope := outerRelationScope{columns: operand.columns, row: row, parent: operand.outer}
		return evaluatePredicateExpression(operand.raw, &scope, operand.session)
	}
	if !operand.isColumn {
		return operand.value, nil
	}
	if operand.column < 0 || operand.column >= len(row.values) {
		return exprValue{}, sqlFailure{1105, "HY000", "row shape does not match SELECT plan"}
	}
	raw := row.values[operand.column]
	if raw == storedSQLNullValue && operand.definition.coalesce >= 0 && operand.definition.coalesce < len(row.values) {
		raw = row.values[operand.definition.coalesce]
	}
	return relationStoredValue(operand.definition, raw)
}

type ambiguousPredicateColumn string

func (name ambiguousPredicateColumn) Error() string {
	return "ambiguous column '" + string(name) + "'"
}

func predicateAmbiguityInClause(err error, clause string) error {
	if name, ok := err.(ambiguousPredicateColumn); ok {
		return errAmbiguousColumn(string(name), clause)
	}
	return err
}

func lookupPredicateColumn(name string, local *outerRelationScope) (*outerRelationScope, int, error) {
	for scope := local; scope != nil; scope = scope.parent {
		index, err := resolveRelationColumn(name, scope.columns)
		if err == nil {
			return scope, index, nil
		}
		if failure, ok := err.(sqlFailure); ok && failure.code == 1052 {
			parts, _ := splitQualifiedIdentifier(name)
			return nil, 0, ambiguousPredicateColumn(strings.Join(parts, "."))
		}
		if scope != local && scope.parent == nil {
			return nil, 0, err
		}
	}
	return nil, 0, errUnknownColumn(name, "")
}

func evaluatePredicateExpression(text string, local *outerRelationScope, session *session) (exprValue, error) {
	return evaluateScalarResolved(text, func(name string) (exprValue, error) {
		scope, column, err := lookupPredicateColumn(name, local)
		if err != nil {
			return exprValue{}, err
		}
		return relationColumnValue(scope.columns, column, scope.row)
	}, session)
}

func evaluateRelationExpression(text string, columns []relationColumn, row relationRow) (exprValue, error) {
	return evaluateRelationExpressionContext(text, columns, row, nil, nil)
}

func evaluateRelationExpressionContext(text string, columns []relationColumn, row relationRow, outer *outerRelationScope, session *session) (exprValue, error) {
	return evaluateScalarResolved(text, func(name string) (exprValue, error) {
		column, err := resolveRelationColumn(name, columns)
		if err != nil {
			return outerRelationValue(name, outer)
		}
		return relationColumnValue(columns, column, row)
	}, session)
}

func sampleRelationRow(columns []relationColumn) relationRow {
	values := make([]string, len(columns))
	for index, column := range columns {
		values[index] = sampleRelationValue(column)
	}
	return relationRow{values: values}
}

func sampleRelationValue(column relationColumn) string {
	numeric, numericErr := parseNumericType(column.typeName)
	if numericErr == nil && numeric.kind != numericNone {
		return "1"
	}
	temporal, temporalErr := parseTemporalType(column.typeName)
	if temporalErr == nil && temporal.kind != temporalNone {
		return representativeTemporalSample(temporal.kind)
	}
	return "x"
}

func relationColumnValue(columns []relationColumn, index int, row relationRow) (exprValue, error) {
	if index < 0 || index >= len(columns) || index >= len(row.values) {
		return exprValue{}, sqlFailure{1105, "HY000", "row shape does not match SELECT plan"}
	}
	column := columns[index]
	raw := row.values[index]
	if raw == storedSQLNullValue && column.coalesce >= 0 && column.coalesce < len(row.values) {
		raw = row.values[column.coalesce]
	}
	return relationStoredValue(column, raw)
}

func relationStoredValue(column relationColumn, raw string) (exprValue, error) {
	if raw == storedSQLNullValue {
		return nullValue(), nil
	}
	if column.typeName != "" {
		typ, err := parseNumericType(column.typeName)
		if err != nil {
			return exprValue{}, err
		}
		if typ.kind != numericNone {
			return parseStoredNumericValue(raw)
		}
		temporal, temporalErr := parseTemporalType(column.typeName)
		if temporalErr != nil {
			return exprValue{}, temporalErr
		}
		if temporal.kind != temporalNone {
			return exprValue{kind: valueString, s: raw, temporal: temporal.kind}, nil
		}
		character, characterErr := parseCharacterType(column.typeName)
		if characterErr != nil {
			return exprValue{}, characterErr
		}
		if character.kind != characterNone {
			return exprValue{kind: valueString, s: raw, collation: character.collation, binary: character.kind == characterBinary}, nil
		}
	}
	return stringValue(raw), nil
}

func parseStoredNumericValue(raw string) (exprValue, error) {
	trimmed := strings.TrimSpace(raw)
	if value, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return intValue(value), nil
	}
	if value, err := numberLiteral(trimmed); err == nil {
		return value, nil
	}
	return evaluateScalar(raw)
}

func quotedRelationLiteral(raw string) bool {
	raw = strings.TrimSpace(raw)
	return len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\''
}

func relationColumnIsNumeric(column relationColumn) bool {
	typ, err := parseNumericType(column.typeName)
	return err == nil && typ.kind != numericNone
}

func resolveRelationColumn(text string, columns []relationColumn) (int, error) {
	parts, valid := splitQualifiedIdentifier(strings.TrimSpace(text))
	if !valid || len(parts) == 0 || len(parts) > 2 {
		return 0, unsupportedExpression()
	}
	qualifier, name := "", parts[0]
	if len(parts) == 2 {
		qualifier, name = parts[0], parts[1]
	}
	matched := relationColumnMatches(columns, qualifier, name)
	return resolveRelationColumnMatch(text, matched)
}

func relationColumnMatches(columns []relationColumn, qualifier, name string) []int {
	matched := make([]int, 0, 1)
	for index, column := range columns {
		if relationColumnMatchesName(column, qualifier, name) {
			matched = append(matched, index)
		}
	}
	return matched
}

func relationColumnMatchesName(column relationColumn, qualifier, name string) bool {
	if !identifiersEqual(column.name, name) {
		return false
	}
	if qualifier == "" && column.hidden {
		return false
	}
	return qualifier == "" || identifiersEqual(qualifier, column.qualifier)
}

func resolveRelationColumnMatch(text string, matched []int) (int, error) {
	switch len(matched) {
	case 0:
		return 0, errUnknownColumn(text, "")
	case 1:
		return matched[0], nil
	default:
		return 0, errAmbiguousColumn(text, "field list")
	}
}

func findNamedColumn(columns []relationColumn, qualifier, name string) (relationColumn, bool) {
	var found relationColumn
	count := 0
	for _, column := range columns {
		if !identifiersEqual(column.name, name) {
			continue
		}
		if qualifier == "" && column.hidden {
			continue
		}
		if qualifier != "" && !identifiersEqual(column.qualifier, qualifier) {
			continue
		}
		found, count = column, count+1
	}
	return found, count == 1
}

func splitRelationKeyword(value, keyword string) []string {
	parts := make([]string, 0, 2)
	start := 0
	length := len(value)
	keywordLength := len(keyword)
	state := relationDepthState{}
	for index := 0; index+1+keywordLength <= length; index++ {
		if state.quote != 0 || state.depth != 0 || !relationKeywordCandidate(value, keyword, index) {
			index = state.advance(value, index, length)
			continue
		}
		parts = append(parts, strings.TrimSpace(value[start:index+1]))
		start = index + 1 + keywordLength
		index += keywordLength
	}
	if len(parts) == 0 {
		return []string{strings.TrimSpace(value)}
	}
	parts = append(parts, strings.TrimSpace(value[start:]))
	return parts
}

func relationKeywordCandidate(value, keyword string, index int) bool {
	if !isRelationSpace(value[index]) {
		return false
	}
	start := index + 1
	return strings.EqualFold(value[start:start+len(keyword)], keyword) && relationWordBoundary(value, start, len(keyword))
}

func isRelationSpace(value byte) bool {
	return value == ' ' || value == '\t' || value == '\n' || value == '\r'
}

func splitRelationKeywordOnce(value, keyword string) (bool, string, string) {
	parts := splitRelationKeyword(value, keyword)
	if len(parts) != 2 {
		return false, "", ""
	}
	return true, parts[0], parts[1]
}

func relationWordBoundary(value string, index, length int) bool {
	before := index == 0 || !isRelationWordByte(value[index-1])
	after := index+length == len(value) || !isRelationWordByte(value[index+length])
	return before && after
}

func isRelationWordByte(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9' || value == '_'
}

type relationDepthState struct {
	depth int
	quote byte
}

func (state *relationDepthState) advance(value string, index, length int) int {
	if state.quote != 0 {
		return state.advanceQuoted(value, index, length)
	}
	if isSQLQuote(value[index]) {
		state.quote = value[index]
		return index
	}
	switch value[index] {
	case '(':
		state.depth++
	case ')':
		if state.depth > 0 {
			state.depth--
		}
	}
	return index
}

func (state *relationDepthState) advanceQuoted(value string, index, length int) int {
	if escapedSQLCharacter(value, index, state.quote) {
		return index + 1
	}
	if value[index] != state.quote {
		return index
	}
	if doubledSQLQuote(value, index, state.quote) {
		return index + 1
	}
	state.quote = 0
	return index
}

func findRelationComparison(value string) (string, string, string, bool) {
	operators := []string{"<=>", "<=", ">=", "<>", "!=", "=", "<", ">"}
	state := relationDepthState{}
	length := len(value)
	for index := 0; index < length; index++ {
		index = state.advance(value, index, length)
		if state.quote != 0 || state.depth != 0 {
			continue
		}
		if operator, left, right, ok := relationOperatorAt(value, index, operators); ok {
			return operator, left, right, true
		}
	}
	return "", "", "", false
}

func relationOperatorAt(value string, index int, operators []string) (string, string, string, bool) {
	for _, operator := range operators {
		if !strings.HasPrefix(value[index:], operator) {
			continue
		}
		left, right := strings.TrimSpace(value[:index]), strings.TrimSpace(value[index+len(operator):])
		return operator, left, right, left != "" && right != ""
	}
	return "", "", "", false
}

func stripRelationParentheses(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || value[0] != '(' {
		return value
	}
	matches := relationParenthesisMatches(value)
	start, end := 0, len(value)
	for start < end && value[start] == '(' && matches[start] == end-1 {
		start, end = trimRelationParenthesisLayer(value, start+1, end-1)
	}
	return value[start:end]
}

func trimRelationParenthesisLayer(value string, start, end int) (int, int) {
	for start < end && isRelationSpace(value[start]) {
		start++
	}
	for start < end && isRelationSpace(value[end-1]) {
		end--
	}
	return start, end
}

func relationParenthesisMatches(value string) []int {
	matches := make([]int, len(value))
	for index := range matches {
		matches[index] = -1
	}
	stack := make([]int, 0)
	quote := byte(0)
	length := len(value)
	for index := 0; index < length; index++ {
		next, nextQuote, handled := advanceRelationParenthesisQuote(value, index, quote)
		if handled {
			index, quote = next, nextQuote
			continue
		}
		if quote != 0 {
			continue
		}
		stack = recordRelationParenthesis(value[index], index, stack, matches)
	}
	return matches
}

func advanceRelationParenthesisQuote(value string, index int, quote byte) (int, byte, bool) {
	if quote != 0 {
		if value[index] == '\\' && quote != '`' && index+1 < len(value) {
			return index + 1, quote, true
		}
		if value[index] != quote {
			return index, quote, false
		}
		if index+1 < len(value) && value[index+1] == quote {
			return index + 1, quote, true
		}
		return index, 0, true
	}
	if isSQLQuote(value[index]) {
		return index, value[index], true
	}
	return index, quote, false
}

func recordRelationParenthesis(character byte, index int, stack, matches []int) []int {
	switch character {
	case '(':
		return append(stack, index)
	case ')':
		if len(stack) > 0 {
			open := stack[len(stack)-1]
			matches[open] = index
			return stack[:len(stack)-1]
		}
	}
	return stack
}
