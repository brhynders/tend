package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ---- init ----

const sampleModule = `# A module is a reusable group: packages, services and variables here, plus
# the files in this folder's dotfiles/ (-> $HOME) and etc/ (-> /etc).
# Hosts switch modules on with  modules = ["base", ...]  in <host>.toml.
# Add more folders next to this one: development/, gaming/, ... each with a
# module.toml.

packages = [
    # "git",
    # "neovim",
]

# systemd system units to enable and start (the package that ships the unit
# goes in packages; this list only switches it on)
services = [
    # "sshd",
]

# units of your own login session, enabled with systemctl --user
user_services = [
    # "syncthing",
]

# A module can build on others:
# modules = ["other"]

# Values written as {{name}} inside files under any dotfiles/ or etc/.
# Set defaults here and override them per host. {{hostname}}, {{user}} and
# {{home}} are always available.
# (Use  variables = ["name", ...]  instead to force every host to set them.)
[variables]
# font_size = "11"
`

const sampleHost = `# The machine named %q: which modules it uses, plus anything only it needs.

modules = ["base"]

%s

packages = [
]

services = [
]

user_services = [
]

# Override module variables for this machine.
[variables]
# font_size = "14"
`

// hostFileContent is a starter host file, with the package manager filled in
// when this machine clearly is not a pacman system.
func hostFileContent(name string) string {
	pmLine := `# package_manager = "pacman"   # pacman (default), paru, yay, apt, dnf`
	if _, err := exec.LookPath("pacman"); err != nil {
		for _, alt := range []struct{ bin, name string }{{"apt-get", "apt"}, {"dnf", "dnf"}} {
			if _, err := exec.LookPath(alt.bin); err == nil {
				pmLine = fmt.Sprintf("package_manager = %q   # pacman (default), paru, yay, apt, dnf", alt.name)
				break
			}
		}
	}
	return fmt.Sprintf(sampleHost, name, pmLine)
}

func (a *App) cmdInit() error {
	files := []struct{ path, content string }{
		{filepath.Join("base", "module.toml"), sampleModule},
		{filepath.Join("base", "dotfiles", ".gitkeep"), ""},
		{filepath.Join("base", "etc", ".gitkeep"), ""},
	}
	for _, f := range files {
		p := filepath.Join(a.Dir, f.path)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if _, err := os.Lstat(p); err == nil {
			fmt.Println("  exists   " + f.path)
			continue
		}
		if err := os.WriteFile(p, []byte(f.content), 0o644); err != nil {
			return err
		}
		fmt.Println("  created  " + f.path)
	}
	if _, err := os.Stat(filepath.Join(a.Dir, ".git")); err != nil {
		if err := runShown("git", "-C", a.Dir, "init", "-q"); err != nil {
			return err
		}
	}
	// Remember where the repo is, so later commands find it from anywhere.
	sf, _, err := a.loadState()
	if err != nil {
		return err
	}
	sf.Default = a.Dir
	if err := a.saveState(sf); err != nil {
		return err
	}
	fmt.Printf("\nConfig repo ready in %s\n", a.Dir)
	if a.Host == "" {
		fmt.Println("Next: name this machine with `tend host NAME` (creates NAME.toml), then edit base/module.toml.")
	} else {
		fmt.Printf("Next: edit base/module.toml and %s.toml, `tend capture` to see what this machine has, `tend apply` to apply.\n", a.Host)
	}
	return nil
}

// ---- host ----

