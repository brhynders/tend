package main

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

const moduleFile = "module.conf"

// Config is the host file merged with every module it enables.
type Config struct {
	Modules        []string // in the order they were applied
	PackageManager string
	Packages       []string
	Services       []string
	UserServices   []string
	Vars           map[string]string
	Files          []moduleFiles // per module, in the same order
}

// moduleFiles is one module's folder and its file mappings. When two modules
// map to the same destination, the later one wins.
type moduleFiles struct {
	Name string
	Dir  string
	Maps []fileMap
}

func (a *App) hostPath() string { return filepath.Join(a.Dir, a.Host+".conf") }
func (a *App) modulePath(name string) string {
	return filepath.Join(a.Dir, name, moduleFile)
}

// moduleNames lists the folders in the repo that hold a module.conf.
func (a *App) moduleNames() []string {
	matches, _ := filepath.Glob(a.modulePath("*"))
	var names []string
	for _, m := range matches {
		names = append(names, filepath.Base(filepath.Dir(m)))
	}
	sort.Strings(names)
	return names
}

// hostNames lists the .conf files in the root of the repo.
func (a *App) hostNames() []string {
	matches, _ := filepath.Glob(filepath.Join(a.Dir, "*.conf"))
	var names []string
	for _, m := range matches {
		names = append(names, strings.TrimSuffix(filepath.Base(m), ".conf"))
	}
	sort.Strings(names)
	return names
}

func badName(s string) bool {
	return s == "" || strings.ContainsAny(s, `/\`) || strings.HasPrefix(s, ".")
}

func (a *App) loadConfig() (*Config, error) {
	if badName(a.Host) {
		return nil, usageError{fmt.Sprintf("invalid host name %q", a.Host)}
	}
	host, ok, err := parseConf(a.hostPath(), hostSections)
	if err != nil {
		return nil, err
	}
	if !ok {
		names := a.hostNames()
		if len(names)+len(a.moduleNames()) == 0 {
			return nil, fmt.Errorf("no tend config in %s: create a module folder with a %s and a <host>.conf there", a.Dir, moduleFile)
		}
		if len(names) == 0 {
			return nil, fmt.Errorf("no %s.conf in %s, and no other host files there yet", a.Host, a.Dir)
		}
		return nil, fmt.Errorf("no %s.conf in %s (hosts there: %s)", a.Host, a.Dir, strings.Join(names, ", "))
	}

	c := &Config{
		PackageManager: "pacman",
		Vars:           map[string]string{"hostname": a.Host, "user": a.User, "home": a.Home},
	}
	if host.PackageManager != "" {
		c.PackageManager = host.PackageManager
	}
	// add merges lists and variables; later files add to the lists and
	// override variables.
	add := func(f *confFile) {
		c.Packages = merge(c.Packages, f.Packages)
		c.Services = merge(c.Services, f.Services)
		c.UserServices = merge(c.UserServices, f.UserServices)
		for k, v := range f.Variables {
			c.Vars[k] = v
		}
	}

	seen := map[string]bool{}
	var load func(name, from string) error
	load = func(name, from string) error {
		if seen[name] {
			return nil // already applied; also stops include cycles
		}
		seen[name] = true
		if badName(name) {
			return fmt.Errorf("%s: invalid module name %q", from, name)
		}
		path := a.modulePath(name)
		m, ok, err := parseConf(path, moduleSections)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s: no module %q (modules there: %s)", from, name, strings.Join(a.moduleNames(), ", "))
		}
		for _, dep := range m.Modules { // what a module builds on comes first
			if err := load(dep, path); err != nil {
				return err
			}
		}
		c.Modules = append(c.Modules, name)
		c.Files = append(c.Files, moduleFiles{name, filepath.Dir(path), m.Files})
		add(m)
		return nil
	}
	for _, name := range host.Modules {
		if err := load(name, a.hostPath()); err != nil {
			return nil, err
		}
	}
	add(host) // the host has the last word on variables
	return c, nil
}

// merge concatenates lists, dropping duplicates and keeping first-seen order.
func merge(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, l := range lists {
		for _, s := range l {
			if s != "" && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	return out
}
