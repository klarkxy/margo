package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"runtime"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/store"
)

func snapshotFlag(fs *flag.FlagSet) *string {
	var backend string
	fs.Func("snapshot-backend", "committed snapshot: worktree, auto, layerfs, or layerfs-strict", func(value string) error {
		if !store.ValidSnapshotBackend(value) && value != "layerfs-strict" {
			return fmt.Errorf("expected worktree, auto, layerfs, or layerfs-strict")
		}
		backend = value
		return nil
	})
	return &backend
}

func doctorLayerFS(ctx context.Context, w io.Writer, cfg store.Config) {
	if cfg.SnapshotBackend == "" || cfg.SnapshotBackend == "worktree" {
		fmt.Fprintln(w, "layerfs: disabled (optional, using git worktree)")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, err := layerfs.New(cfg.LayerFS, "")
	if err == nil {
		err = client.Probe(ctx)
	}
	if err != nil {
		fmt.Fprintf(w, "layerfs: unavailable (optional, falling back to git worktree). Check layerfs.command, WSL2 and the v2 store. %s\n", strings.Join(strings.Fields(err.Error()), " "))
		return
	}
	mode := "native"
	if runtime.GOOS == "windows" && cfg.LayerFS.Command == "" {
		mode = "wsl2"
	}
	fmt.Fprintf(w, "layerfs: available (v2.x, %s)\n", mode)
}