func (a *App) cmdHost(name string, unset bool) error {
	sf, repo, err := a.loadState()
	if err != nil {
		return err
	}
	switch {
	case unset:
		repo.Host = ""
		if err := a.saveState(sf); err != nil {
			return err
		}
		fmt.Println("This machine has no host set now. Set one with `tend host NAME`.")
	case name != "":
		if strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
			return fmt.Errorf("invalid host name %q", name)
		}
		if len(a.moduleNames()) == 0 {
			return fmt.Errorf("no tend repo in %s (run `tend init`, or point --dir / $TEND_DIR at yours)", a.Dir)
		}
		path := filepath.Join(a.Dir, name+".toml")
		if _, err := os.Stat(path); err != nil {
			if err := os.WriteFile(path, []byte(hostFileContent(name)), 0o644); err != nil {
				return err
			}
			fmt.Printf("  created  %s.toml\n", name)
		}
		repo.Host = name
		if err := a.saveState(sf); err != nil {
			return err
		}
		fmt.Printf("This machine is now %q and uses %s.toml. Run `tend status` to see what that means here.\n", name, name)
	default:
		if a.Host == "" {
			fmt.Println("No host set for this machine. Set one with `tend host NAME`.")
		} else {
			fmt.Printf("%s  (%s)\n", a.Host, a.hostFrom)
		}
		if names := a.hostNames(); len(names) > 0 {
			fmt.Println()
			for _, n := range names {
				mark := "  "
				if n == a.Host {
					mark = "* "
				}
				fmt.Println(mark + n)
			}
		}
	}
	return nil
}

// ---- gathering state ----

type plan struct {
	cfg        *Config
	pm         *PkgMgr
	missing    []string // packages to install
	unmanaged  []string // explicitly installed, not in config
	svc, usvc  *svcPlan // system and user systemd units
	files      []*FileItem
	pkgSkipped string // why package state is unknown, if it is

	// Tracked by an earlier apply, since dropped from the config, and still
	// present on the system: what pruning removes.
	state      *stateFile
	repo       *RepoState
	rmPkgs     []string
	prune      *pruneInfo // how rmPkgs (and orphans) get removed cleanly
	rmDirs     []string   // directories we created that are now empty
	toExplicit []string   // wanted packages only installed as dependencies
	rmFiles    []string
}

// buildPlan inspects the system. full also gathers the "not in config" side,
// which needs the package manager and systemd even when the config is empty.
func (a *App) buildPlan(full bool) (*plan, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	p := &plan{cfg: cfg}
	if p.state, p.repo, err = a.loadState(); err != nil {
		return nil, err
	}

	stalePkgs := stale(p.repo.Packages, cfg.Packages, nil)
	needPM := len(cfg.Packages) > 0 || len(stalePkgs) > 0
	if full || needPM {
		pm, err := getPkgMgr(cfg.PackageManager)
		switch {
		case err == nil:
			p.pm = pm
			st, err := pm.state(cfg.Packages)
			if err != nil {
				return nil, err
			}
			p.missing, p.unmanaged = st.missing, st.unmanaged
			if pm.Explain != nil {
				p.toExplicit = st.toExplicit
			}
			for _, s := range stalePkgs {
				if st.installed[s] {
					p.rmPkgs = append(p.rmPkgs, s)
				}
			}
			// Only where tend manages packages at all.
			if needPM {
				if p.prune, err = pm.planPrune(p.rmPkgs, cfg.Packages); err != nil {
					return nil, err
				}
			}
		case needPM:
			return nil, err
		default:
			p.pkgSkipped = err.Error()
		}
	}

	p.svc = &svcPlan{key: "services", wanted: cfg.Services}
	p.usvc = &svcPlan{key: "user_services", user: true, wanted: cfg.UserServices}
	_, noSystemd := exec.LookPath("systemctl")
	for _, s := range p.scopes() {
		tracked := p.repo.Services
		if s.user {
			tracked = p.repo.UserServices
		}
		staleSvcs := stale(tracked, s.wanted, unitName)
		if noSystemd != nil {
			if len(s.wanted) > 0 || len(staleSvcs) > 0 {
				return nil, errors.New("services are managed but systemctl was not found")
			}
			s.skipped = "systemctl not found"
			continue
		}
		s.enable = servicesToEnable(s.user, s.wanted)
		for _, u := range staleSvcs {
			// Only units we can actually switch off; static or vanished
			// units just drop out of the state.
			if _, st := serviceEnabled(s.user, u); st == "enabled" || st == "enabled-runtime" {
				s.rm = append(s.rm, u)
			}
		}
		s.left = s.rm
		if full {
			if s.extra, err = unmanagedServices(s.user, s.wanted); err != nil {
				s.skipped = err.Error()
			}
		}
	}

	if p.files, err = a.planFiles(cfg); err != nil {
		return nil, err
	}
	var dests []string
	for _, f := range p.files {
		dests = append(dests, f.Dest)
	}
	for _, f := range stale(p.repo.Files, dests, nil) {
		if _, err := os.Lstat(f); !errors.Is(err, fs.ErrNotExist) {
			p.rmFiles = append(p.rmFiles, f)
		}
	}
	p.rmDirs = emptyTrackedDirs(p.repo.Dirs, dests, p.rmFiles)
	return p, nil
}

