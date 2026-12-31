package source

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/klarkxy/margo/internal/layerfs"
)

var errAssetImport = errors.New("LayerFS import requires too many individual asset writes")
var errCooling = errors.New("LayerFS sync cooling down")

// Current JSON apply only encodes text. Prefer a complete Git snapshot over
// a partial projection. Only count changed paths after ancestor selection.
// Strict and explicit live snapshots must still attempt the requested import.
func tooManyAssets(changes []treeChange) bool {
	n := 0
	for _, ch := range changes {
		if ch.oid == "" {
			continue
		}
		switch strings.ToLower(filepath.Ext(ch.path)) {
		case ".png", ".jpg", ".jpeg", ".webp", ".gif", ".zip", ".gz", ".woff", ".woff2", ".ttf", ".mp3", ".ogg", ".wav", ".mp4", ".pdf", ".wasm", ".ico", ".bin":
			n++
		}
		if n >= 128 {
			return true
		}
	}
	return false
}

// Store a bounded deadline under the existing cross-process writer lock.
// Do not persist user commands, arguments or errors. A configuration change
// immediately makes a prior failure inapplicable.
func (c *snapshotCache) backoffPath(cfg layerfs.Config) string {
	data, _ := json.Marshal(cfg)
	return fmt.Sprintf("%s.%x.retry", c.indexPath, sha256.Sum256(data))
}

func cooling(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var until time.Time
	if until.UnmarshalText(data) != nil {
		return false
	}
	d := time.Until(until)
	return d > 0 && d <= 30*time.Minute
}

func recordSyncResult(parent context.Context, path string, err error) {
	if parent.Err() != nil {
		return
	}
	if err == nil {
		_ = os.Remove(path)
		return
	}
	var op *layerfs.OpError
	if !errors.Is(err, errAssetImport) && !(errors.As(err, &op) && (op.Source == layerfs.TimeoutSync || op.Source == layerfs.TimeoutCall)) {
		return
	}
	delay := 30 * time.Minute
	if op != nil && op.Op == "head_sync" {
		delay = 5 * time.Minute
	}
	data, _ := time.Now().Add(delay).MarshalText()
	if e := os.WriteFile(path, data, 0600); e != nil {
		logf("warning: cannot persist LayerFS cooldown: %v", e)
	}
}
