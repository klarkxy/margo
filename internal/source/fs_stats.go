package source

import (
	"context"
	"errors"
	"time"

	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/perf"
	"github.com/klarkxy/margo/internal/store"
)

func recordFS(ctx context.Context, in *ReviewInput, requested string, err error, started time.Time) {
	if in == nil || in.FS == nil {
		return
	}
	if requested == "" {
		requested = store.DefaultFSBackend
		if in.Mode == ModeWorktree {
			requested = "local"
		}
	}
	f := perf.Filesystem{Requested: requested, Effective: in.FS.Name(), PrepareMS: time.Since(started).Milliseconds(), Reused: in.WorktreeReused}
	var op *layerfs.OpError
	switch {
	case errors.Is(err, errCooling):
		f.Fallback = "cooldown"
	case errors.Is(err, errAssetImport):
		f.Fallback = "asset_batch"
	case errors.As(err, &op) && op.Source != "":
		f.Fallback = string(op.Source)
	case err != nil:
		f.Fallback = "unavailable"
	}
	in.FSStats = &perf.FSStats{Setup: f}
	if job := perf.JobFrom(ctx); job != nil {
		job.FS = in.FSStats
	}
}
