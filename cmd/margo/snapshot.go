package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"path"
	"runtime"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/store"
)

func fsFlag(fs *flag.FlagSet) *string {
	var backend string
	fs.Func("fs", "filesystem backend: local, git-tree, layerfs, or layerfs-strict", func(value string) error {
		if !store.ValidCLIFSBackend(value) {
			return fmt.Errorf("expected local, git-tree, layerfs, or layerfs-strict")
		}
		backend = value
		return nil
	})
	return &backend
}

func commandBaseName(command string) string {
	normalized := strings.ReplaceAll(strings.TrimSpace(command), `\`, "/")
	base := path.Base(normalized)
	return strings.TrimSuffix(strings.ToLower(base), ".exe")
}

func layerFSDoctorMode(cfg layerfs.Config, goos string) string {
	if len(cfg.Args) > 0 {
		if commandBaseName(cfg.Command) == "docker" {
			return "docker"
		}
		return "exec"
	}
	if goos == "windows" && strings.TrimSpace(cfg.Command) == "" {
		return "wsl2"
	}
	return "native"
}

func doctorFS(ctx context.Context, w io.Writer, cfg store.Config) {
	switch cfg.FS.Backend {
	case "", "local":
		fmt.Fprintln(w, "fs: local (default, system filesystem)")
		return
	case "git-tree":
		fmt.Fprintln(w, "fs: git-tree (zero-disk git object tree, fallback to local)")
		return
	case "layerfs":
	default:
		fmt.Fprintf(w, "fs: %s\n", cfg.FS.Backend)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, err := layerfs.New(cfg.FS.LayerFS, "")
	if err == nil {
		err = client.ProbeStrict(ctx)
	}
	if err != nil {
		fmt.Fprintf(w, "fs: layerfs unavailable (falling back to local). Check fs.layerfs.command, args/WSL2 and the v2 store. %s\n", strings.Join(strings.Fields(err.Error()), " "))
		return
	}
	fmt.Fprintf(w, "fs: layerfs available (v2.x, %s)\n", layerFSDoctorMode(cfg.FS.LayerFS, runtime.GOOS))
}
