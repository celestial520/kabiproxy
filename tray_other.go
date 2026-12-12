//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

func runTrayApp(ctrl *AppController, initialTab string, _ bool) int {
	if _, err := ctrl.StartUI(); err != nil {
		fmt.Fprintf(os.Stderr, "start ui failed: %v\n", err)
	}
	if err := ctrl.StartProxy(); err != nil {
		fmt.Fprintf(os.Stderr, "start proxy failed: %v\n", err)
		return 1
	}
	fmt.Printf("KabiProxy UI: %s\n", ctrl.UIURL())
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	ctrl.ShutdownAll()
	return 0
}
