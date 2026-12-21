# tend

Declarative system config without the ceremony: packages, systemd services,
dotfiles and `/etc` files described in TOML, kept in a git repo.

    # prebuilt binary (rebuilt on every push to main; use tend-linux-arm64 on ARM)
    curl -fLo tend https://github.com/brhynders/tend/releases/latest/download/tend-linux-amd64
    chmod +x tend && sudo mv tend /usr/local/bin/

    # or from source
    go install github.com/brhynders/tend@latest

## Layout

    ~/tend/                       (or wherever you ran `tend init <dir>`)
      desktop.toml                a host: the modules it uses + its own extras
      laptop.toml
      base/                       a module
        module.toml               packages, services, variables
        dotfiles/                 mirrors $HOME  (dotfiles/.bashrc -> ~/.bashrc)
        etc/                      mirrors /etc   (etc/pacman.conf -> /etc/pacman.conf)
      gaming/
        module.toml
        dotfiles/.config/MangoHud/MangoHud.conf

Every `.toml` file in the root is a host; you choose the names. Every
folder with a `module.toml` is a module. Anything else in the repo is ignored.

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
wins. For a file only one machine should get, make a small module for it. A module can build on others with its
own `modules = [...]`. Taking a module off a host removes what only that
module brought in, files included, on the next apply.

Files under a `dotfiles/` or `etc/` folder are copied over their destination, with
`{{name}}` replaced by the variable's value. `{{hostname}}`, `{{user}}` and
`{{home}}` are built in. A `{{name}}` that matches no variable is left alone
(with a note), and binary files are copied untouched.

The repo is looked up as: `--dir`, `$TEND_DIR`, the current directory if it
has modules in it, the directory of the last `tend init`, then `~/tend`.

Each machine is told once which host it is: `tend host NAME`. That is saved
on the machine (not in the repo) and creates `NAME.toml` if it doesn't exist
yet. The OS hostname is never used. `tend --host NAME apply` or `$TEND_HOST`
override the saved name for one run.

## Commands

| Command | What it does |
| --- | --- |
| `tend init [dir]` | Create the repo in `~/tend` or `dir`: git and a `base` module. Follow with `tend host NAME` |
| `tend apply` | Install missing packages, write files, enable services. `--dry-run`, `--yes`, `--no-prune` |
| `tend status` | Show what differs between the config and this machine |
| `tend diff [path...]` | Show content diffs for files `apply` would write |
| `tend capture` | List installed packages / enabled services not in the config. `--write` appends them to the host file (`--module NAME`: that module); `--packages` / `--services` to limit |
| `tend add <path...>` | Copy files from `$HOME` or `/etc` into a module (`--module NAME`; optional when the host uses only one). A file that is already managed is updated where it lives |
| `tend host [name]` | Show which host this machine is, or set it (creating `name.toml` if needed). Saved per machine; `--unset` forgets it |
| `tend push [message]` | `git add -A`, commit (default message if none), push |
| `tend pull` | `git pull --rebase --autostash` |

Run it as your normal user; it calls `sudo` itself for packages, services and
files it cannot write.

## Behaviour worth knowing

- `apply` records every package, service and file in the config as managed,
  in `~/.local/state/tend/state.json` (per machine, not in the repo). When a
  managed entry is later deleted from the config, the next `apply` uninstalls
  the package, disables the service or deletes the file. `--no-prune` skips
  that; the entries stay tracked and are removed by a later plain `apply`.
- `services` only switches units on; it installs nothing. List the package
  that ships the unit in `packages` (apply installs packages first). Names
  are systemd unit names: `sshd` means `sshd.service`, and timers and sockets
  work with their suffix (`fstrim.timer`).
- `user_services` are units of your own login session (`systemctl --user`),
  enabled without sudo for the user running tend. They need a running user
  session, so apply them from a normal login rather than a bare root shell.
- "Managed" means "was in the config at an apply", not "installed by tend":
  a package you already had becomes managed once you list it. So after
  `capture --write`, trim the list before applying.
- Removal is clean, and built not to break the system:
  - a dropped package goes with its config files and the dependencies only it
    needed (`pacman -Rns`; on apt, `apt-mark auto` + `apt-get autoremove --purge`);
  - orphans (dependencies nothing needs any more) are swept on every apply,
    on machines where tend manages packages;
  - a dropped package that other installed packages still depend on is not
    removed: it is demoted to "installed as a dependency" and leaves by
    itself once nothing needs it;
  - core packages (base, kernel, glibc, systemd, pacman, sudo, bootloader,
    ...; on apt everything Essential/required/important) are never removed,
    and if a removal would drag one along, no package is removed at all;
  - packages in the config that were only installed as dependencies are
    marked explicit, so the orphan sweep cannot take them;
  - dropped services are stopped and disabled before their package goes;
  - directories tend created for its files are removed once empty.
- Apart from that orphan sweep, things never listed in the config are never
  removed. On a fresh clone or a
  new machine the state is empty, so the first apply removes nothing.
- Services and files are removed after one confirmation (skipped by `--yes`);
  package removal is confirmed by the package manager.
- An existing `/etc` file keeps its permissions; new files and all dotfiles
  take the permissions of the file in the repo.
