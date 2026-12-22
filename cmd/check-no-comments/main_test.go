package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestComments(t *testing.T) {
	tests := []struct {
		name string
		path string
		text string
		want []comment
	}{
		{"module comment", "go.mod", "module example.com/x\n// real\n", []comment{{2, 2, "// real"}}},
		{"module metadata", "go.mod", "require example.com/x v1.0.0 // indirect\n", nil},
		{"go comment", "x.go", "package p\n// real\nvar x = 1\n", []comment{{2, 2, "// real"}}},
		{"go strings", "x.go", "package p\nvar x = \"//\"\nvar y = `/* raw */ //`\n", nil},
		{"go escaped string", "x.go", "package p\nvar x = \"\\\"//\" // real\n", []comment{{2, 2, "// real"}}},
		{"go block", "x.go", "package p\n/* first\nsecond\nlast */\n", []comment{{2, 4, "/* first\nsecond\nlast */"}}},
		{"go CRLF", "x.go", "package p\r\n/* first\r\nlast */\r\n", []comment{{2, 3, "/* first\r\nlast */"}}},
		{"go physical lines", "x.go", "package p\n//line other.go:100\n// real\n", []comment{{3, 3, "// real"}}},
		{"TS URL", "x.ts", `const url = "https://example.com/a";`, nil},
		{"TS single quoted URL", "x.ts", `const url = 'https://example.com/a';`, nil},
		{"TS escaped quotes", "x.ts", `const x = "\"//"; const y = '\'/*'; // real`, []comment{{1, 1, "// real"}}},
		{"TS template and nested expression string", "x.ts", "const x = `// literal ${\"//\"}`;", nil},
		{"TS nested templates", "x.ts", "const x = `// ${`nested ${'/*'} ${\"//\"}`} tail`;\n// real", []comment{{2, 2, "// real"}}},
		{"TS escaped template", "x.ts", "const x = `\\` \\${ // text`; // real", []comment{{1, 1, "// real"}}},
		{"TS template expression comment", "x.ts", "const x = `text ${1 /* real */ + 2}`;", []comment{{1, 1, "/* real */"}}},
		{"TS template expression braces", "x.ts", "const x = `${({a: {b: `// ${\"//\"}`}}).a}`; // real", []comment{{1, 1, "// real"}}},
		{"TS template expression regex", "x.ts", "const x = `${/[/]/.test('/') ? `//` : \"//\"}`; // real", []comment{{1, 1, "// real"}}},
		{"TS escaped slash regex", "x.ts", `const r = /\/\//g;`, nil},
		{"TS regex class", "x.ts", `const r = /[/]/;`, nil},
		{"TS regex escaped class", "x.ts", `const r = /[\]/]/; // real`, []comment{{1, 1, "// real"}}},
		{"TS division", "x.ts", `a / b // real`, []comment{{1, 1, "// real"}}},
		{"TS division assignment", "x.ts", `a /= b; // real`, []comment{{1, 1, "// real"}}},
		{"TS block spanning lines", "x.ts", "let x = 1; /* first\nsecond\nlast */\n", []comment{{1, 3, "/* first\nsecond\nlast */"}}},
		{"TS comment preserves token", "x.ts", `a /* first */ / b // real`, []comment{{1, 1, "/* first */"}, {1, 1, "// real"}}},
		{"TS comment preserves regex permission", "x.ts", `return /* first */ /[/]/; // real`, []comment{{1, 1, "/* first */"}, {1, 1, "// real"}}},
		{"TS multiline template line count", "x.ts", "const x = `first\n// not a comment\n`;\n// real", []comment{{4, 4, "// real"}}},
		{"shell shebang", "x.sh", "#!/bin/sh\necho \"#x\"\n  # real\n", []comment{{3, 3, "# real"}}},
		{"shell inline hash", "x.sh", "echo x # real\necho '#x'\n", []comment{{1, 1, "# real"}}},
		{"later shebang", "x.sh", "echo x\n#!/bin/sh\n", []comment{{2, 2, "#!/bin/sh"}}},
		{"extensionless shebang", "script", "#!/bin/bash\n# real\n", []comment{{2, 2, "# real"}}},
		{"extensionless ignored", "config", "# real\n", nil},
		{"gitignore", ".gitignore", "*.log\n# real\n", []comment{{2, 2, "# real"}}},
		{"shell multiline data", "x.sh", "x=\"first\n# data\nlast\"\n# real", []comment{{4, 4, "# real"}}},
		{"TOML literal regex", "x.toml", "regex = '''[`\"' ]# data'''\n# real", []comment{{2, 2, "# real"}}},
		{"YAML inline hash", "x.yml", "value: \"# data\" # real", []comment{{1, 1, "# real"}}},
		{"SQL line", "x.sql", "SELECT 1; -- x\n", []comment{{1, 1, "-- x"}}},
		{"SQL block", "x.sql", "/* first\nlast */ SELECT 1;", []comment{{1, 2, "/* first\nlast */"}}},
		{"SQL strings", "x.sql", "SELECT '-- x', 'it''s /* data */', \"-- column\", [/* column */], `-- column`; -- real", []comment{{1, 1, "-- real"}}},
		{"SQL CRLF", "x.sql", "SELECT 1; -- x\r\n-- y", []comment{{1, 1, "-- x"}, {2, 2, "-- y"}}},
		{"copied rescan", ".github/workflows/secret-rescan.yml", "# copied\n", []comment{{1, 1, "# copied"}}},
		{"copied workflow", ".github/workflows/gitleaks.yml", "# copied\n", []comment{{1, 1, "# copied"}}},
		{"copied leak rules", ".gitleaks.toml", "# copied\n", []comment{{1, 1, "# copied"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := comments(tt.path, tt.text); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("comments() = %#v, want %#v", got, tt.want)
			}
		})
	}
	for _, keyword := range strings.Fields("return typeof instanceof in of new delete void throw case do else yield await") {
		t.Run("regex after "+keyword, func(t *testing.T) {
			text := keyword + ` /[/]/; // real`
			want := []comment{{1, 1, "// real"}}
			if got := comments("x.ts", text); !reflect.DeepEqual(got, want) {
				t.Fatalf("comments() = %#v, want %#v", got, want)
			}
		})
	}
	for _, token := range []string{"name", "123", "1.", ".5", "1e-2", "0xFF", "1_000n", "'text'", `"text"`, "`text`", "fn()", "arr[0]", "({})"} {
		t.Run("division after "+token, func(t *testing.T) {
			want := []comment{{1, 1, "// real"}}
			if got := comments("x.ts", token+" / b // real"); !reflect.DeepEqual(got, want) {
				t.Fatalf("comments() = %#v, want %#v", got, want)
			}
		})
	}
	for _, ext := range []string{".ts", ".tsx", ".js", ".mjs", ".cjs", ".gs"} {
		t.Run("JS extension "+ext, func(t *testing.T) {
			if got := comments("x"+ext, "// real"); !reflect.DeepEqual(got, []comment{{1, 1, "// real"}}) {
				t.Fatalf("comments() = %#v", got)
			}
		})
	}
	for _, ext := range []string{".sh", ".bash", ".yml", ".yaml", ".toml", ".service", ".timer", ".py"} {
		t.Run("hash extension "+ext, func(t *testing.T) {
			if got := comments("x"+ext, "  # real"); !reflect.DeepEqual(got, []comment{{1, 1, "# real"}}) {
				t.Fatalf("comments() = %#v", got)
			}
		})
	}
	for _, ext := range []string{".md", ".json", ".txt"} {
		t.Run("ignored extension "+ext, func(t *testing.T) {
			if got := comments("x"+ext, "// text\n/* text */\n# text"); len(got) != 0 {
				t.Fatalf("comments() = %#v", got)
			}
		})
	}
}

