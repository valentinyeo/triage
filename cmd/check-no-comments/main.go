package main

import (
	"fmt"
	"go/scanner"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

type comment struct {
	start int
	end   int
	text  string
}

func comments(path, text string) []comment {
	var found []comment
	switch filepath.Ext(path) {
	case ".go", ".mod":
		file := token.NewFileSet().AddFile(path, -1, len(text))
		var s scanner.Scanner
		s.Init(file, []byte(text), func(token.Position, string) {}, scanner.ScanComments)
		for {
			pos, tok, _ := s.Scan()
			if tok == token.EOF {
				break
			}
			if tok != token.COMMENT {
				continue
			}
			offset := file.Offset(pos)
			body := text[offset:]
			if strings.HasPrefix(body, "//") {
				if end := strings.IndexByte(body, '\n'); end >= 0 {
					body = body[:end]
				}
			} else if end := strings.Index(body, "*/"); end >= 0 {
				body = body[:end+2]
			}
			line := file.PositionFor(pos, false).Line
			found = append(found, comment{line, line + strings.Count(body, "\n"), body})
		}
	case ".ts", ".tsx", ".js", ".mjs", ".cjs", ".gs":
		l := jsLexer{text: text, line: 1}
		l.code(false)
		found = l.found
	case ".sql":
		found = sqlComments(text)
	case ".sh", ".bash", ".yml", ".yaml", ".toml", ".service", ".timer", ".gitignore", ".py":
		found = hashComments(text)
	case "":
		if strings.HasPrefix(text, "#!") {
			found = hashComments(text)
		}
	}
	var result []comment
	for _, c := range found {
		allowed := filepath.Ext(path) == ".mod" && strings.TrimSpace(c.text) == "// indirect"
		for _, marker := range []string{"//go:", "//nolint", "//export ", "// +build", "//line ", "@ts-", "eslint-", "/// <reference", "shellcheck ", "# noqa", "# type:", "gitleaks:allow", "trufflehog:ignore"} {
			if strings.Contains(c.text, marker) {
				allowed = true
				break
			}
		}
		if !allowed {
			result = append(result, c)
		}
	}
	return result
}

func hashComments(text string) []comment {
	var found []comment
	var quote byte
	triple := false
	line := 1
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '\n' {
			line++
		}
		if quote != 0 {
			if triple {
				if strings.HasPrefix(text[i:], strings.Repeat(string(quote), 3)) {
					quote = 0
					i += 2
				}
			} else if c == '\\' && quote != '\'' && i+1 < len(text) {
				i++
				if text[i] == '\n' {
					line++
				}
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '\'' || c == '"' || c == '`' {
			quote = c
			triple = c != '`' && strings.HasPrefix(text[i:], strings.Repeat(string(c), 3))
			if triple {
				i += 2
			}
		} else if c == '#' && (i == 0 || strings.ContainsRune(" \t\r\n", rune(text[i-1]))) {
			end := strings.IndexByte(text[i:], '\n')
			if end < 0 {
				end = len(text) - i
			}
			if !(i == 0 && strings.HasPrefix(text, "#!")) {
				found = append(found, comment{line, line, text[i : i+end]})
			}
			i += end - 1
		}
	}
	return found
}

func sqlComments(text string) []comment {
	var found []comment
	line := 1
	for i := 0; i < len(text); {
		if text[i] == '\'' || text[i] == '"' || text[i] == '`' || text[i] == '[' {
			quote := text[i]
			if quote == '[' {
				quote = ']'
			}
			i++
			for i < len(text) {
				c := text[i]
				i++
				if c == '\n' {
					line++
				}
				if c == quote {
					if i < len(text) && text[i] == quote && quote != ']' {
						i++
					} else {
						break
					}
				}
			}
		} else if strings.HasPrefix(text[i:], "--") || strings.HasPrefix(text[i:], "/*") {
			start, startLine := i, line
			block := text[i+1] == '*'
			i += 2
			for i < len(text) {
				if !block && (text[i] == '\n' || text[i] == '\r') {
					break
				}
				if block && strings.HasPrefix(text[i:], "*/") {
					i += 2
					break
				}
				if text[i] == '\n' {
					line++
				}
				i++
			}
			found = append(found, comment{startLine, line, text[start:i]})
		} else {
			if text[i] == '\n' {
				line++
			}
			i++
		}
	}
	return found
}

type jsLexer struct {
	text  string
	pos   int
	line  int
	found []comment
}

func (l *jsLexer) advance() {
	if l.pos < len(l.text) {
		if l.text[l.pos] == '\n' {
			l.line++
		}
		l.pos++
	}
}

func (l *jsLexer) quoted(quote byte) {
	l.advance()
	for l.pos < len(l.text) {
		c := l.text[l.pos]
		l.advance()
		if c == '\\' {
			l.advance()
		} else if c == quote {
			return
		}
	}
}

func (l *jsLexer) template() {
	l.advance()
	for l.pos < len(l.text) {
		switch l.text[l.pos] {
		case '\\':
			l.advance()
			l.advance()
		case '`':
			l.advance()
			return
		case '$':
			l.advance()
			if l.pos < len(l.text) && l.text[l.pos] == '{' {
				l.advance()
				l.code(true)
			}
		default:
			l.advance()
		}
	}
}

func (l *jsLexer) regex() {
	l.advance()
	class := false
	for l.pos < len(l.text) {
		c := l.text[l.pos]
		if c == '\n' || c == '\r' {
			return
		}
		l.advance()
		switch c {
		case '\\':
			l.advance()
		case '[':
			class = true
		case ']':
			class = false
		case '/':
			if !class {
				for l.pos < len(l.text) && identifierByte(l.text[l.pos]) {
					l.advance()
				}
				return
			}
		}
	}
}

func identifierByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '$' || c >= 128
}

func (l *jsLexer) code(interpolation bool) {
	allowRegex := true
	depth := 0
	for l.pos < len(l.text) {
		c := l.text[l.pos]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == '\v' || c == '\f':
			l.advance()
		case c == '\'' || c == '"':
			l.quoted(c)
			allowRegex = false
		case c == '`':
			l.template()
			allowRegex = false
		case c == '/' && l.pos+1 < len(l.text) && (l.text[l.pos+1] == '/' || l.text[l.pos+1] == '*'):
			start, line := l.pos, l.line
			block := l.text[l.pos+1] == '*'
			l.advance()
			l.advance()
			for l.pos < len(l.text) {
				if !block && (l.text[l.pos] == '\n' || l.text[l.pos] == '\r') {
					break
				}
				if block && strings.HasPrefix(l.text[l.pos:], "*/") {
					l.advance()
					l.advance()
					break
				}
				l.advance()
			}
			l.found = append(l.found, comment{line, l.line, l.text[start:l.pos]})
		case c == '/' && allowRegex:
			l.regex()
			allowRegex = false
		case c >= '0' && c <= '9' || c == '.' && l.pos+1 < len(l.text) && l.text[l.pos+1] >= '0' && l.text[l.pos+1] <= '9':
			l.pos += len(jsNumber.FindString(l.text[l.pos:]))
			allowRegex = false
		case identifierByte(c):
			start := l.pos
			for l.pos < len(l.text) && identifierByte(l.text[l.pos]) {
				l.advance()
			}
			word := l.text[start:l.pos]
			switch word {
			case "return", "typeof", "instanceof", "in", "of", "new", "delete", "void", "throw", "case", "do", "else", "yield", "await":
				allowRegex = true
			default:
				allowRegex = false
			}
		default:
			l.advance()
			if c == '}' && interpolation && depth == 0 {
				return
			}
			if c == '{' {
				depth++
			} else if c == '}' {
				depth--
			}
			allowRegex = c != ')' && c != ']' && c != '}'
		}
	}
}

