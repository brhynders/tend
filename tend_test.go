package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRender(t *testing.T) {
	vars := map[string]string{"size": "14", "hostname": "box"}
	out, unknown := render([]byte("a {{size}} b {{ hostname }} c {{ .Go }} d {{nope}} {{nope}}"), vars)
	if string(out) != "a 14 b box c {{ .Go }} d {{nope}} {{nope}}" {
		t.Errorf("got %q", out)
	}
	if len(unknown) != 1 || unknown[0] != "nope" {
		t.Errorf("unknown = %v", unknown)
	}
	bin := []byte("\x00{{size}}")
	if out, _ := render(bin, vars); string(out) != string(bin) {
		t.Errorf("binary file was modified")
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestParseConf(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "module.conf")
	write(t, path, `# a module
packages git  neovim   # inline entries and a comment
  ripgrep
	fd

services
  sshd # ssh

user_services
  syncthing

files
  bashrc -> ~/.bashrc
  my conf.d -> /etc/my conf.d

variables
  color = #1e1e2e
  greeting = "  hi  "
  size=11
`)
	c, ok, err := parseConf(path, moduleSections)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	if got := strings.Join(c.Packages, ","); got != "git,neovim,ripgrep,fd" {
		t.Errorf("packages %q", got)
	}
	if got := strings.Join(c.Services, ","); got != "sshd" {
		t.Errorf("services %q", got)
	}
	if len(c.Files) != 2 || c.Files[1].Src != "my conf.d" || c.Files[1].Dest != "/etc/my conf.d" {
		t.Errorf("files %+v", c.Files)
	}
	if c.Variables["color"] != "#1e1e2e" || c.Variables["greeting"] != "  hi  " || c.Variables["size"] != "11" {
		t.Errorf("variables %q", c.Variables)
	}

	for content, want := range map[string]string{
		"pakages\n  git\n":             `unknown section "pakages"`,
		"  git\n":                      "indented line before any section",
		"package_manager paru\n":       "unknown section", // not allowed in a module
		"files\n  bashrc ~/.bashrc\n":  "source -> destination",
		"variables\n  font size = 1\n": "name = value",
	} {
		write(t, path, content)
		if _, _, err := parseConf(path, moduleSections); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", content, err, want)
		}
	}
	write(t, path, "package_manager paru yay\n")
	if _, _, err := parseConf(path, hostSections); err == nil || !strings.Contains(err.Error(), ":1:") {
		t.Errorf("two managers: %v", err)
	}
}

