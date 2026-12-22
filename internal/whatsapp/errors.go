package whatsapp

import (
	"sort"
	"strings"
)

func SubPath(args []string) string {
	limit := 2
	if len(args) > 0 {
		if args[0] == "users" {
			limit = 3
		} else if strings.HasPrefix(args[0], "+") {
			limit = 1
		}
	}
	var parts []string
	for _, arg := range args {
		if len(parts) == limit || strings.HasPrefix(arg, "-") {
			break
		}
		parts = append(parts, arg)
	}
	return strings.Join(parts, " ")
}

func RedactStderr(stderr string, args []string) string {
	path := strings.Fields(SubPath(args))
	var values []string
	for _, arg := range args[len(path):] {
		if strings.HasPrefix(arg, "-") {
			if _, value, ok := strings.Cut(arg, "="); ok && len(value) >= 3 {
				values = append(values, value)
			}
		} else if len(arg) >= 3 {
			values = append(values, arg)
		}
	}
	sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
	for _, value := range values {
		stderr = strings.ReplaceAll(stderr, value, "[redacted]")
	}
	line, _, _ := strings.Cut(stderr, "\n")
	line = strings.TrimSpace(line)
	chars := []rune(line)
	if len(chars) > 200 {
		line = string(chars[:200])
	}
	return line
}
