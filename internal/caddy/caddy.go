package caddy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/value-quest/igor/internal/config"
	"github.com/value-quest/igor/internal/launchd"
	"github.com/value-quest/igor/internal/registry"
	"github.com/value-quest/igor/internal/runner"
	"github.com/value-quest/igor/internal/runtime"
)

type Manager struct {
	cfg      *config.Config
	run      runner.Runner
	runtimes *runtime.Manager
	launchd  *launchd.Manager
}

func New(cfg *config.Config, run runner.Runner, runtimes *runtime.Manager, ld *launchd.Manager) *Manager {
	return &Manager{cfg: cfg, run: run, runtimes: runtimes, launchd: ld}
}

func (m *Manager) ProxyBin() (string, error) {
	v, err := m.runtimes.NewestPHP()
	if err != nil {
		return "", err
	}
	return filepath.Join(m.cfg.PHPBin(v), "frankenphp"), nil
}

func (m *Manager) EnsureDefaultIni() error {
	if err := m.cfg.EnsureDir(m.cfg.IniDir); err != nil {
		return err
	}
	iniFile := filepath.Join(m.cfg.IniDir, "99-igor.ini")
	if _, err := os.Stat(iniFile); err == nil {
		return nil
	}
	content := `; Shared dev settings for all sites and the CLI (via PHP_INI_SCAN_DIR)
memory_limit = 512M
upload_max_filesize = 64M
post_max_size = 64M
max_execution_time = 120
display_errors = On
error_reporting = E_ALL
date.timezone = Europe/Zurich
opcache.enable = 1
opcache.enable_cli = 0
opcache.validate_timestamps = 1
opcache.revalidate_freq = 0
`
	return os.WriteFile(iniFile, []byte(content), 0o644)
}

func (m *Manager) EnsureFrontCaddyfile() error {
	if err := m.cfg.EnsureDir(m.cfg.IgorHome); err != nil {
		return err
	}
	if err := m.cfg.EnsureDir(m.cfg.SitesDir); err != nil {
		return err
	}
	if _, err := os.Stat(m.cfg.Caddyfile); err == nil {
		return nil
	}
	content := fmt.Sprintf(`{
	local_certs
	admin localhost:2019
	# Listens on all interfaces, so sites are reachable from your LAN unless
	# the macOS firewall blocks it. Binding only 127.0.0.1 to ports 80/443
	# needs root on macOS.
}

import %s/*.caddy
`, m.cfg.SitesDir)
	return os.WriteFile(m.cfg.Caddyfile, []byte(content), 0o644)
}

func (m *Manager) WriteProxyRunner() (string, error) {
	if err := m.cfg.EnsureDir(m.cfg.ShimDir); err != nil {
		return "", err
	}
	file := filepath.Join(m.cfg.ShimDir, "igor-proxy")
	content := `#!/bin/bash
# igor: runs the front proxy using the newest installed FrankenPHP runtime
set -eu
IGOR_HOME="${IGOR_HOME:-$HOME/.igor}"
PHP_ROOT="${IGOR_PHP_ROOT:-$HOME/frankenphp}"
v=$(ls -d "$PHP_ROOT"/php8.* 2>/dev/null | sed 's|.*/php||' | grep -E '^[0-9]+\.[0-9]+$' |
    sort -t. -k1,1nr -k2,2nr | head -1 || true)
if [ -z "$v" ] || [ ! -x "$PHP_ROOT/php$v/bin/frankenphp" ]; then
    echo "igor-proxy: no FrankenPHP runtime installed in $PHP_ROOT" >&2
    exit 1
fi
bin="$PHP_ROOT/php$v/bin"
export PATH="$bin:/usr/bin:/bin:/usr/sbin:/sbin"
exec "$bin/frankenphp" run --config "$IGOR_HOME/Caddyfile" --adapter caddyfile
`
	if existing, err := os.ReadFile(file); err != nil || string(existing) != content {
		tmp := file + ".tmp"
		if err := os.WriteFile(tmp, []byte(content), 0o755); err != nil {
			return "", err
		}
		if err := os.Rename(tmp, file); err != nil {
			return "", err
		}
	}
	return file, nil
}

