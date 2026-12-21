package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var varRe = regexp.MustCompile(`\{\{\s*([A-Za-z_][A-Za-z0-9_-]*)\s*\}\}`)

// render replaces {{name}} with the variable's value. Placeholders naming an
// unknown variable are left untouched and reported, so files that use {{ }}
// for their own purposes survive. Binary files are never touched.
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

// FileItem is one file in dotfiles/ or etc/ and where it goes.
type FileItem struct {
	Rel       string // path inside the repo, e.g. modules/base/dotfiles/.bashrc
	From      string // the module that provides it, or "host"
	Overrides string // an earlier layer whose copy this one replaces
	Dest      string
	Content   []byte // rendered
	Link      string // symlink target when the source is a symlink
	Mode      fs.FileMode
	State     string
	Unknown   []string // {{names}} that matched no variable
	Created   []string // directories write() had to create
}

// planFiles collects dotfiles/ and etc/ from every layer (modules, then the
// host) and compares each file with the system. When two layers provide the
// same destination the later one wins.
func (a *App) planFiles(cfg *Config) ([]*FileItem, error) {
	byDest := map[string]*FileItem{}
	roots := []struct {
		name, dest string
		keepMode   bool
	}{
		{"dotfiles", a.Home, false},
		// For /etc an existing file keeps its permissions (think sudoers.d).
		{"etc", a.Etc, true},
	}
	for _, l := range cfg.Layers {
		for _, r := range roots {
			base := filepath.Join(l.Dir, r.name)
			err := filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
				if err != nil {
					if p == base && errors.Is(err, fs.ErrNotExist) {
						return nil
					}
					return err
				}
				if d.IsDir() || d.Name() == ".gitkeep" {
					return nil
				}
				rel, _ := filepath.Rel(base, p)
				repoRel, _ := filepath.Rel(a.Dir, p)
				it := &FileItem{Rel: repoRel, Dest: filepath.Join(r.dest, rel), From: l.Name}
				if prev := byDest[it.Dest]; prev != nil {
					it.Overrides = prev.From
				}
				if err := it.load(p, cfg.Vars, r.keepMode); err != nil {
					return err
				}
				byDest[it.Dest] = it
				return nil
			})
			if err != nil {
				return nil, err
			}
		}
	}
	var items []*FileItem
	for _, it := range byDest {
		items = append(items, it)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Dest < items[j].Dest })
	return items, nil
}

func (it *FileItem) load(src string, vars map[string]string, keepMode bool) error {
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
	it.Content, it.Unknown = render(data, vars)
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

// readMaybeSudo reads a file, going through sudo if we lack permission.
func readMaybeSudo(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrPermission) && os.Geteuid() != 0 {
		fmt.Println("  $ sudo cat " + path)
		cmd := exec.Command("sudo", "cat", path)
		cmd.Stdin, cmd.Stderr = os.Stdin, os.Stderr
		return cmd.Output()
	}
	return data, err
}

// repoPathFor maps a system path to its place inside a module or host folder.
func (a *App) repoPathFor(abs, layerDir string) (string, error) {
	for _, r := range []struct{ root, name string }{{a.Etc, "etc"}, {a.Home, "dotfiles"}} {
		if rel, ok := strings.CutPrefix(abs, r.root+string(filepath.Separator)); ok {
			return filepath.Join(layerDir, r.name, rel), nil
		}
	}
	return "", fmt.Errorf("%s is not under %s or %s", abs, a.Home, a.Etc)
}
