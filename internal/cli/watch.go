package cli

import (
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/value-quest/igor/internal/caddy"
	"github.com/value-quest/igor/internal/worker"
)

func (a *App) cmdWatch() *cobra.Command {
	return &cobra.Command{
		Use:    "watch",
		Short:  "Watch all registered sites for .php-version, composer.json, Procfile.dev, and git branch changes",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			a.Cfg.IsWatch = true
			a.UI.Interactive = false
			return a.runWatchLoop()
		},
	}
}

func siteFingerprint(dir string) string {
	var b strings.Builder
	for _, rel := range []string{".php-version", "composer.json", "Procfile.dev"} {
		p := filepath.Join(dir, rel)
		if info, err := os.Stat(p); err == nil {
			fmt.Fprintf(&b, "%s:%d:%d;", rel, info.ModTime().UnixNano(), info.Size())
		} else {
			fmt.Fprintf(&b, "%s:missing;", rel)
		}
	}
	if headPath, _ := worker.GitHeadPath(dir); headPath != "" {
		if raw, err := os.ReadFile(headPath); err == nil {
			fmt.Fprintf(&b, "HEAD:%s;", strings.TrimSpace(string(raw)))
		}
	}
	return b.String()
}

// octaneCodeFingerprint computes a fast aggregate fingerprint of Laravel source files
// so igor watch can reload Octane FrankenPHP workers on any code/config/.env change.
func octaneCodeFingerprint(dir string) string {
	var count int64
	var maxMod int64
	var sumSize int64

	addFile := func(p string) {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			count++
			if mt := info.ModTime().UnixNano(); mt > maxMod {
				maxMod = mt
			}
			sumSize += info.Size()
		}
	}

	for _, rel := range []string{".env", "composer.lock"} {
		addFile(filepath.Join(dir, rel))
	}

	for _, sub := range []string{"app", "bootstrap", "config", "database", "public", "resources", "routes"} {
		root := filepath.Join(dir, sub)
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				name := d.Name()
				if name == "cache" && sub == "bootstrap" {
					return filepath.SkipDir
				}
				if name == "build" || name == "hot" || name == "storage" || name == "node_modules" || name == "vendor" {
					return filepath.SkipDir
				}
				return nil
			}
			if info, err := d.Info(); err == nil {
				count++
				if mt := info.ModTime().UnixNano(); mt > maxMod {
					maxMod = mt
				}
				sumSize += info.Size()
			}
			return nil
		})
	}
	return fmt.Sprintf("%d:%d:%d", count, maxMod, sumSize)
}

func (a *App) runWatchLoop() error {
	fmt.Fprintf(a.UI.Out, "--- %s igor watch started\n", time.Now().Format("2006-01-02 15:04:05"))

	var mu sync.Mutex
	fingerprints := map[string]string{}
	octaneFingerprints := map[string]string{}
	inProgress := map[string]bool{}

	// Seed initial fingerprints and branch states for all registered sites
	if entries, err := a.Registry.All(); err == nil {
		for _, e := range entries {
			if !e.IsPHPSite() {
				continue
			}
			worker.SeedBranchState(a.Cfg, e.Name, e.Dir)
			fingerprints[e.Name] = siteFingerprint(e.Dir)
			if e.IsOctane() {
				octaneFingerprints[e.Name] = octaneCodeFingerprint(e.Dir)
			}
		}
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-sigCh:
			fmt.Fprintf(a.UI.Out, "--- %s igor watch stopped\n", time.Now().Format("2006-01-02 15:04:05"))
			return nil
		case <-ticker.C:
			entries, err := a.Registry.All()
			if err != nil {
				continue
			}
			seen := map[string]bool{}
			for _, e := range entries {
				if !e.IsPHPSite() {
					continue
				}
				seen[e.Name] = true
				fp := siteFingerprint(e.Dir)

				mu.Lock()
				prev, known := fingerprints[e.Name]
				busy := inProgress[e.Name]
				if !known {
					worker.SeedBranchState(a.Cfg, e.Name, e.Dir)
					fingerprints[e.Name] = fp
					if e.IsOctane() {
						octaneFingerprints[e.Name] = octaneCodeFingerprint(e.Dir)
					}
					mu.Unlock()
					continue
				}
				if fp != prev && !busy {
					fingerprints[e.Name] = fp
					inProgress[e.Name] = true
					mu.Unlock()

					siteName := e.Name
					siteDir := e.Dir
					isOctane := e.IsOctane()
					go func() {
						defer func() {
							mu.Lock()
							fingerprints[siteName] = siteFingerprint(siteDir)
							if isOctane {
								octaneFingerprints[siteName] = octaneCodeFingerprint(siteDir)
							}
							delete(inProgress, siteName)
							mu.Unlock()
						}()
						fmt.Fprintf(a.UI.Out, "--- %s [%s] .php-version, composer.json, Procfile.dev or git branch changed\n", time.Now().Format("2006-01-02 15:04:05"), siteName)
						if err := a.RefreshSite(siteName, false); err != nil {
							a.UI.Error(err.Error())
							a.Notify(err.Error())
							return
						}
						if err := a.ReloadProxyOrWarn(); err != nil {
							a.UI.Error(err.Error())
						}
					}()
					continue
				}

				if e.IsOctane() && !busy {
					codeFP := octaneCodeFingerprint(e.Dir)
					prevCode, hasCode := octaneFingerprints[e.Name]
					if !hasCode {
						octaneFingerprints[e.Name] = codeFP
						mu.Unlock()
						continue
					}
					if codeFP != prevCode {
						octaneFingerprints[e.Name] = codeFP
						mu.Unlock()
						siteName := e.Name
						sitePort := e.Port
						go func() {
							if err := caddy.ReloadOctaneWorkers(sitePort); err != nil {
								fmt.Fprintf(a.UI.Out, "--- %s [%s] Octane reload failed: %v\n", time.Now().Format("2006-01-02 15:04:05"), siteName, err)
							} else {
								fmt.Fprintf(a.UI.Out, "--- %s [%s] Octane workers reloaded\n", time.Now().Format("2006-01-02 15:04:05"), siteName)
							}
						}()
						continue
					}
				}
				mu.Unlock()
			}

			mu.Lock()
			for name := range fingerprints {
				if !seen[name] {
					delete(fingerprints, name)
					delete(octaneFingerprints, name)
				}
			}
			mu.Unlock()
		}
	}
}