// HasLaravelOctane reports whether dir is a Laravel project with laravel/octane in composer.json.
func HasLaravelOctane(dir string) bool {
	if _, err := os.Stat(filepath.Join(dir, "artisan")); err != nil {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(dir, "composer.json"))
	if err != nil {
		return false
	}
	var pkg struct {
		Require    map[string]string `json:"require"`
		RequireDev map[string]string `json:"require-dev"`
	}
	if err := json.Unmarshal(raw, &pkg); err != nil {
		return false
	}
	_, inReq := pkg.Require["laravel/octane"]
	_, inDev := pkg.RequireDev["laravel/octane"]
	return inReq || inDev
}

// ReloadOctaneWorkers reloads an Octane FrankenPHP site's workers via its Caddy admin API
// (same GET -> PATCH /config/apps/frankenphp flow as `php artisan octane:reload`).
func ReloadOctaneWorkers(port string) error {
	p, err := strconv.Atoi(port)
	if err != nil {
		return err
	}
	adminURL := fmt.Sprintf("http://127.0.0.1:%d/config/apps/frankenphp", p+1000)
	client := &http.Client{Timeout: 2 * time.Second}

	resp, err := client.Get(adminURL)
	if err != nil {
		return err
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("octane admin GET %s returned HTTP %d", adminURL, resp.StatusCode)
	}

	req, err := http.NewRequest(http.MethodPatch, adminURL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Cache-Control", "must-revalidate")

	patchResp, err := client.Do(req)
	if err != nil {
		return err
	}
	patchResp.Body.Close()
	if patchResp.StatusCode < 200 || patchResp.StatusCode >= 300 {
		return fmt.Errorf("octane admin PATCH %s returned HTTP %d", adminURL, patchResp.StatusCode)
	}
	return nil
}

// StopOctaneServer asks an Octane site's FrankenPHP admin API to shut down cleanly,
// preventing orphaned frankenphp child processes from holding the port after launchd stops php.
func StopOctaneServer(port string) {
	p, err := strconv.Atoi(port)
	if err != nil {
		return
	}
	stopURL := fmt.Sprintf("http://127.0.0.1:%d/stop", p+1000)
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Post(stopURL, "", nil)
	if err == nil {
		resp.Body.Close()
	}
}

func (m *Manager) WriteSiteRunner() (string, error) {
	if err := m.cfg.EnsureDir(m.cfg.ShimDir); err != nil {
		return "", err
	}
	file := filepath.Join(m.cfg.ShimDir, "igor-site")
	content := `#!/bin/bash
# igor: runs one site's FrankenPHP backend (or Laravel Octane, watched by igor watch) using sites.tsv
set -eu
name="$1"
IGOR_HOME="${IGOR_HOME:-$HOME/.igor}"
PHP_ROOT="${IGOR_PHP_ROOT:-$HOME/frankenphp}"
IFS=$'\t' read -r _ port type php dir _ < <(awk -F'\t' -v n="$name" '$1==n {print; exit}' "$IGOR_HOME/sites.tsv")
if [ -z "${php:-}" ]; then
    echo "igor-site: site '$name' not found in $IGOR_HOME/sites.tsv" >&2
    exit 1
fi
bin="$PHP_ROOT/php$php/bin"
export PATH="$bin:$HOME/.nvm/current/bin:$HOME/.volta/bin:$HOME/.fnm/current/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"
if [ "$type" = "octane" ]; then
    admin_port=$((port + 1000))
    # Clean up any orphaned frankenphp child still holding this site's admin port
    if curl -sf --max-time 1 -X POST "http://127.0.0.1:$admin_port/stop" >/dev/null 2>&1; then
        for _ in 1 2 3 4 5 6 7 8 9 10; do
            curl -sf --max-time 1 "http://127.0.0.1:$admin_port/config/" >/dev/null 2>&1 || break
            sleep 0.2
        done
    fi
    export FRANKENPHP_BINARY="$bin/frankenphp"
    export OCTANE_HTTPS=true
    cd "$dir"
    exec "$bin/php" artisan octane:frankenphp \
        --host=127.0.0.1 \
        --port="$port" \
        --admin-port="$admin_port"
fi
exec "$bin/frankenphp" run --config "$IGOR_HOME/backends/$name.Caddyfile" --adapter caddyfile
`
	if existing, err := os.ReadFile(file); err != nil || string(existing) != content {
		tmp := file + ".tmp"
		if err := os.WriteFile(tmp, []byte(content), 0o755); err != nil {
			return "", err
		}
		if err := os.Rename(tmp, file); err != nil {
			return "", err
		}
	}
	return file, nil
}

func (m *Manager) WriteProxyPlist() (bool, error) {
	if _, err := m.runtimes.NewestPHP(); err != nil {
		return false, err
	}
	runnerPath, err := m.WriteProxyRunner()
	if err != nil {
		return false, err
	}
	return m.launchd.WritePlist(
		"proxy",
		m.cfg.IgorHome,
		"/usr/bin:/bin:/usr/sbin:/sbin",
		[]string{runnerPath},
		[]launchd.EnvVar{
			{Key: "IGOR_HOME", Value: m.cfg.IgorHome},
			{Key: "IGOR_PHP_ROOT", Value: m.cfg.PHPRoot},
		},
		nil,
	)
}

func (m *Manager) WriteBackend(entry registry.Entry) (bool, error) {
	if err := m.cfg.EnsureDir(m.cfg.BackendsDir); err != nil {
		return false, err
	}
	mercureDataDir := filepath.Join(m.cfg.DataDir, "mercure")
	if err := m.cfg.EnsureDir(mercureDataDir); err != nil {
		return false, err
	}
	content := fmt.Sprintf(`# generated by igor - changes are overwritten
{
	frankenphp
	auto_https off
	admin off
	persist_config off
}

http://:%s {
	bind 127.0.0.1
	root * "%s"%s
	php_server {
		env HTTPS on
	}
}
`, entry.Port, entry.AbsoluteDocroot(), mercureDirectives(entry.Dir, filepath.Join(mercureDataDir, entry.Name+".db")))

	file := m.cfg.BackendCaddyfilePath(entry.Name)
	if existing, err := os.ReadFile(file); err == nil && string(existing) == content {
		return false, nil
	}
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o644); err != nil {
		return false, err
	}
	return true, os.Rename(tmp, file)
}

