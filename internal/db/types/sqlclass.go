package types

import (
	"slices"
	"strings"
	"unicode"
)

// StatementKind is a coarse classification of a SQL statement, used to decide
// whether it can be simulated or explained without changing data.
type StatementKind int

const (
	// StmtUnknown covers anything we cannot prove safe: multiple statements,
	// unterminated quotes, procedure calls, transaction control, GRANT, SET, etc.
	StmtUnknown StatementKind = iota
	// StmtRead is a statement that only reads data (SELECT, SHOW, WITH … SELECT, …).
	StmtRead
	// StmtDML modifies rows (INSERT, UPDATE, DELETE, REPLACE, MERGE, WITH … DELETE).
	StmtDML
	// StmtDDL changes schema (CREATE, DROP, ALTER, TRUNCATE, RENAME, SELECT … INTO).
	StmtDDL
)

func (k StatementKind) String() string {
	switch k {
	case StmtRead:
		return "read"
	case StmtDML:
		return "dml"
	case StmtDDL:
		return "ddl"
	default:
		return "unknown"
	}
}

// StatementInfo describes a classified SQL input.
type StatementInfo struct {
	Kind StatementKind
	// Verb is the leading keyword in upper case (e.g. "SELECT", "WITH"); empty if none.
	Verb string
	// Body is the single statement with leading comments and the trailing ';' removed.
	// Empty when the input does not contain exactly one statement.
	Body string
}

var (
	readVerbs = map[string]bool{
		"SELECT": true, "SHOW": true, "DESCRIBE": true, "DESC": true,
		"VALUES": true, "TABLE": true,
	}
	dmlVerbs = map[string]bool{
		"INSERT": true, "UPDATE": true, "DELETE": true, "REPLACE": true, "MERGE": true, "UPSERT": true,
	}
	ddlVerbs = map[string]bool{
		"CREATE": true, "DROP": true, "ALTER": true, "TRUNCATE": true, "RENAME": true, "COMMENT": true,
	}
)

// ClassifyStatement classifies a SQL input. Anything that is not exactly one
// statement, or that cannot be lexed unambiguously, is StmtUnknown.
func ClassifyStatement(query string) StatementInfo {
	// Backslash escapes inside '…' differ between dialects (MySQL honours them,
	// standard SQL does not). Lex both ways and only trust a result both agree on,
	// so a crafted string cannot hide a second statement.
	stdStmts, stdWords, okStd := lexStatements(query, false)
	bsStmts, bsWords, okBs := lexStatements(query, true)
	if !okStd || !okBs || len(stdStmts) != 1 || len(bsStmts) != 1 {
		return StatementInfo{Kind: StmtUnknown}
	}

	kindStd, verb := classifyWords(stdWords[0])
	kindBs, _ := classifyWords(bsWords[0])
	if kindStd != kindBs {
		return StatementInfo{Kind: StmtUnknown, Verb: verb}
	}
	return StatementInfo{Kind: kindStd, Verb: verb, Body: stdStmts[0]}
}

// Explainable reports whether EXPLAIN can be safely prefixed to the statement.
func (s StatementInfo) Explainable() bool {
	return s.Kind == StmtRead || s.Kind == StmtDML
}

// classifyWords classifies a statement from its upper-cased keywords/identifiers
// (string literals and quoted identifiers already removed).
func classifyWords(words []string) (StatementKind, string) {
	if len(words) == 0 {
		return StmtUnknown, ""
	}
	verb := words[0]
	has := func(w string) bool { return slices.Contains(words[1:], w) }

	switch {
	case verb == "SELECT":
		// SELECT … INTO creates a table (Postgres/MSSQL) or writes a file (MySQL).
		if has("INTO") {
			return StmtDDL, verb
		}
		return StmtRead, verb
	case verb == "WITH":
		for _, w := range words[1:] {
			if dmlVerbs[w] {
				return StmtDML, verb
			}
		}
		if has("INTO") {
			return StmtDDL, verb
		}
		return StmtRead, verb
	case verb == "EXPLAIN":
		// EXPLAIN ANALYZE executes the statement (MySQL 8, Postgres).
		if has("ANALYZE") || has("ANALYSE") {
			return StmtUnknown, verb
		}
		return StmtRead, verb
	case verb == "PRAGMA":
		// PRAGMA name = value writes; PRAGMA name / name(arg) reads.
		if has("=") {
			return StmtUnknown, verb
		}
		return StmtRead, verb
	case readVerbs[verb]:
		return StmtRead, verb
	case dmlVerbs[verb]:
		return StmtDML, verb
	case ddlVerbs[verb]:
		return StmtDDL, verb
	default:
		return StmtUnknown, verb
	}
}

