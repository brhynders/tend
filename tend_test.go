package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAppendToArray(t *testing.T) {
	cases := []struct{ name, src, want string }{
		{"missing key, no tables", "x = 1\n", "x = 1\npackages = [\n    \"a\",\n    \"b\",\n]\n"},
		{"missing key, before table", "[variables]\nk = \"v\"\n", "packages = [\n    \"a\",\n    \"b\",\n]\n\n[variables]\nk = \"v\"\n"},
		{"empty single line", "packages = []\n", "packages = [\n    \"a\",\n    \"b\",\n]\n"},
		{"single line", `packages = ["x"]`, `packages = ["x", "a", "b"]`},
		{"single line trailing comma", `packages = ["x", ]`, `packages = ["x",  "a", "b"]`},
		{"multiline", "packages = [\n  \"x\",\n]\n", "packages = [\n  \"x\",\n  \"a\",\n  \"b\",\n]\n"},
		{"multiline no trailing comma, comment with bracket",
			"packages = [\n\t'x' # tricky ] , \"\n]\n[variables]\n",
			"packages = [\n\t'x', # tricky ] , \"\n\t\"a\",\n\t\"b\",\n]\n[variables]\n"},
		{"multiline only comments", "packages = [\n    # \"git\",\n]\n", "packages = [\n    # \"git\",\n    \"a\",\n    \"b\",\n]\n"},
		{"key in table is not top level", "[variables]\npackages = [\"no\"]\n", "packages = [\n    \"a\",\n    \"b\",\n]\n\n[variables]\npackages = [\"no\"]\n"},
	}
	for _, c := range cases {
		got, err := appendToArray(c.src, "packages", []string{"a", "b"})
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
		} else if got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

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

func TestConfigMergeAndFiles(t *testing.T) {
	tmp := t.TempDir()
	a := &App{Dir: filepath.Join(tmp, "repo"), Host: "box", Home: filepath.Join(tmp, "home"), Etc: filepath.Join(tmp, "etc"), User: "me"}
	write(t, a.modulePath("base"), "packages = [\"git\", \"vim\"]\nservices = [\"sshd\"]\n[variables]\nsize = 11\ncolor = \"red\"\n")
	// dev builds on base, and names it again via a cycle that must not loop.
	write(t, a.modulePath("dev"), "modules = [\"base\", \"dev\"]\npackage_manager = \"dnf\"\npackages = [\"go\"]\n[variables]\ncolor = \"blue\"\n")
	write(t, a.modulePath("unused"), "packages = [\"steam\"]\n")
	write(t, a.hostPath(), "modules = [\"dev\"]\npackage_manager = \"apt\"\npackages = [\"vim\", \"htop\"]\n[variables]\nsize = 14\n")
	write(t, filepath.Join(a.Dir, "modules/base/dotfiles/.config/app/conf"), "from base\n")
	write(t, filepath.Join(a.Dir, "modules/dev/dotfiles/.config/app/conf"), "size={{size}} color={{color}} host={{hostname}}\n")
	write(t, filepath.Join(a.Dir, "modules/unused/dotfiles/.steam"), "must not be applied\n")
	write(t, filepath.Join(a.Dir, "hosts/box/etc/app.conf"), "user={{user}}\n")
	write(t, filepath.Join(a.Dir, "modules/base/etc/.gitkeep"), "")

	cfg, err := a.loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(cfg.Packages, ","); got != "git,vim,go,htop" || cfg.PackageManager != "apt" {
		t.Errorf("packages %q, pm %q", got, cfg.PackageManager)
	}

	files, err := a.planFiles(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("want 2 files, got %d", len(files))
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
	got, _ := os.ReadFile(filepath.Join(a.Home, ".config/app/conf"))
	if string(got) != "size=14 color=blue host=box\n" {
		t.Errorf("rendered %q", got)
	}
	files, _ = a.planFiles(cfg)
	for _, f := range files {
		if f.State != stateOK {
			t.Errorf("%s: state %s after apply, want ok", f.Rel, f.State)
		}
	}

	if got := strings.Join(cfg.Modules, ","); got != "base,dev" {
		t.Errorf("modules applied: %q", got)
	}
	// Required variables: a list in a module must be satisfied by the host.
	write(t, a.modulePath("base"), "variables = [\"size\", \"dpi\"]\n")
	if _, err := a.loadConfig(); err == nil || !strings.Contains(err.Error(), "dpi") {
		t.Errorf("want missing-variable error for dpi, got %v", err)
	}
	write(t, a.modulePath("base"), "pakages = []\n")
	if _, err := a.loadConfig(); err == nil || !strings.Contains(err.Error(), "pakages") {
		t.Errorf("want unknown-key error, got %v", err)
	}
}

func TestStateAndStale(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("XDG_STATE_HOME", filepath.Join(tmp, "state"))
	a := &App{Dir: filepath.Join(tmp, "repo"), Home: tmp}
	sf, repo, err := a.loadState()
	if err != nil || len(repo.Packages) != 0 {
		t.Fatalf("fresh state: %v %v", repo, err)
	}
	repo.Packages = []string{"b", "a"}
	repo.Services = []string{"sshd.service", "cups"}
	if err := a.saveState(sf); err != nil {
		t.Fatal(err)
	}
	_, repo, err = a.loadState()
	if err != nil || strings.Join(repo.Packages, ",") != "a,b" {
		t.Fatalf("reloaded: %v %v", repo, err)
	}
	if got := stale(repo.Services, []string{"sshd"}, unitName); len(got) != 1 || got[0] != "cups" {
		t.Errorf("stale services = %v", got)
	}
	other := &App{Dir: filepath.Join(tmp, "other"), Home: tmp}
	if _, r, _ := other.loadState(); len(r.Packages) != 0 {
		t.Errorf("state leaked between repos: %v", r)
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
	if _, err := a.loadConfig(); err == nil || !strings.Contains(err.Error(), "tend init") {
		t.Errorf("empty dir: %v", err)
	}
	write(t, a.modulePath("base"), "")
	write(t, a.hostPath(), "modules = [\"base\", \"gaming\"]\n")
	if _, err := a.loadConfig(); err == nil || !strings.Contains(err.Error(), `no module "gaming"`) || !strings.Contains(err.Error(), "base") {
		t.Errorf("missing module: %v", err)
	}
	write(t, a.hostPath(), "modules = [\"../x\"]\n")
	if _, err := a.loadConfig(); err == nil || !strings.Contains(err.Error(), "invalid module name") {
		t.Errorf("bad name: %v", err)
	}
}
