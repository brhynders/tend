package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"strings"
)

// The .conf format, used for hosts and modules alike:
//
//	# a comment
//	package_manager paru
//	modules base gaming
//
//	packages
//	  git
//	  neovim  ripgrep      # several per line is fine
//
//	files
//	  bashrc     -> ~/.bashrc                    # copied as it is
//	  kitty.conf => ~/.config/kitty/kitty.conf   # {{variables}} filled in
//
//	variables
//	  font_size = 14
//
// A line that starts in the first column opens a section and may carry
// entries after the name. Indented lines add entries to the open section.

// confFile is one parsed host or module file.
type confFile struct {
	PackageManager string
	Modules        []string
	Packages       []string
	Services       []string
	UserServices   []string
	Variables      map[string]string
	Files          []fileMap
}

// fileMap is one "source -> destination" line of a module's files section.
type fileMap struct {
	Src, Dest string
	Template  bool   // written with =>: fill in {{variables}}
	Where     string // file:line, for error messages
}

var (
	hostSections   = []string{"package_manager", "modules", "packages", "services", "user_services", "variables"}
	moduleSections = []string{"modules", "packages", "services", "user_services", "files", "variables"}
	varNameRe      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)
)

// parseConf reads a .conf file. allowed lists the sections this kind of file
// may contain. The bool reports whether the file exists.
func parseConf(path string, allowed []string) (*confFile, bool, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	c := &confFile{Variables: map[string]string{}}
	section := ""
	seenManager := false
	for n, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimRight(raw, " \t\r")
		body := strings.TrimSpace(line)
		if body == "" || body[0] == '#' {
			continue
		}
		fail := func(format string, args ...any) (*confFile, bool, error) {
			return nil, true, fmt.Errorf("%s:%d: %s", path, n+1, fmt.Sprintf(format, args...))
		}
		if line[0] != ' ' && line[0] != '\t' {
			section, body = body, ""
			if i := strings.IndexAny(section, " \t"); i >= 0 {
				section, body = section[:i], strings.TrimSpace(section[i:])
			}
			ok := false
			for _, a := range allowed {
				ok = ok || a == section
			}
			if !ok {
				return fail("unknown section %q (allowed here: %s)", section, strings.Join(allowed, ", "))
			}
			if body == "" {
				continue
			}
		} else if section == "" {
			return fail("indented line before any section")
		}

		switch section {
		case "variables":
			// No inline comments: values such as #1e1e2e are common.
			name, value, ok := strings.Cut(body, "=")
			name, value = strings.TrimSpace(name), strings.TrimSpace(value)
			if !ok || !varNameRe.MatchString(name) {
				return fail("expected  name = value")
			}
			if len(value) >= 2 && value[0] == '"' && value[len(value)-1] == '"' {
				value = value[1 : len(value)-1] // quotes keep surrounding spaces
			}
			c.Variables[name] = value
		case "files":
			// The first arrow splits the line: -> copies, => is a template.
			i, j := strings.Index(body, "->"), strings.Index(body, "=>")
			tmpl := j >= 0 && (i < 0 || j < i)
			if tmpl {
				i = j
			}
			ok, src, dest := i >= 0, "", ""
			if ok {
				src, dest = body[:i], body[i+2:]
			}
			src, dest = strings.TrimSpace(src), strings.TrimSpace(dest)
			if !ok || src == "" || dest == "" {
				return fail("expected  source -> destination  (or => for a template)")
			}
			c.Files = append(c.Files, fileMap{src, dest, tmpl, fmt.Sprintf("%s:%d", path, n+1)})
		default:
			if i := strings.Index(" "+body, " #"); i >= 0 {
				body = body[:max(i-1, 0)] // trailing comment
			}
			words := strings.Fields(body)
			switch section {
			case "package_manager":
				if len(words) != 1 || seenManager {
					return fail("package_manager takes exactly one name")
				}
				c.PackageManager, seenManager = words[0], true
			case "modules":
				c.Modules = append(c.Modules, words...)
			case "packages":
				c.Packages = append(c.Packages, words...)
			case "services":
				c.Services = append(c.Services, words...)
			case "user_services":
				c.UserServices = append(c.UserServices, words...)
			}
		}
	}
	return c, true, nil
}