// lexStatements splits input into statements, dropping comments and statements
// that are empty after comment removal. For each statement it also returns its
// upper-cased words (with literals and quoted identifiers removed, and '='
// kept as a word). ok is false if a quote or comment is left unterminated.
func lexStatements(input string, backslashEscapes bool) (stmts []string, words [][]string, ok bool) {
	var (
		cur      strings.Builder // statement text, leading comments dropped
		curWords []string
		word     strings.Builder
		hasToken bool
	)
	flushWord := func() {
		if word.Len() > 0 {
			curWords = append(curWords, strings.ToUpper(word.String()))
			word.Reset()
		}
	}
	flushStmt := func() {
		flushWord()
		if hasToken {
			stmts = append(stmts, strings.TrimSpace(cur.String()))
			words = append(words, curWords)
		}
		cur.Reset()
		curWords = nil
		hasToken = false
	}

	r := []rune(input)
	n := len(r)
	for i := 0; i < n; i++ {
		c := r[i]
		switch {
		case c == '-' && i+1 < n && r[i+1] == '-':
			flushWord()
			for i < n && r[i] != '\n' {
				i++
			}
			if hasToken {
				cur.WriteRune(' ')
			}
		case c == '/' && i+1 < n && r[i+1] == '*':
			flushWord()
			end := indexRunes(r, i+2, []rune("*/"))
			if end < 0 {
				return nil, nil, false
			}
			i = end + 1 // loop increment moves past the closing '/'
			if hasToken {
				cur.WriteRune(' ')
			}
		case c == '\'' || c == '"' || c == '`' || c == '[':
			flushWord()
			closer := c
			if c == '[' {
				closer = ']'
			}
			start := i
			i++
			closed := false
			for i < n {
				if backslashEscapes && c == '\'' && r[i] == '\\' {
					i += 2
					continue
				}
				if r[i] == closer {
					// Doubled closer is an escaped quote ('' , "" , ]] ).
					if i+1 < n && r[i+1] == closer {
						i += 2
						continue
					}
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, nil, false
			}
			cur.WriteString(string(r[start : i+1]))
			hasToken = true
		case c == '$':
			// Postgres dollar quoting: $$…$$ or $tag$…$tag$ (tag not starting with a digit).
			j := i + 1
			for j < n && (r[j] == '_' || unicode.IsLetter(r[j]) || (j > i+1 && unicode.IsDigit(r[j]))) {
				j++
			}
			if j < n && r[j] == '$' {
				flushWord()
				tag := r[i : j+1]
				end := indexRunes(r, j+1, tag)
				if end < 0 {
					return nil, nil, false
				}
				closeAt := end + len(tag) - 1
				cur.WriteString(string(r[i : closeAt+1]))
				hasToken = true
				i = closeAt
			} else {
				word.WriteRune(c)
				cur.WriteRune(c)
				hasToken = true
			}
		case c == ';':
			flushStmt()
		case unicode.IsLetter(c) || unicode.IsDigit(c) || c == '_':
			word.WriteRune(c)
			cur.WriteRune(c)
			hasToken = true
		case unicode.IsSpace(c):
			flushWord()
			if hasToken {
				cur.WriteRune(c)
			}
		default:
			flushWord()
			if c == '=' {
				curWords = append(curWords, "=")
			}
			cur.WriteRune(c)
			hasToken = true
		}
	}
	flushStmt()
	return stmts, words, true
}

// indexRunes returns the index of pat in r at or after from, or -1.
func indexRunes(r []rune, from int, pat []rune) int {
	for i := from; i+len(pat) <= len(r); i++ {
		match := true
		for k := range pat {
			if r[i+k] != pat[k] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

// UnsafeSimulationResult builds the result returned when a statement cannot be
// simulated without risking a permanent change.
func UnsafeSimulationResult(query string, info StatementInfo, reason string, durationMs float64) *SimulationResult {
	return &SimulationResult{
		Query:      query,
		IsMutation: info.Kind != StmtRead,
		DurationMs: durationMs,
		Success:    false,
		Error:      "Simulation refused: " + reason + " Nothing was executed.",
	}
}

// UnsafeSimulationReason explains why a statement of this kind cannot be simulated.
func UnsafeSimulationReason(info StatementInfo, engineName string) string {
	switch info.Kind {
	case StmtDDL:
		return engineName + " commits schema changes (" + info.Verb + ") immediately, so they cannot be rolled back."
	default:
		if info.Verb == "" {
			return "the input must be exactly one complete statement."
		}
		return "\"" + info.Verb + "\" statements, multiple statements and transaction control cannot be safely rolled back."
	}
}

// ExplainRefusedResult is returned when a statement cannot be safely prefixed
// with EXPLAIN (e.g. multiple statements, or input that would become EXPLAIN ANALYZE).
func ExplainRefusedResult(info StatementInfo) *QueryPlanResult {
	msg := "Explain supports a single SELECT, INSERT, UPDATE or DELETE statement."
	if info.Verb != "" {
		msg += " Got: " + info.Verb + "."
	}
	return &QueryPlanResult{Success: false, Error: msg}
}