func (p *plan) scopes() []*svcPlan { return []*svcPlan{p.svc, p.usvc} }

func (p *plan) changedFiles() []*FileItem {
	var out []*FileItem
	for _, f := range p.files {
		if f.State != stateOK {
			out = append(out, f)
		}
	}
	return out
}

func (a *App) header(cfg *Config) {
	mods := "no modules"
	if len(cfg.Modules) > 0 {
		mods = "modules: " + strings.Join(cfg.Modules, ", ")
	}
	fmt.Printf("%s  ·  host %s (%s)  ·  %s\n\n", a.Dir, a.Host, mods, cfg.PackageManager)
}

func warnUnknown(files []*FileItem) {
	for _, f := range files {
		if len(f.Unknown) > 0 {
			fmt.Printf("  note: %s uses {{%s}} which is not a defined variable; left as is\n",
				f.Rel, strings.Join(f.Unknown, "}}, {{"))
		}
	}
}

// ---- apply ----

func (a *App) cmdApply(dry, yes, noPrune bool) error {
	p, err := a.buildPlan(false)
	if err != nil {
		return err
	}
	a.header(p.cfg)
	prune := !noPrune
	rmSvcs := len(p.svc.rm) + len(p.usvc.rm)
	removals := rmSvcs + len(p.rmFiles) + len(p.rmDirs)
	if p.prune.any() {
		removals++
	}

	if removals > 0 {
		if prune {
			fmt.Println("No longer in the config, will be removed:")
		} else {
			fmt.Println("No longer in the config, kept because of --no-prune:")
		}
		for _, s := range p.scopes() {
			for _, u := range s.rm {
				fmt.Printf("  - %s  %s\n", s.label(), u)
			}
		}
		for _, f := range p.rmFiles {
			fmt.Println("  - file     " + f)
		}
		for _, d := range p.rmDirs {
			fmt.Println("  - dir      " + d + "  (empty)")
		}
		p.prune.print(p.pm)
		fmt.Println()
		// The package manager asks for itself; services and files have no
		// other safety net.
		if prune && !dry && !yes && rmSvcs+len(p.rmFiles) > 0 &&
			!confirm("Disable these services / delete these files?") {
			return errors.New("aborted, nothing was changed (use --no-prune to apply without removing)")
		}
	}

	run := func(args ...string) error {
		if dry {
			fmt.Println("  would run: " + strings.Join(args, " "))
			return nil
		}
		return runShown(args...)
	}
	var failed []string

	// Whatever is not removed stays tracked, so a later apply still prunes it.
	leftPkgs, leftFiles := p.rmPkgs, p.rmFiles
	goneDirs := map[string]bool{}
	if !dry {
		defer func() {
			var dests []string
			for _, f := range p.files {
				dests = append(dests, f.Dest)
			}
			p.repo.Packages = merge(p.cfg.Packages, leftPkgs)
			p.repo.Services = merge(p.cfg.Services, p.svc.left)
			p.repo.UserServices = merge(p.cfg.UserServices, p.usvc.left)
			p.repo.Files = merge(dests, leftFiles)
			var dirs []string
			for _, d := range p.repo.Dirs {
				if _, err := os.Lstat(d); !goneDirs[d] && !errors.Is(err, fs.ErrNotExist) {
					dirs = append(dirs, d)
				}
			}
			for _, f := range p.files {
				dirs = append(dirs, f.Created...)
			}
			p.repo.Dirs = merge(dirs)
			if err := a.saveState(p.state); err != nil {
				fmt.Fprintln(os.Stderr, "tend: could not save state: "+err.Error())
			}
		}()
	}

	// A wanted package that is only installed as a dependency would look like
	// an orphan to the cleanup below, so claim it first.
	if len(p.toExplicit) > 0 {
		fmt.Println("Marking as explicitly installed")
		if err := run(priv(append(append([]string{}, p.pm.Explain...), p.toExplicit...)...)...); err != nil {
			return err
		}
		if prune && !dry {
			if p.prune, err = p.pm.planPrune(p.rmPkgs, p.cfg.Packages); err != nil {
				return err
			}
		}
	}

	// Removals first: services before the packages that ship their units.
	if prune && removals > 0 {
		fmt.Println("Removing")
		for _, s := range p.scopes() {
			s.left = nil
			for _, u := range s.rm {
				if err := run(s.change("disable", u)...); err != nil {
					failed = append(failed, u)
					s.left = append(s.left, u)
				}
			}
		}
		leftFiles = nil
		for _, f := range p.rmFiles {
			if dry {
				fmt.Println("  would delete: " + f)
				continue
			}
			if err := deleteFile(f); err != nil {
				fmt.Printf("  FAILED    %s: %v\n", f, err)
				failed = append(failed, f)
				leftFiles = append(leftFiles, f)
				continue
			}
			fmt.Println("  deleted   " + f)
		}
		for _, d := range p.rmDirs {
			if dry {
				fmt.Println("  would remove empty directory: " + d)
				continue
			}
			if err := removeDir(d); err != nil {
				fmt.Printf("  FAILED    %s: %v\n", d, err)
				continue // not fatal; stays tracked and is retried
			}
			goneDirs[d] = true
			fmt.Println("  removed   " + d + "/")
		}
		if p.prune.any() {
			if err := p.pm.execPrune(p.prune, yes, run); err != nil {
				return err
			}
			leftPkgs = nil
		}
	}

	fmt.Println("Packages")
	if len(p.missing) == 0 {
		fmt.Printf("  %d configured, all installed\n", len(p.cfg.Packages))
	} else if err := run(p.pm.command(p.pm.Install, yes, p.missing)...); err != nil {
		return err
	}

	fmt.Println("Files")
	changed := p.changedFiles()
	for _, f := range changed {
		label := f.State
		if f.State == stateUnreadable {
			label = "replace"
		}
		if dry {
			fmt.Printf("  would write (%s): %s\n", label, f.Dest)
			continue
		}
		if err := f.write(); err != nil {
			fmt.Printf("  FAILED    %s: %v\n", f.Dest, err)
			failed = append(failed, f.Dest)
			continue
		}
		fmt.Printf("  %-9s %s\n", label, f.Dest)
	}
	if len(changed) == 0 {
		fmt.Printf("  %d tracked, all up to date\n", len(p.files))
	}
	warnUnknown(p.files)

	fmt.Println("Services")
	for _, s := range p.scopes() {
		for _, u := range s.enable {
			if err := run(s.change("enable", u)...); err != nil {
				failed = append(failed, u)
			}
		}
	}
	if len(p.svc.enable)+len(p.usvc.enable) == 0 {
		fmt.Printf("  %d configured, all enabled\n", len(p.cfg.Services)+len(p.cfg.UserServices))
	}

	if len(failed) > 0 {
		return fmt.Errorf("apply finished with failures: %s", strings.Join(failed, ", "))
	}
	if dry {
		fmt.Println("\nDry run: nothing was changed.")
	}
	return nil
}

