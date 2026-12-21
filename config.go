package main

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// rawFile is the on-disk shape of both <module>/module.toml and <host>.toml,
// which sit side by side in the root of the repo.
type rawFile struct {
	Modules        []string `toml:"modules"`
	PackageManager string   `toml:"package_manager"`
	Packages       []string `toml:"packages"`
	Services       []string `toml:"services"`
	UserServices   []string `toml:"user_services"`
	// Either a table of name = default, or (modules only) a list of names
	// that the host must give a value.
	Variables any `toml:"variables"`
}

// Config is the host file merged with every module it enables.
type Config struct {
	Modules        []string // in the order they were applied
	PackageManager string
	Packages       []string
	Services       []string
	UserServices   []string
	Vars           map[string]string
	HostPath       string
	// Layers are the folders that contribute dotfiles/ and etc/: each
	// module in order. A later module's file replaces an earlier one with
	// the same destination.
	Layers []layer
}

type layer struct {
	Name string // module name
	Dir  string
}

func (a *App) hostPath() string { return filepath.Join(a.Dir, a.Host+".toml") }
func (a *App) modulePath(name string) string {
	return filepath.Join(a.Dir, name, "module.toml")
}

// folderNames lists the folders matched by a glob for their config file,
// e.g. */module.toml -> the module names.
func folderNames(pattern string) []string {
	matches, _ := filepath.Glob(pattern)
	var names []string
	for _, m := range matches {
		names = append(names, filepath.Base(filepath.Dir(m)))
	}
	sort.Strings(names)
	return names
}

func (a *App) hostNames() []string {
	matches, _ := filepath.Glob(filepath.Join(a.Dir, "*.toml"))
	var names []string
	for _, m := range matches {
		names = append(names, strings.TrimSuffix(filepath.Base(m), ".toml"))
	}
	sort.Strings(names)
	return names
}

func readTOML(path string) (*rawFile, bool, error) {
	var f rawFile
	md, err := toml.DecodeFile(path, &f)
	if errors.Is(err, fs.ErrNotExist) {
		return &f, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("%s: %w", path, err)
	}
	for _, k := range md.Undecoded() {
		if k[0] != "variables" { // free-form table, decoded by hand
			return nil, false, fmt.Errorf("%s: unknown key %q", path, k.String())
		}
	}
	return &f, true, nil
}

// moduleNames lists the modules that exist in the repo.
func (a *App) moduleNames() []string {
	return folderNames(a.modulePath("*"))
}

func (a *App) loadConfig() (*Config, error) {
	if a.Host == "" {
		if len(a.moduleNames()) == 0 {
			return nil, fmt.Errorf("no tend repo in %s (run `tend init`, or point --dir / $TEND_DIR at yours)", a.Dir)
		}
		hint := ""
		if names := a.hostNames(); len(names) > 0 {
			hint = " (hosts here: " + strings.Join(names, ", ") + ")"
		}
		return nil, fmt.Errorf("this machine has no host set: run `tend host NAME`%s", hint)
	}
	host, ok, err := readTOML(a.hostPath())
	if err != nil {
		return nil, err
	}
	if !ok {
		if len(a.hostNames())+len(a.moduleNames()) == 0 {
			return nil, fmt.Errorf("no tend repo in %s (run `tend init`, or point --dir / $TEND_DIR at yours)", a.Dir)
		}
		return nil, fmt.Errorf("no %s.toml in %s: `tend host %s` creates it, or pick another host", a.Host, a.Dir, a.Host)
	}

	c := &Config{
		Vars:     map[string]string{"hostname": a.Host, "user": a.User, "home": a.Home},
		HostPath: a.hostPath(),
	}
	var required []string
	seen := map[string]bool{}

	// add merges one file into the config. Later files add to the lists and
	// override variables.
	add := func(f *rawFile, path string, isHost bool) error {
		c.Packages = merge(c.Packages, f.Packages)
		c.Services = merge(c.Services, f.Services)
		c.UserServices = merge(c.UserServices, f.UserServices)
		if f.PackageManager != "" && (isHost || c.PackageManager == "") {
			c.PackageManager = f.PackageManager
		}
		switch v := f.Variables.(type) {
		case nil:
		case []any:
			if isHost {
				return fmt.Errorf("%s: variables must be a [variables] table of name = value", path)
			}
			for _, n := range v {
				s, ok := n.(string)
				if !ok {
					return fmt.Errorf("%s: variables list must contain names (strings)", path)
				}
				required = append(required, s)
			}
		default:
			return addVars(c.Vars, v, path)
		}
		return nil
	}

	var load func(name, from string) error
	load = func(name, from string) error {
		if seen[name] {
			return nil // already applied; also stops include cycles
		}
		seen[name] = true
		if name == "" || strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
			return fmt.Errorf("%s: invalid module name %q", from, name)
		}
		path := a.modulePath(name)
		m, ok, err := readTOML(path)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%s: no module %q (modules here: %s)", from, name, strings.Join(a.moduleNames(), ", "))
		}
		for _, dep := range m.Modules { // what a module builds on comes first
			if err := load(dep, path); err != nil {
				return err
			}
		}
		c.Modules = append(c.Modules, name)
		c.Layers = append(c.Layers, layer{name, filepath.Dir(path)})
		return add(m, path, false)
	}
	for _, name := range host.Modules {
		if err := load(name, a.hostPath()); err != nil {
			return nil, err
		}
	}
	if err := add(host, a.hostPath(), true); err != nil {
		return nil, err
	}
	if c.PackageManager == "" {
		c.PackageManager = "pacman"
	}

	var unset []string
	for _, n := range required {
		if _, ok := c.Vars[n]; !ok {
			unset = append(unset, n)
		}
	}
	if len(unset) > 0 {
		sort.Strings(unset)
		return nil, fmt.Errorf("no value for variable(s) %s: set them under [variables] in %s",
			strings.Join(merge(unset), ", "), a.hostPath())
	}
	return c, nil
}

func addVars(dst map[string]string, v any, path string) error {
	m, ok := v.(map[string]any)
	if !ok {
		return fmt.Errorf("%s: variables must be a [variables] table of name = value", path)
	}
	for k, val := range m {
		switch val.(type) {
		case string, int64, float64, bool:
			dst[k] = fmt.Sprint(val)
		default:
			return fmt.Errorf("%s: variable %q must be a string, number or boolean", path, k)
		}
	}
	return nil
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
