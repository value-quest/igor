package cli_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"sync"
	"testing"

	"github.com/value-quest/igor/internal/cli"
	"github.com/value-quest/igor/internal/config"
	"github.com/value-quest/igor/internal/registry"
	"github.com/value-quest/igor/internal/runner"
)

type fakeRunner struct {
	mu      sync.Mutex
	handler func(name string, args []string) runner.Result
	calls   []string
}

func (f *fakeRunner) IsFake() bool { return true }

func (f *fakeRunner) Run(name string, args ...string) runner.Result {
	return f.RunWith(runner.Opts{}, name, args...)
}

func (f *fakeRunner) RunWith(_ runner.Opts, name string, args ...string) runner.Result {
	cmdLine := strings.TrimSpace(name + " " + strings.Join(args, " "))
	f.mu.Lock()
	f.calls = append(f.calls, cmdLine)
	h := f.handler
	f.mu.Unlock()
	if h != nil {
		return h(name, args)
	}
	return runner.Result{}
}

func (f *fakeRunner) LookPath(file string, _ ...string) (string, error) {
	res := f.Run("which", file)
	if !res.OK() {
		return "", fmt.Errorf("not found: %s", file)
	}
	return strings.TrimSpace(res.Stdout), nil
}

func (f *fakeRunner) PortInUse(port string) bool {
	return f.Run("lsof", "-nP", "-iTCP:"+port, "-sTCP:LISTEN").OK()
}

type testEnv struct {
	t      *testing.T
	tmpDir string
	cfg    *config.Config
	fake   *fakeRunner
	app    *cli.App
	out    *bytes.Buffer
	errOut *bytes.Buffer
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	tmp := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil {
		tmp = resolved
	}
	home := filepath.Join(tmp, "home")
	igorHome := filepath.Join(home, ".igor")
	phpRoot := filepath.Join(home, "frankenphp")
	agents := filepath.Join(home, "Library", "LaunchAgents")
	_ = os.MkdirAll(igorHome, 0o755)
	_ = os.MkdirAll(phpRoot, 0o755)
	_ = os.MkdirAll(agents, 0o755)

	installFakePHP := func(minor, patch string) {
		binDir := filepath.Join(phpRoot, "php"+minor, "bin")
		_ = os.MkdirAll(binDir, 0o755)
		for _, b := range []string{"php", "frankenphp", "composer"} {
			p := filepath.Join(binDir, b)
			_ = os.WriteFile(p, []byte("#!/bin/sh\necho '"+patch+"'\n"), 0o755)
		}
	}
	installFakePHP("8.4", "8.4.28")
	installFakePHP("8.5", "8.5.13")

	cfg := config.New(home, igorHome, filepath.Join(tmp, "igor-bin"), phpRoot, "test", "value-quest/franken-php", "value-quest/igor", agents, false)
	fr := &fakeRunner{}
	out := &bytes.Buffer{}
	errOut := &bytes.Buffer{}
	app := cli.NewApp(cfg, fr, out, errOut)

	return &testEnv{t: t, tmpDir: tmp, cfg: cfg, fake: fr, app: app, out: out, errOut: errOut}
}

func (e *testEnv) run(args ...string) (string, error) {
	e.out.Reset()
	e.errOut.Reset()
	err := e.app.ExecuteArgs(args)
	return e.out.String() + e.errOut.String(), err
}

func (e *testEnv) setupCaddy() {
	if err := e.app.Caddy.EnsureFrontCaddyfile(); err != nil {
		e.t.Fatal(err)
	}
	if err := e.app.Registry.Touch(); err != nil {
		e.t.Fatal(err)
	}
}

func (e *testEnv) makeProject(name string) string {
	dir := filepath.Join(e.tmpDir, "projects", name)
	_ = os.MkdirAll(filepath.Join(dir, "public"), 0o755)
	return dir
}

func TestUsageNoArgs(t *testing.T) {
	env := newTestEnv(t)
	out, err := env.run()
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if !strings.Contains(out, "Usage: igor <command> [args]") {
		t.Fatalf("expected usage output, got:\n%s", out)
	}
}

