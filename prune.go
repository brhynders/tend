package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Clean removal of packages.
//
// The rule that keeps this from breaking the system: tend never removes a
// package that something still installed depends on, and never removes a
// protected package. A dropped package that is still needed is only demoted
// to "installed as a dependency", so the package manager cleans it up itself
// once nothing needs it. Everything else that is dropped goes, together with
// the dependencies only it needed, its config files, and any orphans.

// pacmanProtected are never removed on pacman systems, whether dropped from
// the config directly or pulled in by another removal.
var pacmanProtected = []string{
	"base", "filesystem", "glibc", "bash", "coreutils", "util-linux", "shadow", "pam", "sudo",
	"pacman", "systemd", "systemd-libs", "systemd-sysvcompat",
	"linux", "linux-lts", "linux-zen", "linux-hardened", "linux-firmware",
	"mkinitcpio", "dracut", "grub", "efibootmgr", "cryptsetup", "lvm2", "e2fsprogs", "btrfs-progs",
}

type pruneInfo struct {
	remove     []string // dropped packages to uninstall
	keep       []string // dropped but still needed by other packages
	protected  []string // dropped but never removed by tend
	orphans    []string // dependencies nothing needs any more
	extra      []string // further dependencies the removal frees up
	blocked    []string // protected packages the removal would take with it
	previewErr error    // the full removal set could not be computed
}

func (i *pruneInfo) any() bool {
	return i != nil && len(i.remove)+len(i.keep)+len(i.protected)+len(i.orphans) > 0
}

func (i *pruneInfo) removed() int {
	if i == nil {
		return 0
	}
	return len(i.remove) + len(i.orphans) + len(i.extra)
}

func (i *pruneInfo) print(pm *PkgMgr) {
	if i == nil {
		return
	}
	note := ""
	if pm.Kind == "apt" {
		note = "  (apt keeps it if another package still needs it)"
	}
	for _, s := range i.remove {
		fmt.Println("  - package  " + s + note)
	}
	for _, s := range i.keep {
		fmt.Println("  ~ package  " + s + "  (other packages still need it: kept, as a dependency)")
	}
	for _, s := range i.protected {
		fmt.Println("  ! package  " + s + "  (protected: tend never removes it; do it by hand if you mean it)")
	}
	if len(i.orphans) > 0 {
		fmt.Println("  - orphaned dependencies: " + strings.Join(i.orphans, " "))
	}
	if len(i.extra) > 0 {
		fmt.Println("  - dependencies nothing else needs: " + strings.Join(i.extra, " "))
	}
	if len(i.blocked) > 0 {
		fmt.Println("  ! this would also remove protected " + strings.Join(i.blocked, ", ") + ": no packages will be removed")
	}
}

func toSet(list []string) map[string]bool {
	set := map[string]bool{}
	for _, s := range list {
		set[s] = true
	}
	return set
}

// planPrune works out, without changing anything, what removing the dropped
// packages cleanly involves.
func (p *PkgMgr) planPrune(dropped, wanted []string) (*pruneInfo, error) {
	info := &pruneInfo{}
	want := toSet(wanted)
	prot, err := p.protectedSet()
	if err != nil {
		return nil, err
	}
	var drop []string
	for _, d := range dropped {
		if prot[d] {
			info.protected = append(info.protected, d)
		} else {
			drop = append(drop, d)
		}
	}
	keepable := func(list []string) (out []string) {
		for _, s := range list {
			if !want[s] && !prot[s] {
				out = append(out, s)
			}
		}
		sort.Strings(out)
		return out
	}

	switch p.Kind {
	case "pacman":
		// Exits non-zero with no output when there are no orphans.
		out, _ := output("pacman", "-Qdtq")
		orphans := keepable(strings.Fields(out))
		cand := merge(drop, orphans)
		if len(cand) == 0 {
			return info, nil
		}
		qi, err := output(append([]string{"pacman", "-Qi"}, cand...)...)
		if err != nil {
			return nil, err
		}
		removable := removableSet(cand, parseRequiredBy(qi))
		for _, d := range drop {
			if removable[d] {
				info.remove = append(info.remove, d)
			} else {
				info.keep = append(info.keep, d)
			}
		}
		for _, o := range orphans {
			if removable[o] && !toSet(drop)[o] {
				info.orphans = append(info.orphans, o)
			}
		}
		targets := merge(info.remove, info.orphans)
		if len(targets) == 0 {
			return info, nil
		}
		// Ask pacman for the complete transaction, cascaded dependencies included.
		full, err := output(append([]string{"pacman", "-Rns", "--print", "--print-format", "%n"}, targets...)...)
		if err != nil {
			info.previewErr = err
			return info, nil
		}
		isTarget := toSet(targets)
		for _, n := range strings.Fields(full) {
			switch {
			case prot[n]:
				info.blocked = append(info.blocked, n)
			case !isTarget[n] && !want[n]:
				info.extra = append(info.extra, n)
			}
		}
		sort.Strings(info.extra)

	case "apt":
		info.remove = drop
		out, err := output("apt-get", "-s", "autoremove", "--purge")
		if err != nil {
			return nil, err
		}
		var orphans []string
		for _, l := range strings.Split(out, "\n") {
			if f := strings.Fields(l); len(f) >= 2 && (f[0] == "Purg" || f[0] == "Remv") {
				orphans = append(orphans, stripArch(f[1]))
			}
		}
		info.orphans = keepable(orphans)

	default: // dnf removes unused dependencies as part of `dnf remove`
		info.remove = drop
	}
	return info, nil
}

