package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
)

// ---- running commands ----

// priv prefixes a command with sudo unless we are already root.
func priv(args ...string) []string {
	if os.Geteuid() == 0 {
		return args
	}
	return append([]string{"sudo"}, args...)
}

// runShown echoes a command and runs it attached to the terminal, so tools
// like pacman and sudo can prompt.
func runShown(args ...string) error {
	fmt.Println("  $ " + strings.Join(args, " "))
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", args[0], err)
	}
	return nil
}

func output(args ...string) (string, error) {
	cmd := exec.Command(args[0], args[1:]...)
	cmd.Env = append(os.Environ(), "LC_ALL=C") // output gets parsed
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("%s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// ---- package managers ----

type PkgMgr struct {
	Name      string
	Kind      string   // pacman, apt or dnf: decides how removal is done
	Explain   []string // marks packages as explicitly installed (optional)
	Installed []string // lists every installed package, one per line
	Explicit  []string // lists packages the user asked for (not dependencies)
	Install   []string
	Remove    []string
	Yes       string // flag that skips confirmation
	Sudo      bool
	Clean     func(line string) string // optional per-line fixup; "" drops the line
}

func pacmanLike(bin string, sudo bool) *PkgMgr {
	return &PkgMgr{
		Name:      bin,
		Kind:      "pacman",
		Explain:   []string{"pacman", "-D", "--asexplicit"},
		Installed: []string{"pacman", "-Qq"},
		Explicit:  []string{"pacman", "-Qqe"},
		Install:   []string{bin, "-S", "--needed"},
		Remove:    []string{bin, "-Rns"}, // + config files and unneeded deps
		Yes:       "--noconfirm",
		Sudo:      sudo,
	}
}

func stripArch(s string) string { s, _, _ = strings.Cut(s, ":"); return s }

var pkgMgrs = map[string]*PkgMgr{
	"pacman": pacmanLike("pacman", true),
	"paru":   pacmanLike("paru", false),
	"yay":    pacmanLike("yay", false),
	"apt": {
		Name:      "apt",
		Kind:      "apt",
		Explain:   []string{"apt-mark", "manual"},
		Installed: []string{"dpkg-query", "-W", "-f", "${db:Status-Abbrev}\t${Package}\n"},
		Explicit:  []string{"apt-mark", "showmanual"},
		Install:   []string{"apt-get", "install"},
		Remove:    []string{"apt-get", "remove"},
		Yes:       "-y",
		Sudo:      true,
		Clean: func(l string) string {
			if status, name, ok := strings.Cut(l, "\t"); ok {
				if !strings.HasPrefix(status, "ii") {
					return ""
				}
				l = name
			}
			return stripArch(l)
		},
	},
	"dnf": {
		Name:      "dnf",
		Kind:      "dnf",
		Installed: []string{"rpm", "-qa", "--qf", "%{NAME}\n"},
		Explicit:  []string{"dnf", "repoquery", "--userinstalled", "--qf", "%{name}\n"},
		Install:   []string{"dnf", "install"},
		Remove:    []string{"dnf", "remove"},
		Yes:       "-y",
		Sudo:      true,
	},
}

func getPkgMgr(name string) (*PkgMgr, error) {
	pm, ok := pkgMgrs[name]
	if !ok {
		var names []string
		for n := range pkgMgrs {
			names = append(names, n)
		}
		sort.Strings(names)
		return nil, fmt.Errorf("unsupported package_manager %q (supported: %s)", name, strings.Join(names, ", "))
	}
	if _, err := exec.LookPath(pm.Install[0]); err != nil {
		return nil, fmt.Errorf("package manager %q is not installed here; set package_manager in config.toml or the host file", name)
	}
	return pm, nil
}

func (p *PkgMgr) list(cmd []string) (map[string]bool, error) {
	out, err := output(cmd...)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	for _, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if p.Clean != nil {
			l = p.Clean(l)
		}
		if l != "" {
			set[l] = true
		}
	}
	return set, nil
}

type pkgState struct {
	missing    []string        // wanted, not installed
	unmanaged  []string        // explicitly installed, not wanted
	toExplicit []string        // wanted, but only installed as a dependency
	installed  map[string]bool // everything installed
}

// state compares the wanted packages with what is installed.
func (p *PkgMgr) state(wanted []string) (*pkgState, error) {
	installed, err := p.list(p.Installed)
	if err != nil {
		return nil, err
	}
	explicit, err := p.list(p.Explicit)
	if err != nil {
		return nil, err
	}
	st := &pkgState{installed: installed}
	want := map[string]bool{}
	for _, w := range wanted {
		want[w] = true
		switch {
		case !installed[w]:
			st.missing = append(st.missing, w)
		case !explicit[w]:
			st.toExplicit = append(st.toExplicit, w)
		}
	}
	for e := range explicit {
		if !want[e] {
			st.unmanaged = append(st.unmanaged, e)
		}
	}
	sort.Strings(st.missing)
	sort.Strings(st.unmanaged)
	sort.Strings(st.toExplicit)
	return st, nil
}

func (p *PkgMgr) command(base []string, yes bool, pkgs []string) []string {
	cmd := append([]string{}, base...)
	if yes {
		cmd = append(cmd, p.Yes)
	}
	cmd = append(cmd, pkgs...)
	if p.Sudo {
		cmd = priv(cmd...)
	}
	return cmd
}

// ---- services (systemd) ----

// unitName normalises "sshd.service" and "sshd" to the same key.
func unitName(s string) string { return strings.TrimSuffix(s, ".service") }

// svcPlan is the state of one systemd scope: system units (services) or the
// current user's units (user_services).
type svcPlan struct {
	user    bool
	key     string // config key: services or user_services
	wanted  []string
	enable  []string // wanted, not enabled
	extra   []string // enabled, not in config
	rm      []string // tracked, dropped from config, still enabled
	left    []string // of rm, what could not be disabled
	skipped string   // why this scope could not be inspected
}

func (s *svcPlan) label() string {
	if s.user {
		return "user service"
	}
	return "service"
}

// never lists units that are enabled but were never managed.
func (s *svcPlan) never() []string { return stale(s.extra, s.rm, unitName) }

// change builds an enable/disable command: system units need root, user
// units must run as the user.
func (s *svcPlan) change(verb, unit string) []string {
	if s.user {
		return []string{"systemctl", "--user", verb, "--now", unit}
	}
	return priv("systemctl", verb, "--now", unit)
}

func systemctl(user bool, args ...string) []string {
	if user {
		return append([]string{"systemctl", "--user"}, args...)
	}
	return append([]string{"systemctl"}, args...)
}

// serviceEnabled reports whether a unit needs no `systemctl enable`, plus the
// raw state systemd gave.
func serviceEnabled(user bool, name string) (bool, string) {
	cmd := systemctl(user, "is-enabled", name)
	out, _ := exec.Command(cmd[0], cmd[1:]...).Output()
	state := strings.TrimSpace(string(out))
	switch state {
	case "enabled", "enabled-runtime", "static", "alias", "indirect", "generated":
		return true, state
	case "":
		state = "unknown"
	}
	return false, state
}

func servicesToEnable(user bool, wanted []string) []string {
	var out []string
	for _, s := range wanted {
		if ok, _ := serviceEnabled(user, s); !ok {
			out = append(out, s)
		}
	}
	return out
}

// unmanagedServices lists enabled units that the config does not mention.
func unmanagedServices(user bool, wanted []string) ([]string, error) {
	out, err := output(systemctl(user, "list-unit-files", "--type=service,timer,socket",
		"--state=enabled", "--no-legend", "--plain")...)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, w := range wanted {
		want[unitName(w)] = true
	}
	var res []string
	for _, l := range strings.Split(out, "\n") {
		f := strings.Fields(l)
		if len(f) == 0 || strings.Contains(f[0], "@.") { // skip bare templates
			continue
		}
		if n := unitName(f[0]); !want[n] {
			res = append(res, n)
		}
	}
	sort.Strings(res)
	return res, nil
}