func TestAddListInfoRemoveSite(t *testing.T) {
	env := newTestEnv(t)
	env.setupCaddy()
	proj := env.makeProject("portal")
	origWd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(origWd) })
	_ = os.Chdir(proj)

	env.fake.handler = func(name string, args []string) runner.Result {
		if name == "lsof" || (name == "launchctl" && len(args) > 0 && args[0] == "print") || name == "which" {
			return runner.Result{ExitCode: 1}
		}
		return runner.Result{}
	}

	out, err := env.run("add", "portal.valuequest.test", "--php", "8.4")
	if err != nil {
		t.Fatalf("add failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "https://portal.valuequest.test") {
		t.Fatalf("expected URL in output:\n%s", out)
	}
	if raw, _ := os.ReadFile(filepath.Join(proj, ".php-version")); string(raw) != "8.4\n" {
		t.Fatalf("unexpected .php-version: %q", string(raw))
	}
	if _, err := os.Stat(env.cfg.PlistPath("watch")); err != nil {
		t.Fatalf("expected global watcher plist: %v", err)
	}

	// Info & status alias (includes PHP version)
	for _, sub := range []string{"info", "status"} {
		out, err = env.run(sub, "portal.valuequest")
		if err != nil || !strings.Contains(out, "http://127.0.0.1:8101") || !strings.Contains(out, "PHP:") || !strings.Contains(out, "8.4") {
			t.Fatalf("%s failed: %v\n%s", sub, err, out)
		}
	}

	// List (parallel goroutines)
	out, err = env.run("list")
	if err != nil || !strings.Contains(out, "portal.valuequest") {
		t.Fatalf("list failed: %v\n%s", err, out)
	}

	// Remove
	out, err = env.run("rm", "portal.valuequest")
	if err != nil {
		t.Fatalf("rm failed: %v\n%s", err, out)
	}
	if got, _ := env.app.Registry.Get("portal.valuequest"); got != nil {
		t.Fatalf("expected portal.valuequest removed")
	}
}

func TestServiceAddWithRouteAndEnv(t *testing.T) {
	env := newTestEnv(t)
	env.setupCaddy()

	fakeBin := filepath.Join(env.tmpDir, "fake-mailpit")
	_ = os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o755)

	var printCalls int
	env.fake.handler = func(name string, args []string) runner.Result {
		if name == "launchctl" && len(args) > 0 && args[0] == "print" {
			printCalls++
			if printCalls <= 2 {
				return runner.Result{ExitCode: 1}
			}
			return runner.Result{Stdout: "\tstate = running\n"}
		}
		return runner.Result{}
	}

	out, err := env.run("service", "add", "mail", "--route", "8025", "--env", "FOO=bar", "--", fakeBin, "--listen", "8025")
	if err != nil {
		t.Fatalf("service add failed: %v\n%s", err, out)
	}

	plist, _ := os.ReadFile(env.cfg.PlistPath("mail"))
	if !strings.Contains(string(plist), "<key>FOO</key><string>bar</string>") {
		t.Fatalf("missing env in plist:\n%s", string(plist))
	}
	if !strings.Contains(string(plist), "<string>--listen</string>") {
		t.Fatalf("missing args after -- in plist:\n%s", string(plist))
	}
}