// execPrune carries out a plan from planPrune.
func (p *PkgMgr) execPrune(info *pruneInfo, yes bool, run func(...string) error) error {
	switch p.Kind {
	case "pacman":
		if len(info.blocked) > 0 {
			return fmt.Errorf("removing packages would also remove protected %s; nothing removed", strings.Join(info.blocked, ", "))
		}
		if info.previewErr != nil && yes {
			return fmt.Errorf("could not check what the removal would take with it (%v); rerun without --yes to review it in pacman", info.previewErr)
		}
		if len(info.keep) > 0 {
			if err := run(priv(append([]string{"pacman", "-D", "--asdeps"}, info.keep...)...)...); err != nil {
				return err
			}
		}
		if targets := merge(info.remove, info.orphans); len(targets) > 0 {
			return run(p.command(p.Remove, yes, targets)...)
		}
	case "apt":
		// Hand the packages back to apt and let autoremove decide: it never
		// removes anything that is still depended on.
		if len(info.remove) > 0 {
			if err := run(priv(append([]string{"apt-mark", "auto"}, info.remove...)...)...); err != nil {
				return err
			}
		}
		if len(info.remove)+len(info.orphans) > 0 {
			return run(p.command([]string{"apt-get", "autoremove", "--purge"}, yes, nil)...)
		}
	default:
		if len(info.remove) > 0 {
			return run(p.command(p.Remove, yes, info.remove)...)
		}
	}
	return nil
}

func (p *PkgMgr) protectedSet() (map[string]bool, error) {
	set := map[string]bool{p.Name: true}
	switch p.Kind {
	case "pacman":
		for _, s := range pacmanProtected {
			set[s] = true
		}
	case "apt":
		out, err := output("dpkg-query", "-W", "-f", "${Essential}\t${Priority}\t${Package}\n")
		if err != nil {
			return nil, err
		}
		for _, l := range strings.Split(out, "\n") {
			f := strings.Split(l, "\t")
			if len(f) == 3 && (f[0] == "yes" || f[1] == "required" || f[1] == "important") {
				set[f[2]] = true
			}
		}
	}
	return set, nil
}

// parseRequiredBy reads `pacman -Qi` output into package -> packages that
// depend on it. Every package in the output gets an entry.
func parseRequiredBy(out string) map[string][]string {
	res := map[string][]string{}
	var name, field string
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		if line[0] == ' ' || line[0] == '\t' { // wrapped continuation
			if field == "Required By" && name != "" {
				res[name] = append(res[name], strings.Fields(line)...)
			}
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		field, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch field {
		case "Name":
			name = v
			res[name] = nil
		case "Required By":
			if v != "None" && name != "" {
				res[name] = strings.Fields(v)
			}
		}
	}
	return res
}

// removableSet returns the candidates that can go without leaving behind an
// installed package that depends on them: a candidate stays in only if all
// its dependents are being removed too. Candidates pacman told us nothing
// about are left out.
func removableSet(cand []string, requiredBy map[string][]string) map[string]bool {
	set := map[string]bool{}
	for _, c := range cand {
		if _, known := requiredBy[c]; known {
			set[c] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for c := range set {
			for _, r := range requiredBy[c] {
				if !set[r] {
					delete(set, c)
					changed = true
					break
				}
			}
		}
	}
	return set
}

// ---- directories ----

// missingDirs lists the parents of path that do not exist yet, i.e. the
// directories writing it will create.
func missingDirs(path string) []string {
	var out []string
	for d := filepath.Dir(path); d != "/" && d != "."; d = filepath.Dir(d) {
		if _, err := os.Lstat(d); !errors.Is(err, fs.ErrNotExist) {
			break
		}
		out = append(out, d)
	}
	return out
}

// emptyTrackedDirs returns the directories tend created that no managed
// file lives under any more and that are now empty, deepest first. pending
// are files about to be deleted, which do not count as content.
func emptyTrackedDirs(tracked, dests, pending []string) []string {
	gone := toSet(pending)
	dirs := append([]string{}, tracked...)
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	var out []string
next:
	for _, d := range dirs {
		prefix := d + string(filepath.Separator)
		for _, f := range dests {
			if strings.HasPrefix(f, prefix) {
				continue next
			}
		}
		entries, err := os.ReadDir(d)
		if err != nil {
			continue
		}
		for _, e := range entries {
			p := filepath.Join(d, e.Name())
			if !gone[p] {
				continue next
			}
		}
		out = append(out, d)
		gone[d] = true // lets an emptied parent qualify too
	}
	return out
}

func removeDir(path string) error {
	err := os.Remove(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if errors.Is(err, fs.ErrPermission) && os.Geteuid() != 0 {
		return runShown(priv("rmdir", path)...)
	}
	return err
}