func TestConfigMergeAndFiles(t *testing.T) {
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	sys := filepath.Join(tmp, "sys")
	a := &App{Dir: filepath.Join(tmp, "repo"), Host: "box", Home: home, User: "me"}
	write(t, a.modulePath("base"), "packages git vim\nservices sshd\nfiles\n  appconf -> ~/.config/app/conf\n  nvim -> ~/.config/nvim\ntemplates\n  sys.conf -> {{sysdir}}/app.conf\nvariables\n  size = 11\n  color = red\n  sysdir = "+sys+"\n")
	// dev builds on base, and names itself via a cycle that must not loop.
	write(t, a.modulePath("dev"), "modules base dev\npackages go\ntemplates\n  conf -> ~/.config/app/conf\nvariables\n  color = blue\n")
	write(t, a.modulePath("unused"), "packages steam\nfiles\n  steam -> ~/.steam\n")
	write(t, a.hostPath(), "modules dev\npackage_manager apt\npackages vim htop\nvariables\n  size = 14\n")
	write(t, filepath.Join(a.Dir, "base/appconf"), "from base\n")
	write(t, filepath.Join(a.Dir, "base/sys.conf"), "user={{user}}\n")
	write(t, filepath.Join(a.Dir, "base/nvim/init.lua"), "-- {{hostname}}\n")
	write(t, filepath.Join(a.Dir, "base/nvim/lua/x.lua"), "x\n")
	write(t, filepath.Join(a.Dir, "base/stray"), "not mapped\n")
	write(t, filepath.Join(a.Dir, "dev/conf"), "size={{size}} color={{color}} host={{hostname}}\n")
	write(t, filepath.Join(a.Dir, "unused/steam"), "must not be applied\n")

	cfg, err := a.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Packages, ","); got != "git,vim,go,htop" || cfg.PackageManager != "apt" {
		t.Errorf("packages %q, pm %q", got, cfg.PackageManager)
	}
	if got := strings.Join(cfg.Modules, ","); got != "base,dev" {
		t.Errorf("modules applied: %q", got)
	}

	files, notes, err := a.planFiles(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 {
		t.Fatalf("want 4 files, got %d", len(files))
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "base/stray") {
		t.Errorf("notes = %v", notes)
	}
	for _, f := range files {
		if strings.HasSuffix(f.Dest, "app/conf") && (f.From != "dev" || f.Overrides != "base") {
			t.Errorf("later module should win: from %q overrides %q", f.From, f.Overrides)
		}
		if f.State != stateNew {
			t.Errorf("%s: state %s, want new", f.Rel, f.State)
		}
		if err := f.write(); err != nil {
			t.Fatal(err)
		}
	}
	for path, want := range map[string]string{
		filepath.Join(home, ".config/app/conf"):       "size=14 color=blue host=box\n",
		filepath.Join(home, ".config/nvim/init.lua"):  "-- {{hostname}}\n", // files are copied as they are,
		filepath.Join(home, ".config/nvim/lua/x.lua"): "x\n",
		filepath.Join(sys, "app.conf"):                "user=me\n",
	} {
		if got, _ := os.ReadFile(path); string(got) != want {
			t.Errorf("%s = %q, want %q", path, got, want)
		}
	}
	files, _, _ = a.planFiles(cfg)
	for _, f := range files {
		if f.State != stateOK {
			t.Errorf("%s: state %s after apply, want ok", f.Rel, f.State)
		}
	}

	// A variable nobody defines stops the run instead of reaching a file.
	write(t, filepath.Join(a.Dir, "dev/conf"), "dpi={{dpi}}\n")
	if _, _, err := a.planFiles(cfg); err == nil || !strings.Contains(err.Error(), "{{dpi}}") {
		t.Errorf("want undefined-variable error, got %v", err)
	}
	write(t, filepath.Join(a.Dir, "dev/conf"), "ok\n")

	for mapping, want := range map[string]string{
		"missing -> ~/.x":        "does not exist",
		"../base/appconf -> ~/x": "inside the module",
		"module.conf -> ~/x":     "inside the module",
		"conf -> relative/path":  "must start with / or ~",
		"conf -> ~/{{nope}}":     "unknown variable {{nope}}",
	} {
		write(t, a.modulePath("dev"), "files\n  "+mapping+"\n")
		cfg, err := a.loadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := a.planFiles(cfg); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", mapping, err, want)
		}
	}
}

func TestStateAndStale(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	a := &App{Dir: filepath.Join(tmp, "repo"), Home: tmp}
	st, err := a.loadState()
	if err != nil || len(st.Packages) != 0 {
		t.Fatalf("fresh state: %v %v", st, err)
	}
	st.Packages = []string{"b", "a"}
	st.Services = []string{"sshd.service", "cups"}
	if err := a.saveState(st); err != nil {
		t.Fatal(err)
	}
	st, err = a.loadState()
	if err != nil || strings.Join(st.Packages, ",") != "a,b" {
		t.Fatalf("reloaded: %v %v", st, err)
	}
	if got := stale(st.Services, []string{"sshd"}, unitName); len(got) != 1 || got[0] != "cups" {
		t.Errorf("stale services = %v", got)
	}
}

const sampleQi = `Name            : git
Version         : 2.47.1-1
URL             : https://git-scm.com/
Depends On      : curl  expat  perl
Optional Deps   : tk: gitk and git gui
                  openssh: ssh transport [installed]
Required By     : yay  lazygit
Optional For    : None
Install Reason  : Explicitly installed

Name            : lazygit
Required By     : None

Name            : libfoo
Required By     : git
                  somethingelse

Name            : yay
Required By     : None
`

