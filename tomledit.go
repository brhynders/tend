package main

import (
	"fmt"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// appendToArray adds string items to the top-level array `key` in TOML source,
// editing the text in place so comments and layout are kept. The array is
// created if absent.
func appendToArray(src, key string, items []string) (string, error) {
	if len(items) == 0 {
		return src, nil
	}
	out := appendToArrayText(src, key, items)

	// Never trust a text edit: re-parse and check we got exactly what we meant.
	var before, after map[string]any
	if _, err := toml.Decode(src, &before); err != nil {
		return "", err
	}
	if _, err := toml.Decode(out, &after); err != nil {
		return "", fmt.Errorf("could not edit %q automatically (%v); add these by hand: %s", key, err, strings.Join(items, ", "))
	}
	want := append(toStrings(before[key]), items...)
	if !slices.Equal(toStrings(after[key]), want) {
		return "", fmt.Errorf("could not edit %q automatically; add these by hand: %s", key, strings.Join(items, ", "))
	}
	return out, nil
}

func toStrings(v any) []string {
	arr, _ := v.([]any)
	var out []string
	for _, x := range arr {
		out = append(out, fmt.Sprint(x))
	}
	return out
}

var tableHeaderRe = regexp.MustCompile(`(?m)^[ \t]*\[`)

func appendToArrayText(src, key string, items []string) string {
	// Top-level keys live before the first [table] header.
	top := len(src)
	if loc := tableHeaderRe.FindStringIndex(src); loc != nil {
		top = loc[0]
	}
	keyRe := regexp.MustCompile(`(?m)^[ \t]*` + regexp.QuoteMeta(key) + `[ \t]*=[ \t]*\[`)
	loc := keyRe.FindStringIndex(src[:top])
	if loc == nil {
		var b strings.Builder
		b.WriteString(key + " = [\n")
		for _, it := range items {
			b.WriteString("    " + strconv.Quote(it) + ",\n")
		}
		b.WriteString("]\n")
		head := src[:top]
		if head != "" && !strings.HasSuffix(head, "\n") {
			head += "\n"
		}
		tail := src[top:]
		if tail != "" {
			tail = "\n" + tail
		}
		return head + b.String() + tail
	}
	open := loc[1] - 1

	// Scan the array body, skipping strings and comments.
	lastEnd, comma, closeIdx := -1, false, -1
scan:
	for i := open + 1; i < len(src); i++ {
		switch src[i] {
		case '"':
			for i++; i < len(src) && src[i] != '"'; i++ {
				if src[i] == '\\' {
					i++
				}
			}
			lastEnd, comma = i+1, false
		case '\'':
			for i++; i < len(src) && src[i] != '\''; i++ {
			}
			lastEnd, comma = i+1, false
		case '#':
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case ',':
			comma = true
		case ']':
			closeIdx = i
			break scan
		}
	}
	if closeIdx < 0 || lastEnd > closeIdx {
		return src // malformed; the caller's re-parse reports it
	}

	quoted := make([]string, len(items))
	for i, it := range items {
		quoted[i] = strconv.Quote(it)
	}
	multiline := strings.Contains(src[open:closeIdx], "\n")

	if !multiline {
		switch {
		case lastEnd < 0: // empty: expand to one item per line
			return src[:open+1] + "\n    " + strings.Join(quoted, ",\n    ") + ",\n" + src[closeIdx:]
		case comma:
			return src[:closeIdx] + " " + strings.Join(quoted, ", ") + src[closeIdx:]
		default:
			return src[:lastEnd] + ", " + strings.Join(quoted, ", ") + src[lastEnd:]
		}
	}

	// Multi-line: add one line per item before the closing bracket's line.
	indent := "    "
	if lastEnd >= 0 {
		lineStart := strings.LastIndexByte(src[:lastEnd], '\n') + 1
		line := src[lineStart:lastEnd]
		indent = line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	}
	ins := closeIdx
	for ins > open+1 && strings.ContainsRune(" \t\r\n", rune(src[ins-1])) {
		ins--
	}
	var add strings.Builder
	for _, q := range quoted {
		add.WriteString("\n" + indent + q + ",")
	}
	if lastEnd >= 0 && !comma {
		return src[:lastEnd] + "," + src[lastEnd:ins] + add.String() + src[ins:]
	}
	return src[:ins] + add.String() + src[ins:]
}

// appendToArrayFile applies appendToArray to a file, creating it if needed.
func appendToArrayFile(path, header string, adds map[string][]string) error {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		data, err = []byte(header), nil
	}
	if err != nil {
		return err
	}
	src := string(data)
	for _, key := range []string{"packages", "services", "user_services"} {
		if src, err = appendToArray(src, key, adds[key]); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return os.WriteFile(path, []byte(src), 0o644)
}