func TestRefreshSwitchesPHPAndSyncsWorkers(t *testing.T) {
	env := newTestEnv(t)
	env.setupCaddy()
	proj := env.makeProject("app")
	_ = os.WriteFile(filepath.Join(proj, ".php-version"), []byte("8.5\n"), 0o644)
	_ = os.WriteFile(filepath.Join(proj, "Procfile.dev"), []byte("queue: php artisan queue:listen\n"), 0o644)

	_ = env.app.Registry.Add(registry.Entry{Name: "app", Port: "8101", Type: "php", PHP: "8.4", Dir: proj, Docroot: "public"})

	env.fake.handler = func(name string, args []string) runner.Result {
		if name == "launchctl" && len(args) > 0 && args[0] == "print" {
			return runner.Result{ExitCode: 1}
		}
		return runner.Result{}
	}

	// Write initial plist on PHP 8.4, then switch to 8.5 and verify plist is NOT rewritten
	_, _ = env.app.Caddy.WriteSite(registry.Entry{Name: "app", Port: "8101", Type: "php", PHP: "8.4", Dir: proj, Docroot: "public"})
	beforeInfo, _ := os.Stat(env.cfg.PlistPath("app"))
	beforeBytes, _ := os.ReadFile(env.cfg.PlistPath("app"))

	out, err := env.run("refresh", "app")
	if err != nil {
		t.Fatalf("refresh failed: %v\n%s", err, out)
	}
	e, _ := env.app.Registry.Get("app")
	if e == nil || e.PHP != "8.5" {
		t.Fatalf("expected PHP 8.5, got %+v", e)
	}
	afterBytes, _ := os.ReadFile(env.cfg.PlistPath("app"))
	if string(beforeBytes) != string(afterBytes) || beforeInfo == nil {
		t.Fatalf("site plist should not change on PHP switch (prevents macOS background banners)")
	}
	if _, err := os.Stat(env.cfg.PlistPath("app@queue")); err != nil {
		t.Fatalf("expected worker plist app@queue: %v", err)
	}
}

func TestUpdateCheckAndSelfUpdateWithHTTPServer(t *testing.T) {
	env := newTestEnv(t)
	arch := goruntime.GOARCH

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/value-quest/franken-php/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v1.14.0",
				"assets": []map[string]string{
					{"name": "frankenphp-darwin-" + arch + "-php84.tar.gz"},
					{"name": "frankenphp-darwin-" + arch + "-php85.tar.gz"},
					{"name": "versions.json", "browser_download_url": srv.URL + "/versions.json"},
				},
			})
		case "/versions.json":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"frankenphp": "1.14.0",
				"php84":      "8.4.29",
				"php85":      "8.5.13",
			})
		case "/repos/value-quest/igor/releases/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v9.9.9",
				"assets": []map[string]string{
					{"name": "igor-darwin-" + arch, "browser_download_url": srv.URL + "/igor-bin"},
				},
			})
		case "/igor-bin":
			_, _ = w.Write([]byte("#!/bin/sh\necho 'igor 9.9.9'\n"))
		}
	}))
	defer srv.Close()

	env.app.Updater.APIBase = srv.URL
	env.app.Updater.GitHubBase = srv.URL
	_ = env.app.Runtimes.MarkerWrite("8.5", "v1.14.0", "1.14.0", "8.5.13")
	_ = env.app.Runtimes.MarkerWrite("8.4", "v1.13.5", "1.13.5", "8.4.28")

	env.fake.handler = func(name string, args []string) runner.Result {
		if strings.Contains(name, "php8.4/bin/php") {
			return runner.Result{Stdout: "8.4.28"}
		}
		if strings.Contains(name, "php8.5/bin/php") {
			return runner.Result{Stdout: "8.5.13"}
		}
		return runner.Result{}
	}

	out, err := env.run("update", "--check")
	if err != nil {
		t.Fatalf("update --check failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Run 'igor update' to install PHP 8.4.") {
		t.Fatalf("unexpected update --check output:\n%s", out)
	}

	out, err = env.run("self-update")
	if err != nil {
		t.Fatalf("self-update failed: %v\n%s", err, out)
	}
	if raw, err := os.ReadFile(env.cfg.IgorBin); err != nil || !strings.Contains(string(raw), "igor 9.9.9") {
		t.Fatalf("expected replaced binary at %s, err=%v", env.cfg.IgorBin, err)
	}
}

