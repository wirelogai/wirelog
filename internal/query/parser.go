// Package query implements a pipe-based DSL parser and SQL compiler for analytics queries.
package query

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// token types
const (
	tokEOF      = "EOF"
	tokPipe     = "PIPE"
	tokString   = "STRING"
	tokNumber   = "NUMBER"
	tokDuration = "DURATION"
	tokDateTime = "DATETIME"
	tokIdent    = "IDENT"
	tokOp       = "OP"
	tokArrow    = "ARROW"
	tokComma    = "COMMA"
	tokDot      = "DOT"
	tokLParen   = "LPAREN"
	tokRParen   = "RPAREN"
	tokLBracket = "LBRACKET"
	tokRBracket = "RBRACKET"
	tokMathOp   = "MATHOP"
)

// What one query may contain. The SQL grows with these, and so does the work
// that ClickHouse does for each event.
const (
	maxQueryBytes    = 1 << 20
	maxWhereNesting  = 32
	maxFunnelSteps   = 20
	maxFunnelExclude = 10
	maxFormulaTerms  = 20
	maxGroupFields   = 32
	maxListValues    = 50_000
	maxPathDepth     = 20
)

// Repeated string constants used in error messages and parsing.
const (
	stageFrom    = "from"
	stageTo      = "to"
	stageWhere   = "where"
	stageExclude = "exclude"
	stageLast    = "last"
	stageLatest  = "latest"
	stageWindow  = "window"
	stageDepth   = "depth"
	stageBy      = "by"
	stageUnit    = "unit"
	keywordNot   = "not"
	keywordPer   = "per"
	keywordIn    = "in"
	keywordAnd   = "and"
	keywordOr    = "or"
	keywordThis  = "this"
	keywordAny   = "any"
	keywordAsc   = "asc"
	keywordDesc  = "desc"
	keywordCount = "count"
)

// Sentinel errors for the query parser.
var (
	ErrEmptyQuery        = errors.New("empty query")
	ErrUnterminatedStr   = errors.New("unterminated string")
	ErrInvalidToken      = errors.New("invalid token")
	ErrUnexpectedChar    = errors.New("unexpected character")
	ErrUnexpectedToken   = errors.New("unexpected token")
	ErrExpectedToken     = errors.New("expected token")
	ErrExpectedSource    = errors.New("expected source")
	ErrExpectedEvent     = errors.New("expected event type")
	ErrFunnelMinSteps    = errors.New("funnel requires at least 2 steps")
	ErrUnknownFunction   = errors.New("unknown function in formula")
	ErrUnknownStage      = errors.New("unknown stage")
	ErrUnknownPeriod     = errors.New("unknown period after 'this'")
	ErrExpectedOperator  = errors.New("expected operator after field")
	ErrExpectedValue     = errors.New("expected value")
	ErrExpectedAfterNot  = errors.New("expected 'in', 'contains', or 'exists' after 'not'")
	ErrExpectedValueList = errors.New("expected value list delimiter")
	ErrWhereNesting      = errors.New("where expression nesting too deep")
	ErrTooLarge          = errors.New("query too large")
)