func (m *Manager) WriteSite(entry registry.Entry) (bool, error) {
	backendChanged, err := m.WriteBackend(entry)
	if err != nil {
		return false, err
	}
	runnerPath, err := m.WriteSiteRunner()
	if err != nil {
		return false, err
	}
	plistChanged, err := m.launchd.WritePlist(
		entry.Name,
		entry.Dir,
		"/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin",
		[]string{runnerPath, entry.Name},
		[]launchd.EnvVar{
			{Key: "IGOR_HOME", Value: m.cfg.IgorHome},
			{Key: "IGOR_PHP_ROOT", Value: m.cfg.PHPRoot},
		},
		nil,
	)
	if err != nil {
		return false, err
	}
	return backendChanged || plistChanged, nil
}

func (m *Manager) WriteRoute(name, port string) error {
	if err := m.cfg.EnsureDir(m.cfg.SitesDir); err != nil {
		return err
	}
	content := fmt.Sprintf("%s.%s {\n\treverse_proxy 127.0.0.1:%s\n}\n", name, m.cfg.TLD, port)
	return os.WriteFile(m.cfg.SiteRoutePath(name), []byte(content), 0o644)
}

func (m *Manager) RemoveRoute(name string) {
	_ = os.Remove(m.cfg.SiteRoutePath(name))
}

func (m *Manager) ReloadProxy() (bool, error) {
	if !m.launchd.IsRunning("proxy") {
		return false, nil
	}
	bin, err := m.ProxyBin()
	if err != nil {
		return false, err
	}
	if !m.run.Run(bin, "reload", "--config", m.cfg.Caddyfile, "--adapter", "caddyfile").OK() {
		return false, fmt.Errorf("proxy reload failed - check: igor proxy logs")
	}
	return true, nil
}
