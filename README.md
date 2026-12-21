# tend

Declarative system config without the ceremony: packages, systemd services
and config files described in plain text. One command:

    tend <host>

makes the machine match `~/tend/<host>.conf`.

## Install

    # prebuilt binary (rebuilt on every push to main; use tend-linux-arm64 on ARM)
    curl -fLo tend https://github.com/brhynders/tend/releases/latest/download/tend-linux-amd64
    chmod +x tend && sudo mv tend /usr/local/bin/

    # or from source
    go install github.com/brhynders/tend@latest

## The config: `~/tend`

    ~/tend/
      desktop.conf                a host
      laptop.conf
      base/                       a module: module.conf + the files it installs
        module.conf
        bashrc
        pacman.conf
        nvim/
      gaming/
        module.conf
        MangoHud.conf

Every `.conf` file in the root is a host; you choose the names. Every folder
with a `module.conf` is a module. There is nothing to initialise: create the
folder and the files, and keep it in git if you like.

```
# base/module.conf
packages
  git
  neovim  ripgrep         # several per line is fine
  openssh

services                  # system units: sudo systemctl enable --now
  sshd

user_services             # your units: systemctl --user enable --now
  syncthing

files
  bashrc      -> ~/.bashrc
  nvim        -> ~/.config/nvim          # a folder is copied file by file
  pacman.conf -> /etc/pacman.conf

templates                 # like files, with {{variables}} filled in
  kitty.conf  -> ~/.config/kitty/kitty.conf

variables
  font_size = 11
  accent = #89b4fa
```

```
# desktop.conf
package_manager paru      # pacman (default), paru, yay, apt, dnf
modules base gaming

packages                  # only this machine
  nvidia

variables
  font_size = 14          # overrides the module's value
```

**The format.** A line starting in the first column opens a section; entries
follow it on the same line or indented on the lines below. `#` starts a
comment, except inside `variables`, `files` and `templates`, where it only does so at the
start of a line (values like `#89b4fa` are common).

| Section | In | Entries |
| --- | --- | --- |
| `package_manager` | hosts | one name |
| `modules` | hosts, modules | module names; a module can build on others |
| `packages` | hosts, modules | package names |
| `services` | hosts, modules | systemd system units |
| `user_services` | hosts, modules | systemd user units |
| `files` | modules | `source -> destination`, copied as is |
| `templates` | modules | `source -> destination`, with variables filled in |
| `variables` | hosts, modules | `name = value` |

A host gets everything from the modules it lists, in that order, then its
own entries. Lists add up (duplicates are fine). For variables the later
value wins, so a host overrides its modules.

**Files and templates.** The source is a file or folder in the module; the destination is
an absolute path or starts with `~`. Only what is listed is installed (tend
notes anything else it finds in a module folder), and only `module.conf` is
special, so other `.conf` files are ordinary files. When two modules map to
the same destination the later one wins.

**Variables.** Anything under `files` is copied byte for byte, whatever it
contains. Under `templates`, `{{name}}` in the file is replaced by the
variable's value; `{{hostname}}` (the host you passed), `{{user}}` and
`{{home}}` are built in, and a `{{name}}` that nothing defines stops the run
before anything is changed. Destinations may use variables in both sections.

**Services.** `services` and `user_services` only switch units on; list the
package that ships the unit in `packages`. Names are systemd unit names:
`sshd` means `sshd.service`, and timers and sockets keep their suffix
(`fstrim.timer`).

## Running it

    tend desktop              apply desktop.conf to this machine
    tend desktop --dry-run    show what would happen, change nothing
    tend desktop --yes        don't ask for confirmation
    tend desktop --no-prune   only add and update, remove nothing
    tend                      help

Run it as your normal user; it calls `sudo` itself for packages, system
services and files it cannot write. tend is a single binary with no
dependencies.

Syncing is plain git. If you want shortcuts:

    alias tend-push='git -C ~/tend add -A && git -C ~/tend commit -m update && git -C ~/tend push'
    alias tend-pull='git -C ~/tend pull --rebase'

## Bash edition

`tend.sh` is the same tool as a single bash script, for Arch only (pacman,
paru, yay): same config format, same flags, same output. Copy it anywhere on
your `PATH`; it needs bash 5 and the usual coreutils. It keeps its state as
plain text lists in `~/.local/state/tend/bash/`, separate from the Go
binary's `state.json`, so pick one of the two per machine.

## What a run does

1. Installs the packages that are missing.
2. Writes the files that are new or differ.
3. Enables and starts the services that are not enabled.
4. Removes what an earlier run applied that is no longer in the config.

For step 4, tend records what it applied in
`~/.local/state/tend/state.json` (per machine, not in the repo). Things that
were never in your config are never removed, with one exception noted below.
On a new machine the state is empty, so the first run removes nothing.

Removal is clean, and built not to break the system:

- a dropped package goes with its config files and the dependencies only it
  needed (`pacman -Rns`; on apt, `apt-mark auto` + `apt-get autoremove --purge`);
- orphans (dependencies nothing needs any more) are swept on every run, on
  machines where tend manages packages. This is the one exception: it can
  remove orphans that predate tend;
- a dropped package that other installed packages still depend on is not
  removed: it is demoted to "installed as a dependency" and leaves by itself
  once nothing needs it;
- core packages (base, kernel, glibc, systemd, pacman, sudo, bootloader, ...;
  on apt everything Essential/required/important) are never removed, and if a
  removal would drag one along, no package is removed at all;
- packages in the config that were only installed as dependencies are marked
  explicit, so the orphan sweep cannot take them;
- dropped services are stopped and disabled before their package goes;
- dropped files are deleted, with the directories tend created for them once
  those are empty.

Worth knowing:

- "Managed" means "was in the config at a run", not "installed by tend": a
  package you already had becomes managed once you list it, and deleting the
  line later uninstalls it.
- Running `tend laptop` on a machine that was last applied as `desktop`
  removes what only `desktop` had. Check with `--dry-run` first.
- Services and files are removed after one confirmation (skipped by `--yes`);
  package removal is confirmed by the package manager.
- An existing file outside your home directory keeps its permissions (think
  `/etc/sudoers.d`); new files, and everything under your home, take the
  permissions of the file in the repo.
- `user_services` need a running login session, so run tend from a normal
  login rather than a bare root shell.
