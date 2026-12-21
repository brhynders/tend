package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
)

type plan struct {
	cfg       *Config
	pm        *PkgMgr
	missing   []string // packages to install
	svc, usvc *svcPlan // system and user systemd units
	files     []*FileItem

	// Tracked by an earlier apply, since dropped from the config, and still
	// present on the system: what pruning removes.
	repo       *State
	rmPkgs     []string
	prune      *pruneInfo // how rmPkgs (and orphans) get removed cleanly
	rmDirs     []string   // directories we created that are now empty
	toExplicit []string   // wanted packages only installed as dependencies
	rmFiles    []string
}

// buildPlan loads the host's config and inspects the system. The package
// manager and systemd are only consulted when the config, or what an earlier
// apply left tracked, involves them.
func (a *App) buildPlan() (*plan, error) {
	cfg, err := a.loadConfig()
	if err != nil {
		return nil, err
	}
	p := &plan{cfg: cfg}
	if p.repo, err = a.loadState(); err != nil {
		return nil, err
	}

	stalePkgs := stale(p.repo.Packages, cfg.Packages, nil)
	needPM := len(cfg.Packages) > 0 || len(stalePkgs) > 0
	if needPM {
		pm, err := getPkgMgr(cfg.PackageManager)
		if err != nil {
			return nil, err
		}
		p.pm = pm
		st, err := pm.state(cfg.Packages)
		if err != nil {
			return nil, err
		}
		p.missing = st.missing
		if pm.Explain != nil {
			p.toExplicit = st.toExplicit
		}
		for _, s := range stalePkgs {
			if st.installed[s] {
				p.rmPkgs = append(p.rmPkgs, s)
			}
		}
		if p.prune, err = pm.planPrune(p.rmPkgs, cfg.Packages); err != nil {
			return nil, err
		}
	}

	p.svc = &svcPlan{wanted: cfg.Services}
	p.usvc = &svcPlan{user: true, wanted: cfg.UserServices}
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

// apply makes the machine match the host's config.
func (a *App) apply(dry, yes, noPrune bool) error {
	p, err := a.buildPlan()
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
			if err := a.saveState(p.repo); err != nil {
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
			fmt.Printf("  would write (%s): %s  (%s)\n", label, f.Dest, f.source())
			continue
		}
		if err := f.write(); err != nil {
			fmt.Printf("  FAILED    %s: %v\n", f.Dest, err)
			failed = append(failed, f.Dest)
			continue
		}
		fmt.Printf("  %-9s %s  (%s)\n", label, f.Dest, f.source())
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
