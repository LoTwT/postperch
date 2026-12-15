package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/LoTwT/postperch/apps/desktop/internal/application"
	"github.com/LoTwT/postperch/apps/desktop/internal/buildinfo"
	"github.com/LoTwT/postperch/apps/desktop/internal/secrets"
	"github.com/LoTwT/postperch/apps/desktop/internal/ui"
	"github.com/egoist/mygo"
)

func main() {
	bootStart := time.Now()
	info := buildinfo.Current()
	if len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Printf("PostPerch %s (%s)\n", info.ProductVersion, info.CommitSHA)
		return
	}
	if info.IsDevBuild {
		// Isolate app name (and thus PathUserData and single-instance lock key) even if a
		// `-tags postperch_dev` build was packaged with the production bundle configuration.
		mygo.App.SetName(buildinfo.DevAppName)
	} else if !mygo.App.IsPackaged() {
		if mygo.IsDev() {
			mygo.App.SetName(buildinfo.DevAppName)
		} else {
			mygo.App.SetName(buildinfo.ProductionAppName)
		}
	}
	mygo.App.SetVersion(info.ProductVersion)

	dataDirOverride := strings.TrimSpace(os.Getenv(application.EnvDataDir))
	var preResolvedPaths *application.DataPaths
	if dataDirOverride != "" {
		resolved, err := application.ResolveDataPaths(application.PathOptions{
			DataDir: dataDirOverride,
		})
		if err != nil {
			log.Printf("postperch: invalid %s: %v", application.EnvDataDir, err)
			os.Exit(1)
		}
		preResolvedPaths = &resolved
		if resolved.IsIsolated && resolved.SingleInstanceAppName != "" {
			// Scope MyGo's single-instance IPC socket & lock to the isolated directory so
			// isolated runs never collide with or activate a running production/dev instance.
			mygo.App.SetName(resolved.SingleInstanceAppName)
		}
	}

	// Enforce single instance before starting AppKit or opening SQLite.
	if !mygo.App.RequestSingleInstanceLock() {
		return
	}

	var (
		svcMu sync.Mutex
		svc   *application.AppService
	)

	startup := ui.NewStartupTracker(bootStart, log.Printf)

	mygo.App.WhenReady(func() {
		var (
			paths application.DataPaths
			err   error
		)
		if preResolvedPaths != nil {
			paths = *preResolvedPaths
		} else {
			paths, err = application.ResolveDataPaths(application.PathOptions{})
			if err != nil {
				log.Printf("postperch: resolve data paths: %v", err)
				mygo.App.Exit(1)
				return
			}
		}

		appSvc, err := application.NewAppService(context.Background(), application.Options{
			BuildInfo:      &info,
			Paths:          application.PathOptions{DataDir: dataDirOverride},
			SecretsOptions: secrets.Options{Service: paths.KeychainService},
			SingleInstance: application.NewMyGoSingleInstanceGuard(paths.LockPath),
			Power:          application.NewMyGoPowerController(),
			Autostart:      application.NewMyGoAutostartManager(),
		})
		if err != nil {
			if errors.Is(err, application.ErrAlreadyRunning) {
				mygo.App.Exit(0)
				return
			}
			log.Printf("postperch: start application service: %v", err)
			mygo.App.Exit(1)
			return
		}

		if paths.IsIsolated {
			log.Printf("postperch: isolated run keychain_service=%s", paths.KeychainService)
		}
		startup.MarkCoreReady(time.Now())

		svcMu.Lock()
		svc = appSvc
		svcMu.Unlock()

		if _, err := ui.StartHostWithOptions(appSvc, ui.HostOptions{
			Startup: startup,
		}); err != nil {
			log.Printf("postperch: start native UI host: %v", err)
			_ = appSvc.Close()
			mygo.App.Exit(1)
			return
		}
	})

	runErr := mygo.App.Run()

	svcMu.Lock()
	activeSvc := svc
	svcMu.Unlock()
	if activeSvc != nil {
		if err := activeSvc.Close(); err != nil {
			log.Printf("postperch: close application service: %v", err)
		}
	}

	if runErr != nil {
		log.Printf("postperch: app run error: %v", runErr)
		os.Exit(1)
	}
}