func TestAllowedDirectives(t *testing.T) {
	tests := []struct {
		path string
		text string
	}{
		{"x.go", "//go:generate tool"},
		{"x.go", "//go:embed data.txt"},
		{"x.go", "//nolint:all"},
		{"x.go", "//export Symbol"},
		{"x.go", "// +build linux"},
		{"x.go", "//line other.go:1"},
		{"x.ts", "// @ts-expect-error"},
		{"x.ts", "/* eslint-disable */"},
		{"x.ts", "/// <reference path=\"x\" />"},
		{"x.sh", "# shellcheck disable=SC2086"},
		{"x.py", "# noqa: F401"},
		{"x.py", "# type: ignore"},
		{"x.go", "// gitleaks:allow"},
		{"x.ts", "// trufflehog:ignore"},
	}
	for _, tt := range tests {
		t.Run(tt.text, func(t *testing.T) {
			if got := comments(tt.path, tt.text); len(got) != 0 {
				t.Fatalf("comments() = %#v", got)
			}
		})
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"base"}, {"--all", "extra"}, {"a", "b", "c"}} {
		var stdout, stderr bytes.Buffer
		if code := run(args, &stdout, &stderr); code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage:") {
			t.Fatalf("run(%q) = %d, stdout=%q, stderr=%q", args, code, stdout.String(), stderr.String())
		}
	}
}