func TestDoctorAndUninstall(t *testing.T) {
	env := newTestEnv(t)
	env.setupCaddy()
	_, _ = env.app.Shims.CreateShims()

	env.fake.handler = func(name string, args []string) runner.Result {
		if name == "which" {
			return runner.Result{Stdout: "/opt/homebrew/bin/" + args[0]}
		}
		if name == "pgrep" {
			return runner.Result{ExitCode: 1}
		}
		if name == "launchctl" && len(args) > 0 && args[0] == "print" {
			return runner.Result{ExitCode: 1}
		}
		return runner.Result{}
	}

	out, _ := env.run("doctor")
	if !strings.Contains(out, "Homebrew") || !strings.Contains(out, "PHP runtimes") {
		t.Fatalf("unexpected doctor output:\n%s", out)
	}

	out, err := env.run("uninstall", "8.4", "--yes")
	if err != nil {
		t.Fatalf("uninstall failed: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(env.cfg.PHPRoot, "php8.4")); !os.IsNotExist(err) {
		t.Fatalf("expected php8.4 removed")
	}
}

func TestStartDNSSafeguard(t *testing.T) {
	env := newTestEnv(t)
	env.setupCaddy()
	resolverDir := filepath.Join(env.tmpDir, "resolver")
	env.cfg.ResolverDir = resolverDir

	dnsmasqUp := false
	env.fake.handler = func(name string, args []string) runner.Result {
		if name == "lsof" {
			return runner.Result{ExitCode: 1}
		}
		if name == "pgrep" && len(args) >= 2 && args[0] == "-x" && args[1] == "dnsmasq" {
			if dnsmasqUp {
				return runner.Result{Stdout: "545\n"}
			}
			return runner.Result{ExitCode: 1}
		}
		if name == "launchctl" && len(args) > 0 && args[0] == "print" {
			return runner.Result{ExitCode: 1}
		}
		return runner.Result{}
	}

	// Missing resolver + stopped dnsmasq should warn with fix hints
	out, err := env.run("start")
	if err != nil {
		t.Fatalf("start failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "is missing or wrong") {
		t.Fatalf("expected missing resolver warning, got:\n%s", out)
	}
	if !strings.Contains(out, "dnsmasq is not running") {
		t.Fatalf("expected stopped dnsmasq warning, got:\n%s", out)
	}

	// Valid resolver + running dnsmasq should produce no DNS warnings
	_ = os.MkdirAll(resolverDir, 0o755)
	_ = os.WriteFile(filepath.Join(resolverDir, "test"), []byte("nameserver 127.0.0.1\n"), 0o644)
	dnsmasqUp = true

	out, err = env.run("start")
	if err != nil {
		t.Fatalf("start failed: %v\n%s", err, out)
	}
	if strings.Contains(out, "is missing or wrong") || strings.Contains(out, "dnsmasq is not running") {
		t.Fatalf("expected no DNS warnings when healthy, got:\n%s", out)
	}
}

func TestBranchChangeSyncsComposerAndNpm(t *testing.T) {
	env := newTestEnv(t)
	env.setupCaddy()
	proj := env.makeProject("shop")
	gitDir := filepath.Join(proj, ".git")
	_ = os.MkdirAll(gitDir, 0o755)
	_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
	_ = os.WriteFile(filepath.Join(proj, ".php-version"), []byte("8.4\n"), 0o644)
	_ = os.WriteFile(filepath.Join(proj, "composer.json"), []byte(`{"name":"test/shop"}`), 0o644)
	_ = os.WriteFile(filepath.Join(proj, "package.json"), []byte(`{"scripts":{"build":"vite build"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(proj, "Procfile.dev"), []byte("queue: php artisan queue:listen\n"), 0o644)

	_ = env.app.Registry.Add(registry.Entry{Name: "shop", Port: "8101", Type: "php", PHP: "8.4", Dir: proj, Docroot: "public"})

	running := map[string]bool{}
	var ranCmds []string
	var restartedWorkers []string
	env.fake.handler = func(name string, args []string) runner.Result {
		if name == "which" && len(args) > 0 && args[0] == "npm" {
			return runner.Result{Stdout: "/usr/local/bin/npm\n"}
		}
		if name == "launchctl" && len(args) >= 2 {
			switch args[0] {
			case "bootstrap":
				if len(args) >= 3 {
					label := strings.TrimSuffix(filepath.Base(args[2]), ".plist")
					running[label] = true
					if strings.Contains(label, "@queue") {
						restartedWorkers = append(restartedWorkers, label)
					}
				}
				return runner.Result{}
			case "bootout":
				if idx := strings.LastIndexByte(args[1], '/'); idx >= 0 {
					delete(running, args[1][idx+1:])
				}
				return runner.Result{}
			case "print":
				if idx := strings.LastIndexByte(args[1], '/'); idx >= 0 && running[args[1][idx+1:]] {
					return runner.Result{Stdout: "\tstate = running\n"}
				}
				return runner.Result{ExitCode: 1}
			}
		}
		if strings.HasSuffix(name, "/composer") || name == "/usr/local/bin/npm" {
			ranCmds = append(ranCmds, filepath.Base(name)+" "+strings.Join(args, " "))
		}
		return runner.Result{}
	}

	// 1. Initial refresh on main: seeds branch state, must NOT run composer/npm, and creates single global watcher plist
	if out, err := env.run("refresh", "shop"); err != nil {
		t.Fatalf("initial refresh failed: %v\n%s", err, out)
	}
	if len(ranCmds) != 0 {
		t.Fatalf("expected no composer/npm runs on initial seed, got: %v", ranCmds)
	}
	plist, _ := os.ReadFile(env.cfg.PlistPath("watch"))
	if !strings.Contains(string(plist), "<string>watch</string>") {
		t.Fatalf("expected global watcher plist:\n%s", string(plist))
	}

	// 2. Switch branch to dev: should run composer install, npm install, npm run build AND restart running worker
	restartedWorkers = nil
	_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/dev\n"), 0o644)
	if out, err := env.run("refresh", "shop"); err != nil {
		t.Fatalf("branch-change refresh failed: %v\n%s", err, out)
	}
	want := []string{"composer install --no-interaction", "npm install --no-audit --no-fund", "npm run build"}
	if strings.Join(ranCmds, "|") != strings.Join(want, "|") {
		t.Fatalf("expected %v, got %v", want, ranCmds)
	}
	if len(restartedWorkers) == 0 {
		t.Fatalf("expected running worker shop@queue to be restarted after branch sync")
	}

	// 3. Re-running on same branch dev should NOT re-run composer/npm
	ranCmds = nil
	if out, err := env.run("refresh", "shop"); err != nil {
		t.Fatalf("second refresh on dev failed: %v\n%s", err, out)
	}
	if len(ranCmds) != 0 {
		t.Fatalf("expected no re-run on unchanged branch, got: %v", ranCmds)
	}

	// 4. Switch to feature branch without scripts.build: should run composer install + npm install only
	_ = os.WriteFile(filepath.Join(proj, "package.json"), []byte(`{"scripts":{"dev":"vite"}}`), 0o644)
	_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/feat/no-build\n"), 0o644)
	if out, err := env.run("refresh", "shop"); err != nil {
		t.Fatalf("feat refresh failed: %v\n%s", err, out)
	}
	wantNoBuild := []string{"composer install --no-interaction", "npm install --no-audit --no-fund"}
	if strings.Join(ranCmds, "|") != strings.Join(wantNoBuild, "|") {
		t.Fatalf("expected %v, got %v", wantNoBuild, ranCmds)
	}

	// 5. Rebase in progress should be skipped
	ranCmds = nil
	_ = os.MkdirAll(filepath.Join(gitDir, "rebase-merge"), 0o755)
	_ = os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/other\n"), 0o644)
	if out, err := env.run("refresh", "shop"); err != nil {
		t.Fatalf("rebase refresh failed: %v\n%s", err, out)
	}
	if len(ranCmds) != 0 {
		t.Fatalf("expected no runs during rebase, got: %v", ranCmds)
	}
}

func TestOctaneAddAndToggle(t *testing.T) {
	env := newTestEnv(t)
	env.setupCaddy()
	proj := env.makeProject("fastapp")
	_ = os.WriteFile(filepath.Join(proj, "artisan"), []byte("#!/usr/bin/env php\n"), 0o755)
	_ = os.WriteFile(filepath.Join(proj, "composer.json"), []byte(`{"require":{"laravel/octane":"^2.0"}}`), 0o644)
	_ = os.MkdirAll(filepath.Join(proj, "node_modules", "chokidar"), 0o755)

	origWd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(origWd) })
	_ = os.Chdir(proj)

	env.fake.handler = func(name string, args []string) runner.Result {
		if name == "lsof" || (name == "launchctl" && len(args) > 0 && args[0] == "print") || name == "which" {
			return runner.Result{ExitCode: 1}
		}
		return runner.Result{}
	}

	// 1. Auto-detects Octane from composer.json + artisan
	out, err := env.run("add", "fastapp", "--php", "8.4")
	if err != nil {
		t.Fatalf("add octane failed: %v\n%s", err, out)
	}
	e, _ := env.app.Registry.Get("fastapp")
	if e == nil || e.Type != "octane" {
		t.Fatalf("expected type=octane, got %+v", e)
	}
	if !strings.Contains(out, "Octane --watch") {
		t.Fatalf("expected Octane note in add output:\n%s", out)
	}

	// Verify igor-site wrapper supports octane:frankenphp with --admin-port (watching handled by igor watch)
	siteRunner, _ := os.ReadFile(filepath.Join(env.cfg.ShimDir, "igor-site"))
	for _, want := range []string{"octane:frankenphp", "--admin-port=", "OCTANE_HTTPS=true", "FRANKENPHP_BINARY="} {
		if !strings.Contains(string(siteRunner), want) {
			t.Fatalf("igor-site missing %q:\n%s", want, string(siteRunner))
		}
	}

	// 2. list and status show octane mode and admin port
	out, err = env.run("list")
	if err != nil || !strings.Contains(out, "8.4 (octane)") {
		t.Fatalf("expected '8.4 (octane)' in list:\n%s", out)
	}
	out, err = env.run("status", "fastapp")
	if err != nil || !strings.Contains(out, "watching for file changes") || !strings.Contains(out, "http://127.0.0.1:9101") {
		t.Fatalf("unexpected status output:\n%s", out)
	}

	// 3. Toggling Octane off & back on does NOT rewrite site plist
	beforePlist, _ := os.ReadFile(env.cfg.PlistPath("fastapp"))
	if out, err := env.run("octane", "fastapp", "--off"); err != nil {
		t.Fatalf("octane --off failed: %v\n%s", err, out)
	}
	e, _ = env.app.Registry.Get("fastapp")
	if e == nil || e.Type != "php" {
		t.Fatalf("expected type=php after --off, got %+v", e)
	}
	afterPlist, _ := os.ReadFile(env.cfg.PlistPath("fastapp"))
	if string(beforePlist) != string(afterPlist) {
		t.Fatalf("site plist should not change when toggling Octane")
	}

	if out, err := env.run("octane", "fastapp"); err != nil {
		t.Fatalf("octane enable failed: %v\n%s", err, out)
	}
	e, _ = env.app.Registry.Get("fastapp")
	if e == nil || e.Type != "octane" {
		t.Fatalf("expected type=octane after re-enable, got %+v", e)
	}
}

func TestNormalizeArgs(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{[]string{"portal.valuequest:queue", "restart"}, []string{"restart", "portal.valuequest:queue"}},
		{[]string{"portal.valuequest:queue", "start"}, []string{"start", "portal.valuequest:queue"}},
		{[]string{"portal.valuequest:queue", "stop"}, []string{"stop", "portal.valuequest:queue"}},
		{[]string{"portal.valuequest:queue", "logs", "--clear"}, []string{"logs", "portal.valuequest:queue", "--clear"}},
		{[]string{"portal.valuequest", "refresh", "--restart"}, []string{"refresh", "portal.valuequest", "--restart"}},
		{[]string{"portal.valuequest", "octane", "--off"}, []string{"octane", "portal.valuequest", "--off"}},
		{[]string{"portal.valuequest", "info"}, []string{"info", "portal.valuequest"}},
		{[]string{"portal.valuequest", "status"}, []string{"status", "portal.valuequest"}},
		{[]string{"portal.valuequest", "workers"}, []string{"workers", "portal.valuequest"}},
		{[]string{"portal.valuequest", "rm"}, []string{"rm", "portal.valuequest"}},
		{[]string{"proxy", "logs"}, []string{"logs", "proxy"}},
		{[]string{"proxy", "logs", "--clear"}, []string{"logs", "proxy", "--clear"}},
		{[]string{"proxy", "logs", "8080"}, []string{"proxy", "logs", "8080"}},
		// Backwards-compatible command-first forms stay unchanged
		{[]string{"restart", "portal.valuequest:queue"}, []string{"restart", "portal.valuequest:queue"}},
		{[]string{"logs", "--clear", "portal.valuequest:queue"}, []string{"logs", "--clear", "portal.valuequest:queue"}},
		{[]string{"start"}, []string{"start"}},
		{[]string{"--version"}, []string{"--version"}},
		{[]string{"help", "start"}, []string{"help", "start"}},
	}

	for _, tc := range cases {
		got := cli.NormalizeArgs(tc.in)
		if strings.Join(got, "\x00") != strings.Join(tc.want, "\x00") {
			t.Errorf("NormalizeArgs(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestTargetFirstCommandsEndToEnd(t *testing.T) {
	env := newTestEnv(t)
	env.setupCaddy()
	proj := env.makeProject("portal")
	_ = os.WriteFile(filepath.Join(proj, "Procfile.dev"), []byte("queue: php artisan queue:listen\n"), 0o644)

	origWd, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(origWd) })
	_ = os.Chdir(proj)

	env.fake.handler = func(name string, args []string) runner.Result {
		if name == "lsof" || (name == "launchctl" && len(args) > 0 && args[0] == "print") || name == "which" {
			return runner.Result{ExitCode: 1}
		}
		return runner.Result{}
	}

	if out, err := env.run("add", "portal.valuequest", "--php", "8.4"); err != nil {
		t.Fatalf("add failed: %v\n%s", err, out)
	}

	// Worker control: start, restart, stop
	for _, action := range []string{"start", "restart", "stop"} {
		out, err := env.run("portal.valuequest:queue", action)
		if err != nil {
			t.Fatalf("portal.valuequest:queue %s failed: %v\n%s", action, err, out)
		}
		if !strings.Contains(out, "portal.valuequest:queue") {
			t.Fatalf("expected worker name in output for %s:\n%s", action, out)
		}
	}

	// Logs --clear on worker and proxy
	workerLog := env.cfg.LogPath(env.cfg.AgentName("portal.valuequest:queue"))
	_ = os.WriteFile(workerLog, []byte("hello\n"), 0o644)
	if out, err := env.run("portal.valuequest:queue", "logs", "--clear"); err != nil {
		t.Fatalf("worker logs --clear failed: %v\n%s", err, out)
	}
	if raw, _ := os.ReadFile(workerLog); len(raw) != 0 {
		t.Fatalf("expected worker log cleared, got %q", string(raw))
	}

	proxyLog := env.cfg.LogPath("proxy")
	_ = os.WriteFile(proxyLog, []byte("proxy\n"), 0o644)
	if out, err := env.run("proxy", "logs", "--clear"); err != nil {
		t.Fatalf("proxy logs --clear failed: %v\n%s", err, out)
	}
	if raw, _ := os.ReadFile(proxyLog); len(raw) != 0 {
		t.Fatalf("expected proxy log cleared, got %q", string(raw))
	}

	// Info, status, refresh, workers, rm
	for _, action := range []string{"info", "status"} {
		out, err := env.run("portal.valuequest", action)
		if err != nil || !strings.Contains(out, "https://portal.valuequest.test") {
			t.Fatalf("portal.valuequest %s failed: %v\n%s", action, err, out)
		}
	}
	if out, err := env.run("portal.valuequest", "refresh"); err != nil {
		t.Fatalf("portal.valuequest refresh failed: %v\n%s", err, out)
	}
	if out, err := env.run("portal.valuequest", "workers"); err != nil {
		t.Fatalf("portal.valuequest workers failed: %v\n%s", err, out)
	}
	if out, err := env.run("portal.valuequest", "rm"); err != nil {
		t.Fatalf("portal.valuequest rm failed: %v\n%s", err, out)
	}
	if got, _ := env.app.Registry.Get("portal.valuequest"); got != nil {
		t.Fatalf("expected portal.valuequest removed")
	}
}
