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

// State is what tend manages on this machine: the packages, services and
// files that were in the config at the last run. Anything here that later
// disappears from the config gets removed.
type State struct {
	Version      int      `json:"version"`
	Packages     []string `json:"packages"`
	Services     []string `json:"services"`
	UserServices []string `json:"user_services"`
	Files        []string `json:"files"` // absolute destination paths
	Dirs         []string `json:"dirs"`  // directories created to hold them
}

// statePath is machine-local on purpose: it describes this system, so it
// must not travel with the config repo.
func (a *App) statePath() string {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		base = filepath.Join(a.Home, ".local", "state")
	}
	return filepath.Join(base, "tend", "state.json")
}

func (a *App) loadState() (*State, error) {
	st := &State{}
	data, err := os.ReadFile(a.statePath())
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, st); err != nil {
		return nil, fmt.Errorf("%s: %w", a.statePath(), err)
	}
	return st, nil
}

func (a *App) saveState(st *State) error {
	st.Version = 1
	for _, l := range []*[]string{&st.Packages, &st.Services, &st.UserServices, &st.Files, &st.Dirs} {
		sort.Strings(*l)
	}
	data, err := json.MarshalIndent(st, "", "  ")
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
