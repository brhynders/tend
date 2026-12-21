// tend is a small declarative system manager: packages, services, dotfiles
// and /etc files described in TOML and kept in a git repository.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
)

const usage = `tend - simple declarative system config

Usage: tend [--dir DIR] [--host NAME] <command> [flags] [args]

Commands:
  init [dir]          create a config repo (git and a base module)
                      in ~/tend, or in dir; the location is remembered
  apply               install packages, copy dotfiles/ and etc/ files, enable services
        --dry-run       show what would be done, change nothing
        --yes           don't ask for confirmation in the package manager
        --no-prune      keep things that were removed from the config (see below)
  status              show how the system differs from the config
  diff [path...]      show content diffs for files that would change
  capture             list installed packages / enabled services missing from the config
        --write         append them to the host file
        --module NAME   with --write: append to that module instead
        --packages      only packages
        --services      only services
  add <path...>       copy files from $HOME or /etc into a module's dotfiles/ or etc/
        --module NAME   which module (needed when the host uses more than one)
        --force         overwrite a repo file even if it contains {{variables}}
  host [name]         show which host this machine is, or set it (saved for this
                      machine; creates NAME.toml if it does not exist)
        --unset         forget the saved host
  push [message]      git add -A, commit, push
  pull                git pull --rebase

Config directory: --dir, else $TEND_DIR, else the current directory if it has
modules, else wherever the last init put it, else ~/tend.

Host: you name each machine once with "tend host NAME"; that selects
NAME.toml. --host or $TEND_HOST override it for one run.

apply remembers the packages, services and files it has applied (in
~/.local/state/tend/state.json). When one of them is later deleted from the
config, the next apply removes it cleanly: the service is stopped and
disabled, the file and any directory created for it are deleted, the package
is uninstalled with its config files and the dependencies nothing else needs.
Orphaned dependencies are swept at the same time. A dropped package that
other packages still need is kept as a dependency, and core system packages
are never removed.
`

// App holds everything the commands need to know about the environment.
type App struct {
	Dir  string // config repository
	Host string // name used to pick <Host>.toml
	Home string // destination of dotfiles/
	Etc  string // destination of etc/
	User string

	dirChosen bool   // Dir came from --dir or $TEND_DIR
	hostFrom  string // where Host came from, for display
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "tend: "+err.Error())
		os.Exit(1)
	}
}