func TestIntegration(t *testing.T) {
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_AUTHOR_NAME", "Test")
	t.Setenv("GIT_AUTHOR_EMAIL", "test@example.invalid")
	t.Setenv("GIT_COMMITTER_NAME", "Test")
	t.Setenv("GIT_COMMITTER_EMAIL", "test@example.invalid")
	dir := t.TempDir()
	binary := filepath.Join(dir, "check-no-comments")
	if output, err := exec.Command("go", "build", "-o", binary, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v: %s", err, output)
	}
	repo := filepath.Join(dir, "repo")
	if err := os.Mkdir(repo, 0755); err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	write := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, path), []byte(text), 0644); err != nil {
			t.Fatal(err)
		}
	}
	check := func(wantCode int, wantOut, wantErr string, args ...string) {
		t.Helper()
		cmd := exec.Command(binary, args...)
		cmd.Dir = repo
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		code := 0
		if err != nil {
			if exit, ok := err.(*exec.ExitError); ok {
				code = exit.ExitCode()
			} else {
				t.Fatal(err)
			}
		}
		if code != wantCode || stdout.String() != wantOut || stderr.String() != wantErr {
			t.Fatalf("checker %v: exit=%d stdout=%q stderr=%q; want exit=%d stdout=%q stderr=%q", args, code, stdout.String(), stderr.String(), wantCode, wantOut, wantErr)
		}
	}
	git("init", "-q")
	message := "Remove these comments: name things so the code explains itself.\n"
	write("x.go", "package p\n// x\n")
	git("add", ".")
	git("commit", "-qm", "tracked comment")
	check(1, "x.go:2: code comment: // x\n", message, "--all")
	write("x.go", "package p\n")
	check(0, "", "", "--all")
	write("x.sql", "-- x\nSELECT 1;\n")
	git("add", ".")
	check(1, "x.sql:1: code comment: -- x\n", message, "--all")
	write("x.sql", "SELECT '-- data';\n")
	write("x.go", "package p\nimport _ \"embed\"\n//go:embed data.txt\nvar data string\n")
	check(0, "", "", "--all")
	write("untracked.go", "// not tracked\n")
	check(0, "", "", "--all")
	write("preview.ts", "// "+strings.Repeat("界", 110)+"\n")
	git("add", "preview.ts")
	check(1, fmt.Sprintf("preview.ts:1: code comment: // %s\n", strings.Repeat("界", 97)), message, "--all")
	write("preview.ts", "")
	write("space name.ts", "// space\n")
	write("tab\tname.ts", "// tab\n")
	git("add", "space name.ts", "tab\tname.ts")
	check(1, "space name.ts:1: code comment: // space\ntab\tname.ts:1: code comment: // tab\n", message, "--all")
	if err := os.Remove(filepath.Join(repo, "x.sql")); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(binary, "--all")
	cmd.Dir = repo
	output, err := cmd.CombinedOutput()
	if exit, ok := err.(*exec.ExitError); !ok || exit.ExitCode() != 2 || !strings.Contains(string(output), "x.sql:") {
		t.Fatalf("missing tracked file: err=%v output=%s", err, output)
	}
}