// ---- status / diff ----

func (a *App) cmdStatus() error {
	p, err := a.buildPlan(true)
	if err != nil {
		return err
	}
	a.header(p.cfg)
	// Present but never managed: capture's territory, not prune's.
	neverPkgs := stale(p.unmanaged, p.rmPkgs, nil)
	neverSvcs := append(p.svc.never(), p.usvc.never()...)

	fmt.Println("Packages")
	switch {
	case p.pkgSkipped != "":
		fmt.Println("  skipped: " + p.pkgSkipped)
	default:
		for _, m := range p.missing {
			fmt.Println("  + " + m + "  (not installed)")
		}
		p.prune.print(p.pm)
		fmt.Printf("  %d configured, %d to install, %d to remove, %d installed but never managed\n",
			len(p.cfg.Packages), len(p.missing), p.prune.removed(), len(neverPkgs))
	}

	for _, s := range p.scopes() {
		if s.user {
			fmt.Println("User services")
		} else {
			fmt.Println("Services")
		}
		if s.skipped != "" {
			fmt.Println("  skipped: " + s.skipped)
			continue
		}
		for _, u := range s.enable {
			_, state := serviceEnabled(s.user, u)
			fmt.Printf("  + %s  (%s)\n", u, state)
		}
		for _, u := range s.rm {
			fmt.Println("  - " + u + "  (dropped from config, will be disabled)")
		}
		fmt.Printf("  %d configured, %d to enable, %d to disable, %d enabled but never managed\n",
			len(s.wanted), len(s.enable), len(s.rm), len(s.never()))
	}

	fmt.Println("Files")
	changed := p.changedFiles()
	for _, f := range changed {
		label := f.State
		if f.State == stateUnreadable {
			label = "unknown"
		}
		from := f.From
		if f.Overrides != "" {
			from += ", replaces " + f.Overrides + "'s"
		}
		fmt.Printf("  %-9s %s  (%s)\n", label, f.Dest, from)
	}
	for _, f := range p.rmFiles {
		fmt.Printf("  %-9s %s  (dropped from config, will be deleted)\n", "-", f)
	}
	for _, d := range p.rmDirs {
		fmt.Printf("  %-9s %s/  (empty, created by tend, will be removed)\n", "-", d)
	}
	fmt.Printf("  %d tracked, %d to write, %d to delete\n", len(p.files), len(changed), len(p.rmFiles))
	warnUnknown(p.files)

	fmt.Println()
	if len(p.missing)+len(p.svc.enable)+len(p.usvc.enable)+len(changed)+len(p.svc.rm)+len(p.usvc.rm)+len(p.rmFiles)+len(p.rmDirs) == 0 && !p.prune.any() && len(p.toExplicit) == 0 {
		fmt.Println("System matches the config.")
	} else {
		fmt.Println("Run `tend apply` to apply (`tend diff` shows file changes).")
	}
	if len(neverPkgs)+len(neverSvcs) > 0 {
		fmt.Println("Run `tend capture` to list what is installed/enabled but not in the config.")
	}
	return nil
}

