package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var varRe = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_-]*)\s*\}\}`)

// render replaces {{name}} with the variable's value. Placeholders naming an
// unknown variable are left untouched and reported; the caller treats them as
// an error. Binary files are never touched.
func render(data []byte, vars map[string]string) (out []byte, unknown []string) {
	head := data
	if len(head) > 8000 {
		head = head[:8000]
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return data, nil
	}
	seen := map[string]bool{}
	out = varRe.ReplaceAllFunc(data, func(m []byte) []byte {
		name := string(varRe.FindSubmatch(m)[1])
		if v, ok := vars[name]; ok {
			return []byte(v)
		}
		if !seen[name] {
			seen[name] = true
			unknown = append(unknown, name)
		}
		return m
	})
	return out, unknown
}

const (
	stateOK         = "ok"
	stateNew        = "new"
	stateModified   = "modified"
	stateUnreadable = "unreadable" // destination exists but needs root to read
)

// FileItem is one file a module maps onto the system.
type FileItem struct {
	Rel       string // path inside the repo, e.g. base/bashrc
	From      string // the module that provides it
	Overrides string // an earlier module whose copy this one replaces
	Dest      string
	Content   []byte // rendered
	Link      string // symlink target when the source is a symlink
	Mode      fs.FileMode
	State     string
	Unknown   []string // {{names}} that matched no variable
	Created   []string // directories write() had to create
}

// expandDest turns a destination from a files section into an absolute path:
// {{variables}} are filled in and a leading ~ becomes the home directory.
func (a *App) expandDest(dest string, vars map[string]string) (string, error) {
	out, unknown := render([]byte(dest), vars)
	if len(unknown) > 0 {
		return "", fmt.Errorf("unknown variable {{%s}} in destination %q", unknown[0], dest)
	}
	p := string(out)
	if p == "~" || strings.HasPrefix(p, "~/") {
		p = a.Home + p[1:]
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("destination %q must start with / or ~", dest)
	}
	return filepath.Clean(p), nil
}

// planFiles resolves every module's file mappings and compares each file
// with the system. A mapped folder is copied file by file. When two modules
// map to the same destination the later one wins. notes lists files that sit
// in a module folder without being mapped.
func (a *App) planFiles(cfg *Config) (items []*FileItem, notes []string, err error) {
	byDest := map[string]*FileItem{}
	var undefined []string
	add := func(mod, src, dest string, tmpl bool) error {
		rel, _ := filepath.Rel(a.Dir, src)
		it := &FileItem{Rel: rel, Dest: dest, From: mod}
		if prev := byDest[dest]; prev != nil && prev.From != mod {
			it.Overrides = prev.From
		}
		// Outside the home directory an existing file keeps its
		// permissions (think /etc/sudoers.d).
		keepMode := !strings.HasPrefix(dest, a.Home+string(filepath.Separator))
		if err := it.load(src, cfg.Vars, keepMode, tmpl); err != nil {
			return err
		}
		if len(it.Unknown) > 0 {
			undefined = append(undefined, fmt.Sprintf("%s: {{%s}}", rel, strings.Join(it.Unknown, "}}, {{")))
		}
		byDest[dest] = it
		return nil
	}

	for _, m := range cfg.Files {
		mapped := map[string]bool{moduleFile: true, ".gitkeep": true}
		for _, fm := range m.Maps {
			src := filepath.Join(m.Dir, fm.Src)
			rel, _ := filepath.Rel(m.Dir, src)
			if rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || rel == moduleFile {
				return nil, nil, fmt.Errorf("%s: source %q must be a file or folder inside the module", fm.Where, fm.Src)
			}
			mapped[strings.Split(rel, string(filepath.Separator))[0]] = true
			dest, err := a.expandDest(fm.Dest, cfg.Vars)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", fm.Where, err)
			}
			info, err := os.Lstat(src)
			if errors.Is(err, fs.ErrNotExist) {
				return nil, nil, fmt.Errorf("%s: %s does not exist in %s/", fm.Where, fm.Src, m.Name)
			}
			if err != nil {
				return nil, nil, err
			}
			if !info.IsDir() {
				if err := add(m.Name, src, dest, fm.Template); err != nil {
					return nil, nil, err
				}
				continue
			}
			err = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() || d.Name() == ".gitkeep" {
					return err
				}
				sub, _ := filepath.Rel(src, p)
				return add(m.Name, p, filepath.Join(dest, sub), fm.Template)
			})
			if err != nil {
				return nil, nil, err
			}
		}
		entries, _ := os.ReadDir(m.Dir)
		for _, e := range entries {
			if !mapped[e.Name()] {
				notes = append(notes, fmt.Sprintf("%s/%s is not listed under files or templates in %s/%s, so it is not applied",
					m.Name, e.Name(), m.Name, moduleFile))
			}
		}
	}
	if len(undefined) > 0 {
		return nil, nil, fmt.Errorf("undefined variables in templates (define them under variables in a module or the host):\n  %s",
			strings.Join(undefined, "\n  "))
	}
	for _, it := range byDest {
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Dest < items[j].Dest })
	return items, notes, nil
}

func (it *FileItem) load(src string, vars map[string]string, keepMode, tmpl bool) error {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	dinfo, derr := os.Lstat(it.Dest)

	if info.Mode()&fs.ModeSymlink != 0 {
		if it.Link, err = os.Readlink(src); err != nil {
			return err
		}
		switch cur, err := os.Readlink(it.Dest); {
		case errors.Is(derr, fs.ErrNotExist):
			it.State = stateNew
		case err == nil && cur == it.Link:
			it.State = stateOK
		default:
			it.State = stateModified
		}
		return nil
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s: not a regular file or symlink", src)
	}

	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	it.Content = data // files are copied as they are
	if tmpl {
		it.Content, it.Unknown = render(data, vars)
	}
	it.Mode = info.Mode().Perm()

	switch {
	case errors.Is(derr, fs.ErrNotExist):
		it.State = stateNew
		return nil
	case errors.Is(derr, fs.ErrPermission):
		it.State = stateUnreadable
		return nil
	case derr != nil:
		return derr
	case dinfo.IsDir():
		return fmt.Errorf("%s is a directory but %s is a file", it.Dest, it.Rel)
	}
	if dinfo.Mode().IsRegular() && keepMode {
		it.Mode = dinfo.Mode().Perm()
	}
	if !dinfo.Mode().IsRegular() { // a symlink or similar: replace it
		it.State = stateModified
		return nil
	}
	cur, err := os.ReadFile(it.Dest)
	switch {
	case errors.Is(err, fs.ErrPermission):
		it.State = stateUnreadable
	case err != nil:
		return err
	case bytes.Equal(cur, it.Content) && dinfo.Mode().Perm() == it.Mode:
		it.State = stateOK
	default:
		it.State = stateModified
	}
	return nil
}

// write puts the file in place, directly when permitted and through sudo when not.
func (it *FileItem) write() error {
	it.Created = missingDirs(it.Dest)
	err := it.writeDirect()
	if !errors.Is(err, fs.ErrPermission) {
		return err
	}
	if it.Link != "" {
		if err := runShown(priv("mkdir", "-p", filepath.Dir(it.Dest))...); err != nil {
			return err
		}
		return runShown(priv("ln", "-sfn", it.Link, it.Dest)...)
	}
	tmp, err := os.CreateTemp("", "tend-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(it.Content); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return runShown(priv("install", "-D", "-m", fmt.Sprintf("%04o", it.Mode), tmp.Name(), it.Dest)...)
}

func (it *FileItem) writeDirect() error {
	dir := filepath.Dir(it.Dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if it.Link != "" {
		tmp := it.Dest + ".tend-tmp"
		os.Remove(tmp)
		if err := os.Symlink(it.Link, tmp); err != nil {
			return err
		}
		return os.Rename(tmp, it.Dest)
	}
	tmp, err := os.CreateTemp(dir, ".tend-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(it.Content); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), it.Mode); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), it.Dest)
}

// source says which module a file comes from, for display.
func (it *FileItem) source() string {
	if it.Overrides != "" {
		return it.From + ", replaces " + it.Overrides + "'s"
	}
	return it.From
}