var jsNumber = regexp.MustCompile(`^(?:0[xX][0-9a-fA-F_]+n?|0[bB][01_]+n?|0[oO][0-7_]+n?|(?:[0-9][0-9_]*(?:\.[0-9_]*)?|\.[0-9_]+)(?:[eE][+-]?[0-9_]+)?n?)`)

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || args[0] != "--all" {
		fmt.Fprintln(stderr, "usage: check-no-comments --all")
		return 2
	}
	files, err := exec.Command("git", "ls-files", "-z").Output()
	if err != nil {
		fmt.Fprintf(stderr, "git ls-files: %v\n", err)
		return 2
	}
	hits := 0
	for _, path := range strings.Split(string(files), "\x00") {
		if path == "" {
			continue
		}
		text, err := os.ReadFile(path)
		if err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", path, err)
			return 2
		}
		for _, c := range comments(path, string(text)) {
			preview := []rune(strings.NewReplacer("\n", " ", "\r", " ").Replace(c.text))
			if len(preview) > 100 {
				preview = preview[:100]
			}
			fmt.Fprintf(stdout, "%s:%d: code comment: %s\n", path, c.start, string(preview))
			hits++
		}
	}
	if hits > 0 {
		fmt.Fprintln(stderr, "Remove these comments: name things so the code explains itself.")
		return 1
	}
	return 0
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
