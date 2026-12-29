package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

func trayCommand(cli string) *exec.Cmd {
	name := "margo-tray"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	return exec.Command(filepath.Join(filepath.Dir(cli), name), "--show")
}

func runGUI(args []string) int {
	if len(args) != 0 {
		fmt.Fprintln(os.Stderr, "usage: margo gui")
		return 2
	}
	cli, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	cmd := trayCommand(cli)
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "Cannot open Margo. Install margo-tray alongside the CLI. %v\n", err)
		return 1
	}
	if err := cmd.Process.Release(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