var durationRe = regexp.MustCompile(`^\d+[mhdw]$`)
var dateTimeRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(T\d{2}:\d{2}:\d{2})?$`)

type token struct {
	typ string
	val string
	pos int
}

// tokenize splits the raw input string into a slice of tokens.
func tokenize(input string) ([]token, error) {
	var tokens []token
	i := 0
	for i < len(input) {
		// skip whitespace
		if unicode.IsSpace(rune(input[i])) {
			i++
			continue
		}

		pos := i

		// two-char operators
		if tok, advance, ok := tokenizeTwoChar(input, i, pos); ok {
			tokens = append(tokens, tok)
			i += advance
			continue
		}

		// single-char tokens
		if tok, ok := tokenizeSingleChar(input[i], pos); ok {
			tokens = append(tokens, tok)
			i++
			continue
		}

		// double-quoted string
		if input[i] == '"' {
			tok, newI, err := tokenizeString(input, i, pos)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, tok)
			i = newI
			continue
		}

		// number, duration, or datetime
		if input[i] >= '0' && input[i] <= '9' {
			tok, newI, err := tokenizeNumeric(input, i, pos)
			if err != nil {
				return nil, err
			}
			tokens = append(tokens, tok)
			i = newI
			continue
		}

		// identifier
		if tok, newI, ok := tokenizeIdent(input, i, pos); ok {
			tokens = append(tokens, tok)
			i = newI
			continue
		}

		return nil, fmt.Errorf("%w: %q at position %d", ErrUnexpectedChar, input[i], i)
	}
	tokens = append(tokens, token{tokEOF, "", len(input)})
	return tokens, nil
}

// tokenizeTwoChar attempts to match a two-character operator at position i.
// Returns the token, how many characters to advance, and whether a match was found.
func tokenizeTwoChar(input string, i, pos int) (token, int, bool) {
	if i+1 >= len(input) {
		return token{}, 0, false
	}
	two := input[i : i+2]
	switch two {
	case "!=", ">=", "<=", "!~":
		return token{tokOp, two, pos}, 2, true
	case "->":
		return token{tokArrow, two, pos}, 2, true
	}
	return token{}, 0, false
}

// tokenizeSingleChar attempts to match a single-character token.
// Returns the token and whether a match was found.
func tokenizeSingleChar(ch byte, pos int) (token, bool) {
	switch ch {
	case '|':
		return token{tokPipe, "|", pos}, true
	case ',':
		return token{tokComma, ",", pos}, true
	case '.':
		return token{tokDot, ".", pos}, true
	case '(':
		return token{tokLParen, "(", pos}, true
	case ')':
		return token{tokRParen, ")", pos}, true
	case '[':
		return token{tokLBracket, "[", pos}, true
	case ']':
		return token{tokRBracket, "]", pos}, true
	case '=', '>', '<', '~':
		return token{tokOp, string(ch), pos}, true
	case '+', '-', '/':
		return token{tokMathOp, string(ch), pos}, true
	case '*':
		// Could be math op or wildcard — context will determine
		return token{tokIdent, "*", pos}, true
	}
	return token{}, false
}

// tokenizeString extracts a double-quoted string starting at position i.
// Returns the token, the new cursor position, and any error.
func tokenizeString(input string, i, pos int) (token, int, error) {
	j := i + 1
	for j < len(input) && input[j] != '"' {
		if input[j] == '\\' && j+1 < len(input) {
			j++ // skip escaped char
		}
		j++
	}
	if j >= len(input) {
		return token{}, 0, fmt.Errorf("%w at position %d", ErrUnterminatedStr, i)
	}
	// Unescape
	raw := input[i+1 : j]
	raw = strings.ReplaceAll(raw, `\"`, `"`)
	raw = strings.ReplaceAll(raw, `\\`, `\`)
	return token{tokString, raw, pos}, j + 1, nil
}

// tokenizeNumeric extracts a number, duration, or datetime token starting at position i.
// Returns the token, the new cursor position, and any error.
func tokenizeNumeric(input string, i, pos int) (token, int, error) {
	j := i
	for j < len(input) && !unicode.IsSpace(rune(input[j])) &&
		input[j] != '|' && input[j] != ',' && input[j] != ')' && input[j] != '(' {
		j++
	}
	word := input[i:j]
	if durationRe.MatchString(word) {
		return token{tokDuration, word, pos}, j, nil
	}
	if dateTimeRe.MatchString(word) {
		return token{tokDateTime, word, pos}, j, nil
	}
	_, err := strconv.Atoi(word)
	if err == nil {
		return token{tokNumber, word, pos}, j, nil
	}
	return token{}, 0, fmt.Errorf("%w: %q at position %d", ErrInvalidToken, word, i)
}

// tokenizeIdent extracts an identifier token starting at position i.
// Returns the token, the new cursor position, and whether an identifier was found.
func tokenizeIdent(input string, i, pos int) (token, int, bool) {
	if input[i] != '_' && (input[i] < 'a' || input[i] > 'z') && (input[i] < 'A' || input[i] > 'Z') {
		return token{}, 0, false
	}
	j := i
	for j < len(input) && (input[j] == '_' || input[j] == '-' || input[j] == ':' || input[j] == '.' || input[j] == '/' ||
		(input[j] >= 'a' && input[j] <= 'z') ||
		(input[j] >= 'A' && input[j] <= 'Z') ||
		(input[j] >= '0' && input[j] <= '9')) {
		j++
	}
	return token{tokIdent, input[i:j], pos}, j, true
}

// parser holds tokenized input and a cursor position.
type parser struct {
	input      string
	tokens     []token
	pos        int
	whereDepth int
}

func newParser(input string) (*parser, error) {
	tokens, err := tokenize(input)
	if err != nil {
		return nil, err
	}
	return &parser{tokens: tokens, pos: 0, input: input}, nil
}

func (p *parser) peek() token {
	if p.pos >= len(p.tokens) {
		return token{typ: tokEOF, pos: len(p.input)}
	}
	return p.tokens[p.pos]
}

func (p *parser) advance() token {
	t := p.peek()
	if p.pos < len(p.tokens) && t.typ != tokEOF {
		p.pos++
	}
	return t
}

func (p *parser) at(typ string) bool { return p.peek().typ == typ }
func (p *parser) atVal(val string) bool {
	return p.peek().typ == tokIdent && strings.EqualFold(p.peek().val, val)
}

func (p *parser) expect(typ string) (token, error) { //nolint:unparam // token return is used by callers via _ today but kept for parser extensibility
	t := p.peek()
	if t.typ != typ {
		return t, fmt.Errorf("%w: expected %s, got %s (%q) at position %d", ErrExpectedToken, typ, t.typ, t.val, t.pos)
	}
	return p.advance(), nil
}

func (p *parser) expectVal(val string) error {
	t := p.peek()
	if !p.atVal(val) {
		return fmt.Errorf("%w: expected %q, got %q at position %d", ErrExpectedToken, val, t.val, t.pos)
	}
	p.advance()
	return nil
}

// Parse parses a pipe-based query DSL string into a Query AST.
// It returns an error if the input is empty or contains syntax errors.
func Parse(input string) (*Query, error) {
	input = strings.TrimSpace(input)
	if input == "" {
		return nil, ErrEmptyQuery
	}
	if len(input) > maxQueryBytes {
		return nil, fmt.Errorf("%w: it has %d bytes, and the maximum is %d. Use shorter value lists or several queries", ErrTooLarge, len(input), maxQueryBytes)
	}
	p, err := newParser(input)
	if err != nil {
		return nil, err
	}
	return p.parseQuery()
}

func (p *parser) parseQuery() (*Query, error) {
	// An empty name would mean every event, as * does.
	for _, t := range p.tokens {
		if t.typ == tokPipe {
			break
		}
		if t.typ == tokString && t.val == "" {
			return nil, fmt.Errorf("%w, got \"\" at position %d; use * for all events", ErrExpectedEvent, t.pos)
		}
	}
	source, err := p.parseSource()
	if err != nil {
		return nil, err
	}
	q := &Query{Source: source}

	for p.at(tokPipe) {
		p.advance() // consume |
		stage, stageErr := p.parseStage()
		if stageErr != nil {
			return nil, stageErr
		}
		q.Stages = append(q.Stages, stage)
	}

	if !p.at(tokEOF) {
		return nil, fmt.Errorf("%w: %q at position %d", ErrUnexpectedToken, p.peek().val, p.peek().pos)
	}
	formulaByCount(q)
	return q, checkStages(q)
}

func (p *parser) parseSource() (Source, error) {
	t := p.peek()

	switch {
	case t.typ == tokPipe:
		// Leading pipe: treat as wildcard (all events)
		return &EventSource{EventType: ""}, nil
	case p.atVal("funnel"):
		return p.parseFunnelSource()
	case p.atVal("retention"):
		return p.parseRetentionSource()
	case p.atVal("paths"):
		return p.parsePathSource()
	case p.atVal("sessions"):
		p.advance()
		return &SessionSource{}, nil
	case p.atVal("lifecycle"):
		return p.parseLifecycleSource()
	case p.atVal("stickiness"):
		return p.parseStickinessSource()
	case p.atVal("users"):
		p.advance()
		return &UsersSource{}, nil
	case p.atVal("inspect"):
		return p.parseInspectSource()
	case p.atVal("choice"):
		return p.parseChoiceSource()
	case p.atVal("fields"):
		p.advance()
		return &FieldsSource{}, nil
	case p.atVal("user"):
		return p.parseUserSource()
	case p.atVal("formula"):
		return p.parseFormulaSource()
	case t.typ == tokIdent && t.val == "*":
		p.advance()
		return &EventSource{EventType: ""}, nil
	case t.typ == tokString:
		p.advance()
		return &EventSource{EventType: t.val}, nil
	case t.typ == tokIdent:
		return p.parseEventSource()
	default:
		return nil, fmt.Errorf("%w (event type, funnel, retention, paths, sessions, lifecycle, stickiness, user, users, formula, or inspect), got %q at position %d", ErrExpectedSource, t.val, t.pos)
	}
}

func (p *parser) parseEventSource() (Source, error) {
	// Bare event type: "signup"
	t := p.advance()
	return &EventSource{EventType: t.val}, nil
}

func (p *parser) readDottedField() string {
	parts := []string{p.advance().val}
	for p.at(tokDot) {
		if p.pos+1 >= len(p.tokens) || (p.tokens[p.pos+1].typ != tokIdent && p.tokens[p.pos+1].typ != tokString) {
			break
		}
		p.advance() // consume .
		t := p.advance()
		parts = append(parts, t.val)
	}
	return strings.Join(parts, ".")
}

func (p *parser) parseFunnelSource() (Source, error) {
	p.advance() // consume "funnel"
	var steps []string
	var excludes []string

	// First step
	if !p.at(tokIdent) && !p.at(tokString) {
		return nil, fmt.Errorf("%w after 'funnel', got %q", ErrExpectedEvent, p.peek().val)
	}
	steps = append(steps, p.readEventName())

	// Remaining steps: -> event_type
	for p.at(tokArrow) {
		p.advance() // consume ->
		if !p.at(tokIdent) && !p.at(tokString) {
			return nil, fmt.Errorf("%w after '->', got %q", ErrExpectedEvent, p.peek().val)
		}
		steps = append(steps, p.readEventName())
		if len(steps) > maxFunnelSteps {
			return nil, fmt.Errorf("%w: a funnel can have at most %d steps", ErrTooLarge, maxFunnelSteps)
		}
	}

	if len(steps) < 2 {
		return nil, fmt.Errorf("%w, got %d", ErrFunnelMinSteps, len(steps))
	}

	if p.atVal(stageExclude) {
		p.advance() // consume "exclude"
		for {
			if !p.at(tokIdent) && !p.at(tokString) {
				return nil, fmt.Errorf("%w after 'exclude', got %q", ErrExpectedEvent, p.peek().val)
			}
			excludes = append(excludes, p.readEventName())
			if len(excludes) > maxFunnelExclude {
				return nil, fmt.Errorf("%w: a funnel can exclude at most %d events", ErrTooLarge, maxFunnelExclude)
			}
			if !p.at(tokComma) {
				break
			}
			p.advance()
		}
	}

	return &FunnelSource{Steps: steps, Excludes: excludes}, nil
}

func (p *parser) parseRetentionSource() (Source, error) {
	p.advance() // consume "retention"
	if !p.at(tokIdent) && !p.at(tokString) {
		return nil, fmt.Errorf("%w after 'retention', got %q", ErrExpectedEvent, p.peek().val)
	}
	startEvent := p.readEventName()

	returnEvent := ""
	if p.atVal("returning") {
		p.advance() // consume "returning"
		if p.atVal(keywordAny) || (p.at(tokIdent) && p.atVal("*")) {
			p.advance()
			returnEvent = ""
		} else if p.at(tokIdent) || p.at(tokString) {
			returnEvent = p.readEventName()
		}
	}

	return &RetentionSource{StartEvent: startEvent, ReturnEvent: returnEvent}, nil
}

func (p *parser) parsePathSource() (Source, error) {
	p.advance() // consume "paths"
	if !p.atVal(stageFrom) && !p.atVal(stageTo) {
		return nil, fmt.Errorf("%w: expected 'from' or 'to' after 'paths', got %q", ErrExpectedToken, p.peek().val)
	}
	direction := strings.ToLower(p.advance().val)
	if !p.at(tokIdent) && !p.at(tokString) {
		return nil, fmt.Errorf("%w after 'paths %s', got %q", ErrExpectedEvent, direction, p.peek().val)
	}
	return &PathSource{Direction: direction, EventType: p.readEventName()}, nil
}

func (p *parser) parseLifecycleSource() (Source, error) {
	p.advance() // consume "lifecycle"
	if !p.at(tokIdent) && !p.at(tokString) {
		return nil, fmt.Errorf("%w after 'lifecycle', got %q", ErrExpectedEvent, p.peek().val)
	}
	return &LifecycleSource{EventType: p.readEventName()}, nil
}

func (p *parser) parseStickinessSource() (Source, error) {
	p.advance() // consume "stickiness"
	if !p.at(tokIdent) && !p.at(tokString) {
		return nil, fmt.Errorf("%w after 'stickiness', got %q", ErrExpectedEvent, p.peek().val)
	}
	return &StickinessSource{EventType: p.readEventName()}, nil
}

func (p *parser) parseInspectSource() (Source, error) {
	p.advance() // consume "inspect"
	// Optional event type; if omitted or "*", inspect all events.
	if p.at(tokIdent) && p.peek().val == "*" {
		p.advance()
		return &InspectSource{EventType: ""}, nil
	}
	if p.at(tokIdent) || p.at(tokString) {
		return &InspectSource{EventType: p.readEventName()}, nil
	}
	// No event type specified → inspect all.
	return &InspectSource{EventType: ""}, nil
}

func (p *parser) parseChoiceSource() (Source, error) {
	p.advance()
	if !p.at(tokIdent) && !p.at(tokString) {
		return nil, fmt.Errorf("%w after 'choice', got %q", ErrExpectedEvent, p.peek().val)
	}
	return &ChoiceSource{Key: p.readEventName()}, nil
}

func (p *parser) parseUserSource() (Source, error) {
	p.advance() // consume "user"
	if !p.at(tokString) {
		return nil, fmt.Errorf("%w: expected quoted user ID after 'user', got %q", ErrExpectedToken, p.peek().val)
	}
	t := p.advance()
	return &UserSource{UserID: t.val}, nil
}

func (p *parser) parseFormulaSource() (Source, error) {
	p.advance() // consume "formula"
	expr, err := p.parseFormulaExpr()
	if err != nil {
		return nil, err
	}
	return &FormulaSource{Expr: expr}, nil
}

func (p *parser) parseFormulaExpr() (*FormulaExpr, error) {
	left, err := p.parseMetricRef()
	if err != nil {
		return nil, err
	}
	expr := &FormulaExpr{Left: left}

	for p.at(tokMathOp) || (p.at(tokIdent) && p.peek().val == "*") {
		op := p.advance().val
		right, rightErr := p.parseMetricRef()
		if rightErr != nil {
			return nil, rightErr
		}
		expr.Ops = append(expr.Ops, op)
		expr.Right = append(expr.Right, right)
		if len(expr.Right) >= maxFormulaTerms {
			return nil, fmt.Errorf("%w: a formula can have at most %d terms", ErrTooLarge, maxFormulaTerms)
		}
	}

	return expr, nil
}

func (p *parser) parseMetricRef() (*MetricRef, error) {
	// aggFunc(eventType) or aggFunc(eventType, field)
	if !p.at(tokIdent) {
		return nil, fmt.Errorf("%w: expected aggregate function, got %q", ErrExpectedToken, p.peek().val)
	}
	funcName := strings.ToLower(p.advance().val)
	switch funcName {
	case keywordCount, "unique", "sum", "avg":
		// ok
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownFunction, funcName)
	}

	_, err := p.expect(tokLParen)
	if err != nil {
		return nil, fmt.Errorf("%w: expected '(' after %s in formula", ErrExpectedToken, funcName)
	}

	// First arg: event type
	if !p.at(tokIdent) && !p.at(tokString) {
		return nil, fmt.Errorf("%w in %s(), got %q", ErrExpectedEvent, funcName, p.peek().val)
	}
	eventType := p.readEventName()

	// Optional second arg: field
	field := ""
	if p.at(tokComma) {
		p.advance()
		if !p.at(tokIdent) && !p.at(tokString) {
			return nil, fmt.Errorf("%w: expected field after comma in %s(), got %q", ErrExpectedToken, funcName, p.peek().val)
		}
		field = p.readDottedField()
	}

	_, err = p.expect(tokRParen)
	if err != nil {
		return nil, fmt.Errorf("%w: expected ')' to close %s()", ErrExpectedToken, funcName)
	}

	return &MetricRef{Func: funcName, EventType: eventType, Field: field}, nil
}

func (p *parser) readEventName() string {
	// Both string and ident tokens are handled the same way
	return p.advance().val
}

func (p *parser) parseStage() (Stage, error) {
	t := p.peek()

	switch {
	case p.atVal(stageWhere):
		return p.parseWhereStage()
	case p.atVal(stageLast):
		return p.parseLastStage()
	case p.atVal(stageFrom):
		return p.parseFromToStage()
	case p.atVal("today"), p.atVal("yesterday"):
		return p.parseShortcutTimeStage()
	case p.atVal(keywordThis):
		return p.parseThisTimeStage()
	case p.atVal(keywordCount), p.atVal("unique"), p.atVal("sum"), p.atVal("avg"),
		p.atVal("min"), p.atVal("max"), p.atVal("median"),
		p.atVal("p90"), p.atVal("p95"), p.atVal("p99"):
		return p.parseAggregateStage()
	case p.atVal(stageLatest):
		return p.parseLatestStage()
	case p.atVal("list"):
		p.advance()
		return &ListStage{}, nil
	case p.atVal(stageWindow):
		return p.parseWindowStage()
	case p.atVal(stageUnit):
		return p.parseUnitStage()
	case p.atVal(stageDepth):
		return p.parseDepthStage()
	case p.atVal("sort"):
		return p.parseSortStage()
	case p.atVal("top"), p.atVal("limit"):
		return p.parseLimitStage()
	case p.atVal(stageBy):
		return p.parseGroupByStage()
	case p.atVal("results"):
		return p.parseResultsStage()
	default:
		return nil, fmt.Errorf("%w: %q at position %d", ErrUnknownStage, t.val, t.pos)
	}
}

func (p *parser) parseWhereStage() (Stage, error) {
	p.advance() // consume "where"
	return p.parseWhereExpression()
}

func (p *parser) parseWhereExpression() (*WhereStage, error) {
	var conditions []WhereCondition
	var operators []string

	cond, err := p.parseWhereCondition()
	if err != nil {
		return nil, err
	}
	conditions = append(conditions, cond)

	for p.atVal(keywordAnd) || p.atVal(keywordOr) {
		op := strings.ToLower(p.advance().val)
		operators = append(operators, op)
		cond, condErr := p.parseWhereCondition()
		if condErr != nil {
			return nil, condErr
		}
		conditions = append(conditions, cond)
	}

	return &WhereStage{Conditions: conditions, Operators: operators}, nil
}

func (p *parser) parseWhereCondition() (WhereCondition, error) {
	if p.at(tokLParen) {
		if p.whereDepth >= maxWhereNesting {
			return WhereCondition{}, fmt.Errorf("%w: maximum depth is %d", ErrWhereNesting, maxWhereNesting)
		}
		p.advance() // consume '('
		p.whereDepth++
		group, err := p.parseWhereExpression()
		p.whereDepth--
		if err != nil {
			return WhereCondition{}, err
		}
		_, err = p.expect(tokRParen)
		if err != nil {
			return WhereCondition{}, fmt.Errorf("%w: expected ')' to close grouped where expression", ErrExpectedToken)
		}
		return WhereCondition{Group: group}, nil
	}

	if !p.at(tokIdent) && !p.at(tokString) {
		return WhereCondition{}, fmt.Errorf("%w: expected field in where expression, got %q", ErrExpectedToken, p.peek().val)
	}
	field := p.readDottedField()

	// Check for "not" prefix: "not in", "not contains", "not exists"
	if p.atVal(keywordNot) {
		return p.parseWhereNotCondition(field)
	}

	if p.atVal(keywordIn) {
		p.advance()
		values, err := p.parseValueList()
		if err != nil {
			return WhereCondition{}, err
		}
		return WhereCondition{Field: field, Operator: keywordIn, Values: values}, nil
	}

	if p.atVal("contains") {
		p.advance()
		val, err := p.expectStringOrIdent()
		if err != nil {
			return WhereCondition{}, err
		}
		return WhereCondition{Field: field, Operator: "contains", Value: val}, nil
	}

	if p.atVal("exists") {
		p.advance()
		return WhereCondition{Field: field, Operator: "exists"}, nil
	}

	// Standard operator
	if !p.at(tokOp) {
		return WhereCondition{}, fmt.Errorf("%w %q, got %q", ErrExpectedOperator, field, p.peek().val)
	}
	op := p.advance().val
	val, err := p.expectStringOrIdent()
	if err != nil {
		return WhereCondition{}, fmt.Errorf("%w after %q %s, got %q", ErrExpectedValue, field, op, p.peek().val)
	}
	return WhereCondition{Field: field, Operator: op, Value: val}, nil
}

// parseWhereNotCondition handles "not in", "not contains", and "not exists" operators.
func (p *parser) parseWhereNotCondition(field string) (WhereCondition, error) {
	p.advance() // consume "not"
	if p.atVal(keywordIn) {
		p.advance()
		values, err := p.parseValueList()
		if err != nil {
			return WhereCondition{}, err
		}
		return WhereCondition{Field: field, Operator: "not in", Values: values}, nil
	}
	if p.atVal("contains") {
		p.advance()
		val, err := p.expectStringOrIdent()
		if err != nil {
			return WhereCondition{}, err
		}
		return WhereCondition{Field: field, Operator: "not contains", Value: val}, nil
	}
	if p.atVal("exists") {
		p.advance()
		return WhereCondition{Field: field, Operator: "not exists"}, nil
	}
	return WhereCondition{}, fmt.Errorf("%w, got %q", ErrExpectedAfterNot, p.peek().val)
}

func (p *parser) parseValueList() ([]string, error) {
	open := p.peek().typ
	switch open {
	case tokLParen, tokLBracket:
		p.advance()
	default:
		return nil, fmt.Errorf("%w: expected '(' or '[' for value list", ErrExpectedValueList)
	}

	closeToken := tokRParen
	if open == tokLBracket {
		closeToken = tokRBracket
	}

	var values []string
	for {
		val, valErr := p.expectStringOrIdent()
		if valErr != nil {
			return nil, valErr
		}
		values = append(values, val)
		if len(values) > maxListValues {
			return nil, fmt.Errorf("%w: a list can have at most %d values", ErrTooLarge, maxListValues)
		}
		if !p.at(tokComma) {
			break
		}
		p.advance() // consume comma
	}
	_, err := p.expect(closeToken)
	if err != nil {
		return nil, fmt.Errorf("%w: expected %q to close value list", ErrExpectedValueList, map[string]string{
			tokRParen:   ")",
			tokRBracket: "]",
		}[closeToken])
	}
	return values, nil
}

func (p *parser) expectStringOrIdent() (string, error) {
	if p.at(tokString) {
		return p.advance().val, nil
	}
	if p.at(tokIdent) {
		return p.advance().val, nil
	}
	if p.at(tokNumber) {
		return p.advance().val, nil
	}
	return "", fmt.Errorf("%w: expected string or identifier, got %q", ErrExpectedToken, p.peek().val)
}

func (p *parser) parseLastStage() (Stage, error) {
	p.advance() // consume "last"
	if !p.at(tokDuration) {
		return nil, fmt.Errorf("%w: expected duration after 'last', got %q", ErrExpectedToken, p.peek().val)
	}
	return &TimeRangeStage{Last: p.advance().val}, nil
}

func (p *parser) parseFromToStage() (Stage, error) {
	p.advance() // consume "from"
	if !p.at(tokDateTime) {
		return nil, fmt.Errorf("%w: expected datetime after 'from', got %q", ErrExpectedToken, p.peek().val)
	}
	from := p.advance().val
	err := p.expectVal(stageTo)
	if err != nil {
		return nil, err
	}
	if !p.at(tokDateTime) {
		return nil, fmt.Errorf("%w: expected datetime after 'to', got %q", ErrExpectedToken, p.peek().val)
	}
	to := p.advance().val
	return &TimeRangeStage{From: from, To: to}, nil
}

func (p *parser) parseShortcutTimeStage() (Stage, error) {
	val := strings.ToLower(p.advance().val)
	return &TimeRangeStage{Shortcut: val}, nil
}

func (p *parser) parseThisTimeStage() (Stage, error) {
	p.advance() // consume "this"
	if !p.at(tokIdent) {
		return nil, fmt.Errorf("%w: expected 'week', 'month', 'quarter', or 'year' after 'this'", ErrExpectedToken)
	}
	period := strings.ToLower(p.advance().val)
	switch period {
	case "week", "month", "quarter", "year":
		// ok
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownPeriod, period)
	}
	return &TimeRangeStage{Shortcut: keywordThis + " " + period}, nil
}

func (p *parser) parseAggregateStage() (Stage, error) {
	funcName := strings.ToLower(p.advance().val)

	agg := &AggregateStage{Func: funcName}

	// For count, field is optional. For others, check for a field.
	if funcName != keywordCount {
		// Check if next token is a field (not "by" and not pipe/eof)
		if p.at(tokIdent) && !p.atVal(stageBy) {
			agg.Field = p.readDottedField()
		}
	}

	// Check for "by" clause
	if p.atVal(stageBy) {
		p.advance()
		groupBy, err := p.parseGroupList()
		if err != nil {
			return nil, err
		}
		agg.GroupBy = groupBy
	}

	return agg, nil
}

func (p *parser) parseLatestStage() (Stage, error) {
	p.advance() // consume "latest"
	if !p.at(tokIdent) {
		return nil, fmt.Errorf("%w: expected field after 'latest', got %q", ErrExpectedToken, p.peek().val)
	}
	field := p.readDottedField()
	perField := fieldDistinctID
	if p.atVal(keywordPer) {
		p.advance()
		if !p.at(tokIdent) {
			return nil, fmt.Errorf("%w: expected field after 'per', got %q", ErrExpectedToken, p.peek().val)
		}
		perField = p.readDottedField()
	}
	return &LatestStage{Field: field, PerField: perField}, nil
}

func (p *parser) parseGroupList() ([]string, error) {
	var fields []string
	if !p.at(tokIdent) && !p.at(tokString) {
		return nil, fmt.Errorf("%w: expected field after 'by', got %q", ErrExpectedToken, p.peek().val)
	}
	field := p.readDottedField()
	fields = append(fields, field)
	for p.at(tokComma) {
		p.advance()
		if !p.at(tokIdent) && !p.at(tokString) {
			return nil, fmt.Errorf("%w: expected field after comma, got %q", ErrExpectedToken, p.peek().val)
		}
		field = p.readDottedField()
		fields = append(fields, field)
		if len(fields) > maxGroupFields {
			return nil, fmt.Errorf("%w: results can be grouped by at most %d fields", ErrTooLarge, maxGroupFields)
		}
	}
	return fields, nil
}

func (p *parser) parseWindowStage() (Stage, error) {
	p.advance() // consume "window"
	if !p.at(tokDuration) {
		return nil, fmt.Errorf("%w: expected duration after 'window', got %q", ErrExpectedToken, p.peek().val)
	}
	return &WindowStage{Duration: p.advance().val}, nil
}

func (p *parser) parseUnitStage() (Stage, error) {
	p.advance() // consume "unit"
	if !p.at(tokIdent) && !p.at(tokString) {
		return nil, fmt.Errorf("%w after 'unit', got %q", ErrExpectedValue, p.peek().val)
	}
	return &UnitStage{Unit: strings.ToLower(p.advance().val)}, nil
}

func (p *parser) parseDepthStage() (Stage, error) {
	p.advance() // consume "depth"
	if !p.at(tokNumber) {
		return nil, fmt.Errorf("%w: expected number after 'depth', got %q", ErrExpectedToken, p.peek().val)
	}
	n, _ := strconv.Atoi(p.advance().val) //nolint:errcheck // value already validated as tokNumber
	if n > maxPathDepth {
		return nil, fmt.Errorf("%w: a path can have at most %d steps", ErrTooLarge, maxPathDepth)
	}
	return &DepthStage{N: n}, nil
}

func (p *parser) parseSortStage() (Stage, error) {
	p.advance() // consume "sort"
	if !p.at(tokIdent) && !p.at(tokString) {
		return nil, fmt.Errorf("%w: expected field after 'sort', got %q", ErrExpectedToken, p.peek().val)
	}
	field := p.readDottedField()
	dir := keywordDesc // default
	if p.atVal(keywordAsc) || p.atVal(keywordDesc) {
		dir = strings.ToLower(p.advance().val)
	}
	return &SortStage{Field: field, Direction: dir}, nil
}

func (p *parser) parseLimitStage() (Stage, error) {
	p.advance() // consume "top" or "limit"
	if !p.at(tokNumber) {
		return nil, fmt.Errorf("%w: expected number after top/limit, got %q", ErrExpectedToken, p.peek().val)
	}
	n, _ := strconv.Atoi(p.advance().val) //nolint:errcheck // value already validated as tokNumber
	return &LimitStage{N: n}, nil
}

func (p *parser) parseGroupByStage() (Stage, error) {
	p.advance() // consume "by"
	fields, err := p.parseGroupList()
	if err != nil {
		return nil, err
	}
	return &GroupByStage{Fields: fields}, nil
}

func (p *parser) parseResultsStage() (Stage, error) {
	p.advance()
	if p.at(tokIdent) || p.at(tokString) {
		name := p.readEventName()
		if name == "" {
			return nil, fmt.Errorf("%w after 'results', got \"\"", ErrExpectedEvent)
		}
		return &ResultsStage{MetricKey: name}, nil
	}
	return &ResultsStage{MetricKey: "primary"}, nil
}
