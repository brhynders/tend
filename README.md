# tend

Declarative system config without the ceremony: packages, systemd services,
dotfiles and `/etc` files described in TOML. One command:

    tend <host>

makes the machine match `~/tend/<host>.toml`.

## Install

    # prebuilt binary (rebuilt on every push to main; use tend-linux-arm64 on ARM)
    curl -fLo tend https://github.com/brhynders/tend/releases/latest/download/tend-linux-amd64
    chmod +x tend && sudo mv tend /usr/local/bin/

    # or from source
    go install github.com/brhynders/tend@latest

## The config: `~/tend`

    ~/tend/
      desktop.toml                a host: the modules it uses + its own extras
      laptop.toml
      base/                       a module
        module.toml               packages, services, variables
        dotfiles/                 mirrors $HOME  (dotfiles/.bashrc -> ~/.bashrc)
        etc/                      mirrors /etc   (etc/pacman.conf -> /etc/pacman.conf)
      gaming/
        module.toml
        dotfiles/.config/MangoHud/MangoHud.conf

Every `.toml` file in the root is a host; you choose the names. Every folder
with a `module.toml` is a module. Anything else is ignored. There is nothing
to initialise: create the folder and the files, and keep it in git if you
like.

```toml
# base/module.toml
packages = ["git", "neovim", "openssh"]
services = ["sshd"]               # system units: sudo systemctl enable --now
user_services = ["syncthing"]     # your units:   systemctl --user enable --now

[variables]                       # defaults; or  variables = ["a", "b"]  to
font_size = "11"                  # require every host to set them

# gaming/module.toml
packages = ["steam", "gamemode"]

# desktop.toml
modules = ["base", "gaming"]
package_manager = "paru"          # optional: pacman (default), paru, yay, apt, dnf
packages = ["nvidia"]             # only this machine
[variables]
font_size = "14"                  # overrides the module's default
```

A host gets everything from the modules it lists, in that order, then its
own packages, services and variables. Lists add up (duplicates are fine). For
variables the later value wins, so a host overrides its modules. Files live
only in modules; when two modules provide the same destination the later one
wins. A module can build on others with its own `modules = [...]`.

Files under a `dotfiles/` or `etc/` folder are copied over their destination,
with `{{name}}` replaced by the variable's value. `{{hostname}}` (the host
you passed), `{{user}}` and `{{home}}` are built in. A `{{name}}` that matches
no variable is left alone (with a note), and binary files are copied
untouched.

`services` and `user_services` only switch units on; list the package that
ships the unit in `packages`. Names are systemd unit names: `sshd` means
`sshd.service`, and timers and sockets keep their suffix (`fstrim.timer`).

## Running it

    tend desktop              apply desktop.toml to this machine
    tend desktop --dry-run    show what would happen, change nothing
    tend desktop --yes        don't ask for confirmation
    tend desktop --no-prune   only add and update, remove nothing
    tend                      help

Run it as your normal user; it calls `sudo` itself for packages, system
services and files it cannot write.

Syncing is plain git. If you want shortcuts:

    alias tend-push='git -C ~/tend add -A && git -C ~/tend commit -m update && git -C ~/tend push'
    alias tend-pull='git -C ~/tend pull --rebase'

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
- An existing `/etc` file keeps its permissions; new files and all dotfiles
  take the permissions of the file in the repo.
- `user_services` need a running login session, so run tend from a normal
  login rather than a bare root shell.