func (a *App) cmdDiff(paths []string) error {
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	files, err := a.planFiles(cfg)
	if err != nil {
		return err
	}
	var want []string
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		want = append(want, abs)
	}
	selected := func(f *FileItem) bool {
		if len(want) == 0 {
			return true
		}
		for _, w := range want {
			for _, c := range []string{f.Dest, filepath.Join(a.Dir, f.Rel)} {
				if c == w || strings.HasPrefix(c, w+string(filepath.Separator)) {
					return true
				}
			}
		}
		return false
	}
	shown := 0
	for _, f := range files {
		if f.State == stateOK || !selected(f) {
			continue
		}
		shown++
		switch {
		case f.Link != "":
			fmt.Printf("%s: symlink -> %s (%s)\n", f.Dest, f.Link, f.State)
		case f.State == stateUnreadable:
			fmt.Printf("%s: needs root to read, cannot diff; apply will replace it\n", f.Dest)
		default:
			if err := showDiff(f); err != nil {
				return err
			}
		}
	}
	if shown == 0 {
		fmt.Println("No file differences.")
	}
	return nil
}

func showDiff(f *FileItem) error {
	tmp, err := os.CreateTemp("", "tend-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	tmp.Write(f.Content)
	tmp.Close()
	old := f.Dest
	if f.State == stateNew {
		old = os.DevNull
	}
	cmd := exec.Command("diff", "-u", "--color=auto", "--label", f.Dest, "--label", f.Rel, old, tmp.Name())
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return nil // 1 just means "files differ"
	}
	if err == nil { // same content: only the mode differs
		fmt.Printf("%s: permissions change to %04o\n", f.Dest, f.Mode)
	}
	return err
}

