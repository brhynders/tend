package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// RepoState is what tend manages on this machine for one config repo: the
// packages, services and files that were in the config at the last apply.
// Anything here that later disappears from the config gets removed.
type RepoState struct {
	Host         string   `json:"host,omitempty"` // set by `tend host`; overrides the hostname
	Packages     []string `json:"packages"`
	Services     []string `json:"services"`
	UserServices []string `json:"user_services"`
	Files        []string `json:"files"` // absolute destination paths
	Dirs         []string `json:"dirs"`  // directories created to hold them
}

type stateFile struct {
	Version int                   `json:"version"`
	Default string                `json:"default,omitempty"` // repo the last init created
	Repos   map[string]*RepoState `json:"repos"`             // keyed by config directory
}

// statePath is machine-local on purpose: it describes this system, so it
// must not travel with the git repo.
func (a *App) statePath() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		base = filepath.Join(a.Home, ".local", "state")
	}
	return filepath.Join(base, "tend", "state.json")
}

func (a *App) loadState() (*stateFile, *RepoState, error) {
	sf := &stateFile{Version: 1, Repos: map[string]*RepoState{}}
	data, err := os.ReadFile(a.statePath())
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, err
	}
	if err == nil {
		if err := json.Unmarshal(data, sf); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", a.statePath(), err)
		}
		if sf.Repos == nil {
			sf.Repos = map[string]*RepoState{}
		}
	}
	repo := sf.Repos[a.Dir]
	if repo == nil {
		repo = &RepoState{}
		sf.Repos[a.Dir] = repo
	}
	return sf, repo, nil
}

func (a *App) saveState(sf *stateFile) error {
	for _, r := range sf.Repos {
		sort.Strings(r.Packages)
		sort.Strings(r.Services)
		sort.Strings(r.UserServices)
		sort.Strings(r.Files)
		sort.Strings(r.Dirs)
	}
	data, err := json.MarshalIndent(sf, "", "  ")
	if err != nil {
		return err
	}
	path := a.statePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// stale returns the tracked entries that are no longer wanted. key
// normalises names before comparing (nil for none).
func stale(tracked, wanted []string, key func(string) string) []string {
	if key == nil {
		key = func(s string) string { return s }
	}
	want := map[string]bool{}
	for _, w := range wanted {
		want[key(w)] = true
	}
	var out []string
	for _, t := range tracked {
		if !want[key(t)] {
			out = append(out, t)
		}
	}
	return out
}

// deleteFile removes a file tend put in place, through sudo if needed.
func deleteFile(path string) error {
	err := os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if errors.Is(err, fs.ErrPermission) && os.Geteuid() != 0 {
		return runShown(priv("rm", "-f", path)...)
	}
	return err
}

func confirm(question string) bool {
	fmt.Print(question + " [y/N] ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	line = strings.ToLower(strings.TrimSpace(line))
	return line == "y" || line == "yes"
}
