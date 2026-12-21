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

// rawFile is the on-disk shape of both config.toml and hosts/<host>.toml.
type rawFile struct {
	PackageManager string   `toml:"package_manager"`
	Packages       []string `toml:"packages"`
	Services       []string `toml:"services"`
	UserServices   []string `toml:"user_services"`
	// Either a table of name = default, or (config.toml only) a list of
	// names that every host must give a value.
	Variables any `toml:"variables"`
}

// Config is config.toml merged with the host file.
type Config struct {
	PackageManager string
	Packages       []string
	Services       []string
	UserServices   []string
	Vars           map[string]string
	HostPath       string
	HostExists     bool
}

func (a *App) configPath() string { return filepath.Join(a.Dir, "config.toml") }
func (a *App) hostPath() string   { return filepath.Join(a.Dir, "hosts", a.Host+".toml") }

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

func (a *App) loadConfig() (*Config, error) {
	base, ok, err := readTOML(a.configPath())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("no config.toml in %s (run `tend init`, or point --dir / $TEND_DIR at your config)", a.Dir)
	}
	host, hostOK, err := readTOML(a.hostPath())
	if err != nil {
		return nil, err
	}

	c := &Config{
		PackageManager: "pacman",
		Packages:       merge(base.Packages, host.Packages),
		Services:       merge(base.Services, host.Services),
		UserServices:   merge(base.UserServices, host.UserServices),
		Vars:           map[string]string{"hostname": a.Host, "user": a.User, "home": a.Home},
		HostPath:       a.hostPath(),
		HostExists:     hostOK,
	}
	if base.PackageManager != "" {
		c.PackageManager = base.PackageManager
	}
	if host.PackageManager != "" {
		c.PackageManager = host.PackageManager
	}

	var required []string
	switch v := base.Variables.(type) {
	case nil:
	case []any:
		for _, n := range v {
			s, ok := n.(string)
			if !ok {
				return nil, fmt.Errorf("%s: variables list must contain names (strings)", a.configPath())
			}
			required = append(required, s)
		}
	default:
		if err := addVars(c.Vars, v, a.configPath()); err != nil {
			return nil, err
		}
	}
	if host.Variables != nil {
		if err := addVars(c.Vars, host.Variables, a.hostPath()); err != nil {
			return nil, err
		}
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
			strings.Join(unset, ", "), a.hostPath())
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