// ---- capture / add ----

func (a *App) cmdCapture(write bool, module string, pkgs, svcs bool) error {
	p, err := a.buildPlan(true)
	if err != nil {
		return err
	}
	adds := map[string][]string{}
	if pkgs {
		if p.pkgSkipped != "" {
			return errors.New(p.pkgSkipped)
		}
		adds["packages"] = stale(p.unmanaged, p.rmPkgs, nil)
	}
	if svcs {
		if p.svc.skipped != "" && !pkgs {
			return errors.New(p.svc.skipped)
		}
		for _, s := range p.scopes() {
			adds[s.key] = s.never()
		}
	}
	target := p.cfg.HostPath
	if module != "" {
		target = a.modulePath(module)
		if _, err := os.Stat(target); err != nil {
			return fmt.Errorf("no module %q (modules here: %s)", module, strings.Join(a.moduleNames(), ", "))
		}
	}
	total := 0
	for _, key := range []string{"packages", "services", "user_services"} {
		items := adds[key]
		if len(items) == 0 {
			continue
		}
		total += len(items)
		what := map[string]string{"packages": "explicitly installed", "services": "enabled", "user_services": "enabled (systemctl --user)"}[key]
		fmt.Printf("# %d %s not in the config: %s\n%s = [\n", len(items), key, what, key)
		for _, it := range items {
			fmt.Printf("    %q,\n", it)
		}
		fmt.Println("]")
	}
	if total == 0 {
		fmt.Println("Nothing to capture: the config already covers this system.")
		return nil
	}
	rel, _ := filepath.Rel(a.Dir, target)
	if !write {
		fmt.Printf("\nRe-run with --write to append these to %s (or --module NAME to put them in a module).\n", rel)
		return nil
	}
	header := fmt.Sprintf("# The machine named %q.\n\n", a.Host)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if err := appendToArrayFile(target, header, adds); err != nil {
		return err
	}
	fmt.Printf("\nAppended %d entries to %s.\n", total, rel)
	fmt.Println("Trim the list BEFORE the next `tend apply`: once applied, an entry is managed,")
	fmt.Println("and deleting it from the config later uninstalls / disables it.")
	return nil
}

