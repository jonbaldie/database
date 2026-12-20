package mysql

import (
	"strings"
	"unicode/utf8"
)

func evalLike(value, pattern exprValue, escape string, negate bool, session *session) (exprValue, error) {
	if value.isNull() || pattern.isNull() {
		return nullValue(), nil
	}
	if err := requireCharacterLikeOperand(value); err != nil {
		return exprValue{}, err
	}
	if err := requireCharacterLikeOperand(pattern); err != nil {
		return exprValue{}, err
	}
	escapeRune, ok := likeEscapeRune(escape)
	if !ok {
		return exprValue{}, incorrectEscapeArguments()
	}
	// Binary operands compare byte-by-byte: a BINARY column value or a
	// CAST AS BINARY result carries no text collation, so the matcher never
	// folds case for it.
	fold := value.collation != collationBin && !value.binary && !pattern.binary
	matched, err := likeMatchRunes([]rune(value.render()), []rune(pattern.render()), escapeRune, fold, session)
	if err != nil {
		return exprValue{}, err
	}
	return boolValue(matched != negate), nil
}

func requireCharacterLikeOperand(value exprValue) error {
	if value.kind == valueString {
		return nil
	}
	return strictConversionError()
}

// noLikeEscape marks a disabled escape character, which MySQL selects with an
// empty ESCAPE sequence. Value and pattern runes always come from decoded
// string content, so a negative rune can never collide with pattern text.
const noLikeEscape = rune(-1)

func likeEscapeRune(escape string) (rune, bool) {
	if escape == "" {
		return noLikeEscape, true
	}
	r, size := utf8.DecodeRuneInString(escape)
	if r == utf8.RuneError || size != len(escape) {
		return 0, false
	}
	return r, true
}

func likeMatch(value, pattern string, escape rune, fold bool) bool {
	matched, _ := likeMatchRunes([]rune(value), []rune(pattern), escape, fold, nil)
	return matched
}

type likeTokenKind byte

const (
	likeLiteral likeTokenKind = iota
	likeSingle
	likeAny
)

type likeToken struct {
	kind    likeTokenKind
	literal rune
}

const likeCheckIntervalMask = 15

func likeMatchRunes(value, pattern []rune, escape rune, fold bool, session *session) (bool, error) {
	// Dynamic programming keeps one bounded row for each pattern token. A
	// percent token consumes zero or more value runes, so its row recurrence is
	// previous[i] (zero runes) or current[i-1] (one more rune). This removes the
	// recursive backtracking that made multiple percent wildcards exponential.
	tokens := tokenizeLikePattern(pattern, escape)

	valueLength := len(value)
	// Folded comparison keys for the value never change across pattern rows,
	// so build them once, and only when a folded comparison actually needs
	// one. A pattern whose literal cells all match exactly never allocates.
	var foldKeys *likeFoldKeys
	if fold && hasLikeLiteral(tokens) {
		foldKeys = &likeFoldKeys{}
	}
	previous := make([]bool, valueLength+1)
	current := make([]bool, valueLength+1)
	previous[0] = true
	for index, token := range tokens {
		if (index&likeCheckIntervalMask) == 0 && session != nil {
			if err := session.checkStatementResources(); err != nil {
				return false, err
			}
		}
		clear(current)
		applyLikeToken(token, value, foldKeys, valueLength, previous, current, fold)
		previous, current = current, previous
	}
	return previous[valueLength], nil
}

func hasLikeLiteral(tokens []likeToken) bool {
	for _, token := range tokens {
		if token.kind == likeLiteral {
			return true
		}
	}
	return false
}

func tokenizeLikePattern(pattern []rune, escape rune) []likeToken {
	tokens := make([]likeToken, 0, len(pattern))
	patternLength := len(pattern)
	for index := 0; index < patternLength; index++ {
		if pattern[index] == escape && index+1 < patternLength {
			tokens = append(tokens, likeToken{kind: likeLiteral, literal: pattern[index+1]})
			index++
			continue
		}
		switch pattern[index] {
		case '%':
			tokens = append(tokens, likeToken{kind: likeAny})
		case '_':
			tokens = append(tokens, likeToken{kind: likeSingle})
		default:
			tokens = append(tokens, likeToken{kind: likeLiteral, literal: pattern[index]})
		}
	}
	return tokens
}

func applyLikeToken(token likeToken, value []rune, foldKeys *likeFoldKeys, valueLength int, previous, current []bool, fold bool) {
	switch token.kind {
	case likeLiteral:
		fillLikeLiteralRow(token.literal, value, foldKeys, valueLength, previous, current, fold)
	case likeSingle:
		fillLikeSingleRow(valueLength, previous, current)
	case likeAny:
		fillLikeAnyRow(valueLength, previous, current)
	}
}

func fillLikeLiteralRow(want rune, value []rune, foldKeys *likeFoldKeys, valueLength int, previous, current []bool, fold bool) {
	var wantKey string
	if fold {
		wantKey = characterComparisonKey(defaultStringType, string(want))
	}
	for valueIndex := 1; valueIndex <= valueLength; valueIndex++ {
		if !previous[valueIndex-1] {
			continue
		}
		if value[valueIndex-1] == want {
			current[valueIndex] = true
		} else if fold {
			current[valueIndex] = foldKeys.keyAt(value, valueIndex-1) == wantKey
		}
	}
}

// likeFoldKeys caches folded comparison keys for one value, built on first
// use so exact-match-only patterns never pay for normalization.
type likeFoldKeys struct {
	keys  []string
	built bool
}

func (f *likeFoldKeys) keyAt(value []rune, index int) string {
	if !f.built {
		f.keys = make([]string, len(value))
		for i, r := range value {
			f.keys[i] = characterComparisonKey(defaultStringType, string(r))
		}
		f.built = true
	}
	return f.keys[index]
}

func fillLikeSingleRow(valueLength int, previous, current []bool) {
	for valueIndex := 1; valueIndex <= valueLength; valueIndex++ {
		current[valueIndex] = previous[valueIndex-1]
	}
}

func fillLikeAnyRow(valueLength int, previous, current []bool) {
	current[0] = previous[0]
	for valueIndex := 1; valueIndex <= valueLength; valueIndex++ {
		current[valueIndex] = previous[valueIndex] || current[valueIndex-1]
	}
}

func mysqlLike(value, pattern string) bool {
	return likeMatch(strings.ToLower(value), strings.ToLower(pattern), '\\', false)
}
