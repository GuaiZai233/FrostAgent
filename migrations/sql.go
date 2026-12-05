package migrations

import (
	"fmt"
	"strings"
)

// validateSQL checks statement boundaries without interpreting SQL expressions.
// A shared statement must be safe under both engines' lexical rules.
func validateSQL(text string, postgres bool) error {
	lexer := sqlLexer{text: text, postgres: postgres}
	var head []string
	var trigger, routine, body bool
	var caseDepth int
	atStart := true
	for token := lexer.next(); token != ""; token = lexer.next() {
		switch token {
		case ";":
			atStart = true
			if !body {
				head = head[:0]
				trigger, routine = false, false
			}
			continue
		case "END":
			if body {
				if caseDepth > 0 {
					caseDepth--
				} else if atStart {
					body = false
					trigger, routine = false, false
					atStart = false
					continue
				}
			}
		case "CASE":
			if body {
				caseDepth++
			}
		}

		if atStart {
			// Compound bodies have their own statement boundaries. Only END
			// may close the body, and it is handled above before this check.
			command := token
			switch token {
			case "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE", "ABORT":
			case "START", "PREPARE", "SET":
				lookahead := lexer
				if lookahead.next() == "TRANSACTION" {
					command += " TRANSACTION"
				} else {
					command = ""
				}
			default:
				command = ""
			}
			if command != "" {
				return fmt.Errorf("transaction-control statement %s is not allowed", command)
			}
		}
		atStart = false

		// Only CREATE TRIGGER (SQLite) and CREATE FUNCTION/PROCEDURE
		// (PostgreSQL BEGIN ATOMIC bodies) may open a bare BEGIN block.
		if len(head) < 4 {
			head = append(head, token)
			trigger = !postgres && (hasSQLPrefix(head, "CREATE", "TRIGGER") ||
				hasSQLPrefix(head, "CREATE", "TEMP", "TRIGGER") || hasSQLPrefix(head, "CREATE", "TEMPORARY", "TRIGGER"))
			routine = postgres && (hasSQLPrefix(head, "CREATE", "FUNCTION") ||
				hasSQLPrefix(head, "CREATE", "PROCEDURE") || hasSQLPrefix(head, "CREATE", "OR", "REPLACE", "FUNCTION") ||
				hasSQLPrefix(head, "CREATE", "OR", "REPLACE", "PROCEDURE"))
		}
		if token == "BEGIN" && !body {
			lookahead := lexer
			if trigger || (routine && lookahead.next() == "ATOMIC") {
				body = true
			}
		}
	}
	return nil
}

func hasSQLPrefix(head []string, words ...string) bool {
	if len(head) < len(words) {
		return false
	}
	for i, word := range words {
		if head[i] != word {
			return false
		}
	}
	return true
}

type sqlLexer struct {
	text     string
	postgres bool
}

func (l *sqlLexer) next() string {
	l.skipTrivia()
	if l.text == "" {
		return ""
	}
	c := l.text[0]
	switch {
	case c == '\'' || c == '"' || (!l.postgres && c == '`'):
		l.skipQuoted(1, c, false)
	case !l.postgres && c == '[':
		l.skipQuoted(1, ']', false)
	case l.postgres && (c == 'e' || c == 'E') && strings.HasPrefix(l.text[1:], "'"):
		l.skipQuoted(2, '\'', true)
	case l.postgres && c == '$' && dollarDelimiter(l.text) != "":
		delimiter := dollarDelimiter(l.text)
		_, rest, _ := strings.Cut(l.text[len(delimiter):], delimiter)
		l.text = rest
	case sqlWordByte(c):
		end := 1
		for end < len(l.text) && (sqlWordByte(l.text[end]) || l.text[end] == '$') {
			end++
		}
		word := strings.ToUpper(l.text[:end])
		l.text = l.text[end:]
		return word
	default:
		l.text = l.text[1:]
		if c == ';' {
			return ";"
		}
	}
	return "?"
}

func (l *sqlLexer) skipTrivia() {
	for {
		l.text = strings.TrimLeft(l.text, " \t\r\n\v\f")
		switch {
		case strings.HasPrefix(l.text, "\xef\xbb\xbf"): // UTF-8 byte order mark
			l.text = l.text[3:]
		case strings.HasPrefix(l.text, "--"):
			breaks := "\n"
			if l.postgres {
				breaks = "\r\n"
			}
			end := strings.IndexAny(l.text[2:], breaks)
			if end < 0 {
				l.text = ""
				return
			}
			l.text = l.text[2+end:]
		case strings.HasPrefix(l.text, "/*"):
			l.skipBlockComment()
		default:
			return
		}
	}
}

func (l *sqlLexer) skipBlockComment() {
	depth := 1
	l.text = l.text[2:]
	for len(l.text) > 0 && depth > 0 {
		switch {
		case strings.HasPrefix(l.text, "*/"):
			depth--
			l.text = l.text[2:]
		case l.postgres && strings.HasPrefix(l.text, "/*"):
			depth++
			l.text = l.text[2:]
		default:
			l.text = l.text[1:]
		}
	}
}

func (l *sqlLexer) skipQuoted(start int, quote byte, backslashEscapes bool) {
	for i := start; i < len(l.text); i++ {
		switch {
		case backslashEscapes && l.text[i] == '\\':
			i++
		case l.text[i] == quote:
			if quote != ']' && i+1 < len(l.text) && l.text[i+1] == quote {
				i++
				continue
			}
			l.text = l.text[i+1:]
			return
		}
	}
	l.text = ""
}

func dollarDelimiter(text string) string {
	if strings.HasPrefix(text, "$$") {
		return "$$"
	}
	if len(text) < 2 || !sqlWordByte(text[1]) || (text[1] >= '0' && text[1] <= '9') {
		return ""
	}
	end := 2
	for end < len(text) && sqlWordByte(text[end]) {
		end++
	}
	if end < len(text) && text[end] == '$' {
		return text[:end+1]
	}
	return ""
}

func sqlWordByte(c byte) bool {
	return c >= 0x80 || c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}
