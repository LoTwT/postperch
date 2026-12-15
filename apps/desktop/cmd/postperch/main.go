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

	// Enforce single instance before starting AppKit or opening SQLite.
	if !mygo.App.RequestSingleInstanceLock() {
		return
	}

	var (
		svcMu sync.Mutex
		svc   *application.AppService
	)

	startup := ui.NewStartupTracker(bootStart, log.Printf)
	dataDirOverride := strings.TrimSpace(os.Getenv("POSTPERCH_DATA_DIR"))

	mygo.App.WhenReady(func() {
		paths, err := application.ResolveDataPaths(application.PathOptions{
			DataDir: dataDirOverride,
		})
		if err != nil {
			log.Printf("postperch: resolve data paths: %v", err)
			mygo.App.Exit(1)
			return
		}

		appSvc, err := application.NewAppService(context.Background(), application.Options{
			BuildInfo:      &info,
			Paths:          application.PathOptions{DataDir: paths.DataDir},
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