func TestPruneLogic(t *testing.T) {
	req := parseRequiredBy(sampleQi)
	if got := strings.Join(req["git"], ","); got != "yay,lazygit" {
		t.Errorf("git required by %q", got)
	}
	if got := strings.Join(req["libfoo"], ","); got != "git,somethingelse" {
		t.Errorf("libfoo required by %q (wrapped line)", got)
	}
	if r, ok := req["yay"]; !ok || len(r) != 0 {
		t.Errorf("yay: %v %v", r, ok)
	}

	// git goes only if both its dependents go too.
	set := removableSet([]string{"git", "lazygit"}, req)
	if set["git"] || !set["lazygit"] {
		t.Errorf("git still needed by yay: %v", set)
	}
	set = removableSet([]string{"git", "lazygit", "yay"}, req)
	if !set["git"] || !set["lazygit"] || !set["yay"] {
		t.Errorf("all three should go: %v", set)
	}
	// libfoo is needed by something outside the set, and that keeps it.
	if set = removableSet([]string{"libfoo", "git", "yay", "lazygit"}, req); set["libfoo"] || !set["git"] {
		t.Errorf("libfoo: %v", set)
	}
	// Unknown to pacman: never removed.
	if set = removableSet([]string{"mystery"}, req); set["mystery"] {
		t.Errorf("unknown package marked removable")
	}
}

func TestDirTracking(t *testing.T) {
	tmp := t.TempDir()
	deep := filepath.Join(tmp, "a", "b", "f")
	if got := missingDirs(deep); len(got) != 2 || got[0] != filepath.Join(tmp, "a", "b") {
		t.Fatalf("missingDirs = %v", got)
	}
	write(t, deep, "x")
	write(t, filepath.Join(tmp, "a", "other"), "x")
	tracked := []string{filepath.Join(tmp, "a"), filepath.Join(tmp, "a", "b")}
	// f is being deleted: b empties, a still holds "other".
	got := emptyTrackedDirs(tracked, nil, []string{deep})
	if len(got) != 1 || got[0] != filepath.Join(tmp, "a", "b") {
		t.Errorf("emptyTrackedDirs = %v", got)
	}
	// A managed file still lives there: leave it.
	if got := emptyTrackedDirs(tracked, []string{deep}, nil); len(got) != 0 {
		t.Errorf("dir with managed file offered for removal: %v", got)
	}
	// Both files going: child then parent.
	got = emptyTrackedDirs(tracked, nil, []string{deep, filepath.Join(tmp, "a", "other")})
	if len(got) != 2 || got[1] != filepath.Join(tmp, "a") {
		t.Errorf("nested = %v", got)
	}
}

func TestMissingModuleAndHost(t *testing.T) {
	tmp := t.TempDir()
	a := &App{Dir: tmp, Host: "box", Home: tmp}
	if _, err := a.loadConfig(); err == nil || !strings.Contains(err.Error(), "no tend config") {
		t.Errorf("empty dir: %v", err)
	}
	write(t, a.modulePath("base"), "")
	write(t, filepath.Join(tmp, "laptop.conf"), "")
	if _, err := a.loadConfig(); err == nil || !strings.Contains(err.Error(), "hosts there: laptop") {
		t.Errorf("unknown host should list the others: %v", err)
	}
	write(t, a.hostPath(), "modules base gaming\n")
	if _, err := a.loadConfig(); err == nil || !strings.Contains(err.Error(), `no module "gaming"`) || !strings.Contains(err.Error(), "base") {
		t.Errorf("missing module: %v", err)
	}
	write(t, a.hostPath(), "modules ../x\n")
	if _, err := a.loadConfig(); err == nil || !strings.Contains(err.Error(), "invalid module name") {
		t.Errorf("bad name: %v", err)
	}
	write(t, a.hostPath(), "files\n  a -> ~/a\n")
	if _, err := a.loadConfig(); err == nil || !strings.Contains(err.Error(), "unknown section") {
		t.Errorf("files in a host: %v", err)
	}
	a.Host = "../etc/passwd"
	if _, err := a.loadConfig(); err == nil || !strings.Contains(err.Error(), "invalid host name") {
		t.Errorf("bad host: %v", err)
	}
}