func run(args []string) error {
	global := flag.NewFlagSet("tend", flag.ContinueOnError)
	global.SetOutput(io.Discard)
	global.Usage = func() {}
	dir := global.String("dir", "", "")
	global.StringVar(dir, "C", "", "")
	host := global.String("host", "", "")
	if err := global.Parse(args); err != nil {
		if err == flag.ErrHelp {
			fmt.Print(usage)
			return nil
		}
		return fmt.Errorf("%v (see tend help)", err)
	}
	rest := global.Args()
	if len(rest) == 0 || rest[0] == "help" {
		fmt.Print(usage)
		return nil
	}
	cmd, rest := rest[0], rest[1:]

	if os.Geteuid() == 0 && os.Getenv("SUDO_USER") != "" {
		return fmt.Errorf("run tend as your normal user; it calls sudo itself when needed")
	}

	app, err := newApp(*dir, *host)
	if err != nil {
		return err
	}

	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	switch cmd {
	case "init":
		pos, err := parseFlags(fs, rest)
		if err != nil {
			return err
		}
		switch {
		case len(pos) > 0:
			if app.Dir, err = filepath.Abs(pos[0]); err != nil {
				return err
			}
		case !app.dirChosen:
			// A fresh repo goes to the default place, not to whichever
			// existing repo the lookup happened to find.
			app.Dir = filepath.Join(app.Home, "tend")
		}
		if err := app.resolveHost(); err != nil { // the repo may have changed
			return err
		}
		return app.cmdInit()
	case "apply":
		dry := fs.Bool("dry-run", false, "")
		yes := fs.Bool("yes", false, "")
		noPrune := fs.Bool("no-prune", false, "")
		if _, err := parseFlags(fs, rest); err != nil {
			return err
		}
		return app.cmdApply(*dry, *yes, *noPrune)
	case "status":
		if _, err := parseFlags(fs, rest); err != nil {
			return err
		}
		return app.cmdStatus()
	case "diff":
		pos, err := parseFlags(fs, rest)
		if err != nil {
			return err
		}
		return app.cmdDiff(pos)
	case "capture":
		write := fs.Bool("write", false, "")
		module := fs.String("module", "", "")
		pkgs := fs.Bool("packages", false, "")
		svcs := fs.Bool("services", false, "")
		if _, err := parseFlags(fs, rest); err != nil {
			return err
		}
		if !*pkgs && !*svcs {
			*pkgs, *svcs = true, true
		}
		return app.cmdCapture(*write, *module, *pkgs, *svcs)
	case "add":
		force := fs.Bool("force", false, "")
		module := fs.String("module", "", "")
		pos, err := parseFlags(fs, rest)
		if err != nil {
			return err
		}
		if len(pos) == 0 {
			return fmt.Errorf("add: give at least one path")
		}
		return app.cmdAdd(pos, *force, *module)
	case "push":
		pos, err := parseFlags(fs, rest)
		if err != nil {
			return err
		}
		msg := ""
		if len(pos) > 0 {
			msg = pos[0]
		}
		return app.cmdPush(msg)
	case "host":
		unset := fs.Bool("unset", false, "")
		pos, err := parseFlags(fs, rest)
		if err != nil {
			return err
		}
		name := ""
		if len(pos) > 0 {
			name = pos[0]
		}
		return app.cmdHost(name, *unset)
	case "pull":
		if _, err := parseFlags(fs, rest); err != nil {
			return err
		}
		return app.cmdPull()
	}
	return fmt.Errorf("unknown command %q (see tend help)", cmd)
}

// parseFlags parses flags that may appear before, between or after the
// positional arguments, and returns the positionals.
func parseFlags(fs *flag.FlagSet, args []string) ([]string, error) {
	fs.SetOutput(io.Discard)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, fmt.Errorf("%s: %v (see tend help)", fs.Name(), err)
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

func newApp(dir, host string) (*App, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	a := &App{Dir: dir, Host: host, Home: home, Etc: "/etc"}
	if e := os.Getenv("TEND_ETC"); e != "" { // lets tests redirect /etc
		a.Etc = e
	}
	if u, err := user.Current(); err == nil {
		a.User = u.Username
	}
	switch {
	case a.Host != "":
		a.hostFrom = "--host"
	case os.Getenv("TEND_HOST") != "":
		a.Host, a.hostFrom = os.Getenv("TEND_HOST"), "$TEND_HOST"
	}
	if a.Dir == "" {
		a.Dir = os.Getenv("TEND_DIR")
	}
	a.dirChosen = a.Dir != ""
	if a.Dir == "" {
		a.Dir = filepath.Join(home, "tend")
		if m, _ := filepath.Glob(filepath.Join("*", "module.toml")); len(m) > 0 {
			a.Dir = "."
		} else if sf, _, err := a.loadState(); err == nil && sf.Default != "" {
			a.Dir = sf.Default
		}
	}
	if a.Dir, err = filepath.Abs(a.Dir); err != nil {
		return nil, err
	}
	return a, a.resolveHost()
}

// resolveHost settles which <name>.toml this machine uses, unless --host or
// $TEND_HOST already said: the name saved by `tend host` for this repo. There
// is deliberately no fallback to the OS hostname; an unset host stays empty.
func (a *App) resolveHost() error {
	if a.hostFrom == "--host" || a.hostFrom == "$TEND_HOST" {
		return nil
	}
	a.Host, a.hostFrom = "", ""
	if _, repo, err := a.loadState(); err == nil && repo.Host != "" {
		a.Host, a.hostFrom = repo.Host, "saved by `tend host`"
	}
	return nil
}
