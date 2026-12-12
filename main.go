package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func main() {
	os.Exit(runMain(os.Args[1:]))
}

func runMain(args []string) int {
	hasArg := func(flag string) bool {
		for _, a := range args {
			if a == flag {
				return true
			}
		}
		return false
	}

	if hasArg("--install-autostart") {
		if SetAutostart(true) {
			return 0
		}
		return 1
	}
	if hasArg("--remove-autostart") {
		if SetAutostart(false) {
			return 0
		}
		return 1
	}
	if hasArg(uiChildFlag) {
		return runUIChildWindow(args)
	}

	cleanupOldUpdateFiles(appDir(), dataDir())

	cfgMgr := NewConfigManager("")
	cfgMgr.Load()
	logger := NewLogger()
	logger.Init()
	engine := NewProxyEngine(cfgMgr, logger)
	ctrl := NewAppController(cfgMgr, logger, engine)

	if hasArg("--proxy") {
		if err := ctrl.StartProxy(); err != nil {
			fmt.Fprintf(os.Stderr, "listen failed: %v\n", err)
			return 1
		}
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		<-sig
		ctrl.ShutdownAll()
		return 0
	}

	initialTab := ""
	if hasArg("--status") {
		initialTab = "status"
	} else if hasArg("--settings") {
		initialTab = "settings"
	}

	return runTrayApp(ctrl, initialTab, hasArg("--after-update"))
}