func (a *App) cmdAdd(paths []string, force bool, module string) error {
	cfg, err := a.loadConfig()
	if err != nil {
		return err
	}
	// Where new files go: the named module, or the host's only module.
	explicit := module != "" // --module decides, even for managed files
	if explicit {
		if _, err := os.Stat(a.modulePath(module)); err != nil {
			return fmt.Errorf("no module %q (modules here: %s)", module, strings.Join(a.moduleNames(), ", "))
		}
	} else if len(cfg.Modules) == 1 {
		module = cfg.Modules[0]
	}
	layerDir := ""
	if module != "" {
		layerDir = filepath.Dir(a.modulePath(module))
	}
	// A file that is already managed is updated where it lives, so `add`
	// never creates a second copy that shadows a module's.
	files, err := a.planFiles(cfg)
	if err != nil {
		return err
	}
	managed := map[string]string{}
	for _, f := range files {
		managed[f.Dest] = filepath.Join(a.Dir, f.Rel)
	}
	for _, p := range paths {
		abs, err := filepath.Abs(p)
		if err != nil {
			return err
		}
		err = filepath.WalkDir(abs, func(sys string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			info, err := os.Stat(sys) // follow symlinks: we store the content
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				fmt.Printf("  skipped   %s (not a regular file)\n", sys)
				return nil
			}
			dst := managed[sys]
			if dst == "" || explicit {
				if layerDir == "" {
					return fmt.Errorf("which module should %s go in? Use --module NAME (this host uses: %s)",
						sys, strings.Join(cfg.Modules, ", "))
				}
				if dst, err = a.repoPathFor(sys, layerDir); err != nil {
					return err
				}
			}
			return a.addFile(sys, dst, info.Mode().Perm(), cfg.Vars, force)
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (a *App) addFile(sys, dst string, mode fs.FileMode, vars map[string]string, force bool) error {
	rel, _ := filepath.Rel(a.Dir, dst)
	data, err := readMaybeSudo(sys)
	if err != nil {
		return err
	}
	label := "added"
	if existing, err := os.ReadFile(dst); err == nil {
		rendered, _ := render(existing, vars)
		if bytes.Equal(rendered, data) {
			fmt.Printf("  unchanged %s\n", rel)
			return nil
		}
		if !bytes.Equal(rendered, existing) && !force {
			return fmt.Errorf("%s contains {{variables}} that copying %s over it would erase; edit it by hand or use --force", rel, sys)
		}
		label = "updated"
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(dst, data, mode|0o600); err != nil {
		return err
	}
	if err := os.Chmod(dst, mode|0o600); err != nil {
		return err
	}
	fmt.Printf("  %-9s %s\n", label, rel)
	return nil
}

// ---- git ----

func (a *App) git(args ...string) []string { return append([]string{"git", "-C", a.Dir}, args...) }

func (a *App) requireRepo() error {
	if _, err := os.Stat(filepath.Join(a.Dir, ".git")); err != nil {
		return fmt.Errorf("%s is not a git repository (run `tend init`)", a.Dir)
	}
	return nil
}

func (a *App) cmdPush(msg string) error {
	if err := a.requireRepo(); err != nil {
		return err
	}
	if msg == "" {
		msg = "tend: update"
		if a.Host != "" {
			msg += " from " + a.Host
		}
	}
	if err := runShown(a.git("add", "-A")...); err != nil {
		return err
	}
	dirty, err := output(a.git("status", "--porcelain")...)
	if err != nil {
		return err
	}
	if strings.TrimSpace(dirty) == "" {
		fmt.Println("  nothing new to commit")
	} else if err := runShown(a.git("commit", "-q", "-m", msg)...); err != nil {
		return err
	}
	remotes, _ := output(a.git("remote")...)
	names := strings.Fields(remotes)
	if len(names) == 0 {
		fmt.Printf("\nCommitted locally. No git remote yet; add one, then push again:\n  git -C %s remote add origin <url>\n", a.Dir)
		return nil
	}
	if _, err := output(a.git("rev-parse", "--abbrev-ref", "@{u}")...); err != nil {
		remote := names[0]
		for _, n := range names {
			if n == "origin" {
				remote = n
			}
		}
		return runShown(a.git("push", "-u", remote, "HEAD")...)
	}
	return runShown(a.git("push")...)
}

func (a *App) cmdPull() error {
	if err := a.requireRepo(); err != nil {
		return err
	}
	if err := runShown(a.git("pull", "--rebase", "--autostash")...); err != nil {
		return err
	}
	fmt.Println("\nRun `tend status` to see what changed for this machine, `tend apply` to apply it.")
	return nil
}
