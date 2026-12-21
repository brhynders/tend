// tend is a small declarative system manager: packages, services, dotfiles
// and /etc files described in TOML, applied with one command.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
)

const usage = `tend - simple declarative system config

Usage: tend <host> [--dry-run] [--yes] [--no-prune]

Makes this machine match <host>.toml: installs its packages, copies the
dotfiles/ and etc/ files of its modules, enables its services, and cleanly
removes whatever an earlier run applied that is no longer in the config.

  --dry-run    show what would be done, change nothing
  --yes        don't ask for confirmation
  --no-prune   don't remove anything, only add and update

The config lives in ~/tend:

  desktop.toml          a host: modules = ["base", ...] plus its own
                        packages, services, user_services and [variables]
  base/                 a module
    module.toml         packages, services, user_services, [variables]
    dotfiles/           copied into $HOME
    etc/                copied into /etc

What tend has applied is remembered in ~/.local/state/tend/state.json.
`

// App holds what the run needs to know about the environment.
type App struct {
	Dir  string // config repository, always ~/tend
	Host string // selects <Host>.toml
	Home string // destination of dotfiles/
	Etc  string // destination of etc/
	User string
}

// usageError is a mistake in how tend was called, as opposed to something
// going wrong while it worked. It is answered with the help text.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

var errHelp = errors.New("help requested")

func main() {
	err := run(os.Args[1:])
	var ue usageError
	switch {
	case err == nil:
	case errors.Is(err, errHelp):
		fmt.Print(usage)
	case errors.As(err, &ue):
		// Help first, the mistake last, so it is the line left on screen.
		fmt.Fprint(os.Stderr, usage)
		fmt.Fprintln(os.Stderr, "\ntend: "+ue.msg)
		os.Exit(2)
	default:
		fmt.Fprintln(os.Stderr, "tend: "+err.Error())
		os.Exit(1)
	}
}

func run(args []string) error {
	fs := flag.NewFlagSet("tend", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dry := fs.Bool("dry-run", false, "")
	yes := fs.Bool("yes", false, "")
	noPrune := fs.Bool("no-prune", false, "")

	// Flags may come before or after the host.
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if err == flag.ErrHelp {
				return errHelp
			}
			return usageError{err.Error()}
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	switch {
	case len(pos) == 0 || pos[0] == "help":
		return errHelp
	case len(pos) > 1:
		return usageError{"expected one host, got: " + strings.Join(pos, " ")}
	}
	if os.Geteuid() == 0 && os.Getenv("SUDO_USER") != "" {
		return errors.New("run tend as your normal user; it calls sudo itself when needed")
	}

	app, err := newApp(pos[0])
	if err != nil {
		return err
	}
	return app.apply(*dry, *yes, *noPrune)
}

func newApp(host string) (*App, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	a := &App{Dir: filepath.Join(home, "tend"), Host: host, Home: home, Etc: "/etc"}
	if e := os.Getenv("TEND_ETC"); e != "" { // lets tests redirect /etc
		a.Etc = e
	}
	if u, err := user.Current(); err == nil {
		a.User = u.Username
	}
	return a, nil
}
