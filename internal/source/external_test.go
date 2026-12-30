package source

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/diff"
)

func TestSnapshotRejectCacheInRepo(t *testing.T) {
	root := t.TempDir()
	if err := checkSnapshotCache(root, filepath.Join(root, "new", "cache")); err == nil {
		t.Fatal("accepted cache inside repo")
	}
	if err := checkSnapshotCache(root, t.TempDir()); err != nil {
		t.Fatal(err)
	}
}

type diffFixture struct {
	t     *testing.T
	pages []string
	calls []string
}

func (f *diffFixture) Call(_ context.Context, _ []byte, out any, args ...string) error {
	f.calls = append(f.calls, strings.Join(args, " "))
	if len(f.pages) == 0 {
		f.t.Fatal("unexpected call")
	}
	p := f.pages[0]
	f.pages = f.pages[1:]
	return json.Unmarshal([]byte(p), out)
}
func TestLayerFSExternal(t *testing.T) {
	f := &diffFixture{t: t, pages: []string{
		`{"from":"12345678","to":"abcdef12","items":[{"path":"/x.go","change":"modified","type":"file","hunks":[{"op":" ","text":"package x"},{"op":"-","text":"old"},{"op":"+","text":"new"}]},{"path":"/touched.go","change":"mtime","type":"file"},{"path":"/rewritten.go","change":"identity","type":"file"},{"path":"/newdir","change":"added","type":"dir"}],"next_cursor":"next"}`,
		`{"from":"12345678","to":"abcdef12","items":[{"path":"/.env","change":"added","hunks":[{"op":"+","text":"private"}]},{"path":"/b","change":"added","no_text":"binary"}]}`}}
	in, err := externalDiff(t.Context(), f, "/home/a", Options{LayerFSProject: "shop/api", LayerFSBranch: "feature"})
	if err != nil {
		t.Fatal(err)
	}
	if f.calls[0] != "commit diff shop/api feature --detail --with patch" || !strings.HasSuffix(f.calls[1], "--cursor next") || in.FS == nil || !in.IsFrozen() || in.FS.Identity().Head != "abcdef12" || in.FS.Identity().Base != "12345678" || !in.FS.Identity().External {
		t.Fatal(f.calls, in)
	}
	files := in.Diff.Files
	if len(files) != 3 || len(files[0].Hunks) != 0 || files[0].ExcludedReason != sensitivePathReason || !files[1].Binary || files[2].Added != 1 || files[2].Deleted != 1 || files[2].Hunks[0].Lines[2].HeadLine != 2 {
		t.Fatal(files)
	}
}
func TestLayerFSExternalRejectsDrift(t *testing.T) {
	f := &diffFixture{t: t, pages: []string{`{"from":"12345678","to":"abcdef12","items":[],"next_cursor":"next"}`, `{"from":"12345678","to":"abcdef13","items":[]}`}}
	_, err := externalDiff(t.Context(), f, "root", Options{LayerFSProject: "s/p", Base: "A", Head: "B"})
	if err == nil || !strings.HasSuffix(f.calls[0], "--from A") {
		t.Fatal(f.calls, err)
	}
	file, err := (layerChange{Path: "/large", Change: "added", Omitted: true}).file()
	if err != nil || file.ExcludedReason != diff.ExclusionSizeLimit {
		t.Fatal(file, err)
	}
}
