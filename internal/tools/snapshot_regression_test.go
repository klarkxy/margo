package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/layerfs"
)

func busySnapshot(t *testing.T, mode string) *layerfs.Snapshot {
	t.Helper()
	dir := initRepo(t)
	for _, folder := range []string{"vendor", "node_modules"} {
		writeFile(t, dir, folder+"/pkg/common.js", "needle committed\n")
		writeFile(t, dir, folder+"/pkg/head_only.js", "needle fixed\n")
	}
	gitRun(t, dir, "add", "-f", ".")
	gitRun(t, dir, "commit", "-m", "pinned dependencies")
	sha := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	return &layerfs.Snapshot{Backend: mode, GitDir: dir, BaseSHA: sha, HeadSHA: sha, Base: "base", Head: "head", Client: layerStub(func([]string) (string, error) { return "", &layerfs.Error{Code: "Busy"} })}
}

func TestSnapshotDependencyPrecedence(t *testing.T) {
	s := busySnapshot(t, "layerfs")
	mainDir := t.TempDir()
	fallback := NewGitTreeBackend(s.GitDir, s.BaseSHA, s.HeadSHA, nil)
	env := Env{FS: NewLayerFSBackend(s, fallback, mainDir, nil), MainDir: mainDir}
	for _, folder := range []string{"vendor", "node_modules"} {
		prefix := folder + "/pkg/"
		writeFile(t, env.MainDir, prefix+"common.js", "needle shadow\n")
		writeFile(t, env.MainDir, prefix+"local_only.js", "needle installed\n")
		for _, tool := range []string{"find_files", "grep"} {
			args := fmt.Sprintf(`{"glob":"%s/**/*.js","pattern":"needle"}`, folder)
			got := callTool(t, env, tool, args)
			if !strings.Contains(got, "head_only.js") || !strings.Contains(got, "local_only.js") || !strings.Contains(got, "local install") || strings.Contains(got, "shadow") || tool == "grep" && !strings.Contains(got, "needle committed") {
				t.Errorf("%s: %s", tool, got)
			}
		}
		for _, name := range []string{"common.js", "local_only.js"} {
			got := callTool(t, env, "read_file", fmt.Sprintf(`{"path":%q}`, prefix+name))
			if name == "common.js" && (!strings.Contains(got, "committed") || strings.Contains(got, "local install")) || name == "local_only.js" && !strings.Contains(got, "local install") {
				t.Error(got)
			}
		}
	}
}

func TestSnapshotStrictMissingTrackedDependency(t *testing.T) {
	s := busySnapshot(t, "layerfs-strict")
	s.Client = layerStub(func([]string) (string, error) { return "", &layerfs.Error{Code: "NotFound"} })
	dir := t.TempDir()
	writeFile(t, dir, "vendor/pkg/common.js", "shadow")
	got, err := All(Env{FS: NewLayerFSBackend(s, nil, dir, nil), MainDir: dir})[0].Call(t.Context(), []byte(`{"path":"vendor/pkg/common.js"}`))
	if err == nil || s.Err() == nil || got != "" {
		t.Fatal(got, err, s.Err())
	}
}

func TestSnapshotBusyBaseReads(t *testing.T) {
	for _, mode := range []string{"layerfs-strict", "layerfs"} {
		s := busySnapshot(t, mode)
		for _, tc := range []struct {
			index int
			args  string
		}{{7, `{"files":[{"path":"vendor/pkg/common.js","base":true},{"path":"vendor/pkg/head_only.js","base":true}]}`}, {1, `{"path":"vendor/pkg/common.js"}`}} {
			snap := &layerfs.Snapshot{Backend: mode, Client: s.Client, GitDir: s.GitDir, HeadSHA: s.HeadSHA, BaseSHA: s.BaseSHA, Base: s.Base}
			var fallback codefs.Backend
			if mode != "layerfs-strict" {
				fallback = NewGitTreeBackend(snap.GitDir, snap.BaseSHA, snap.HeadSHA, nil)
			}
			got, err := All(Env{FS: NewLayerFSBackend(snap, fallback, "", nil)})[tc.index].Call(t.Context(), []byte(tc.args))
			if mode == "layerfs-strict" {
				if !layerfs.IsCode(err, "Busy") || !layerfs.IsCode(snap.Err(), "Busy") {
					t.Errorf("%d: %q %v %v", tc.index, got, err, snap.Err())
				}
			} else if err != nil || snap.Err() != nil || !strings.Contains(got, "committed") || tc.index == 7 && !strings.Contains(got, "fixed") {
				t.Errorf("%s: %q %v", mode, got, err)
			}
		}
	}
}

func TestSnapshotLongLine(t *testing.T) {
	chunk := strings.Repeat("a", 48<<10)
	for _, gitDir := range []string{"", t.TempDir()} {
		s := &layerfs.Snapshot{Backend: "layerfs-strict", GitDir: gitDir, Project: "s/p", Head: "main", HeadSHA: "abcdef12"}
		s.Client = layerStub(func(args []string) (string, error) {
			if !slices.Contains(args, "--offset") {
				return fmt.Sprintf(`{"size":%d,"text":%q,"line_truncated":true,"next_line":1,"next_offset":%d,"next_offset_proof":"signed","commit":"abcdef12"}`, len(chunk)+4, chunk, len(chunk)), nil
			}
			if !slices.Equal(args[5:], []string{"--at", "abcdef12", "--line", "1", "--offset", "49152", "--offset-proof", "signed"}) {
				return "", fmt.Errorf("bad args %q", args)
			}
			return fmt.Sprintf(`{"size":%d,"text":"end\n"}`, len(chunk)+4), nil
		})
		got, err := All(Env{FS: NewLayerFSBackend(s, nil, "", nil)})[6].Call(t.Context(), []byte(`{"path":"long.js"}`))
		if err != nil || !strings.Contains(got, "49156 bytes, longest line 49155 chars") {
			t.Fatal(got, err)
		}
	}
}

func TestSnapshotReadContinuation(t *testing.T) {
	for _, fault := range []string{"", "missing proof", "wrong proof", "stalled", "gap", "changed commit", "no cursor"} {
		t.Run(fault, func(t *testing.T) {
			s := &layerfs.Snapshot{Backend: "layerfs-strict", Project: "s/p", Head: "main", HeadSHA: "abcdef12"}
			calls := 0
			s.Client = layerStub(func(args []string) (string, error) {
				calls++
				if calls > 3 {
					return "", fmt.Errorf("loop")
				}
				if calls > 1 {
					want := []string{"--at", "abcdef12", "--line", "1", "--offset", fmt.Sprint((calls - 1) * 3), "--offset-proof", fmt.Sprint("p", calls-1)}
					if !slices.Equal(args[5:], want) {
						return "", fmt.Errorf("bad continuation %q", args)
					}
					if fault == "wrong proof" {
						return "", &layerfs.Error{Code: "InvalidInput", Message: "offsetProof does not match"}
					}
				}
				switch calls {
				case 1:
					proof := "p1"
					if fault == "missing proof" {
						proof = ""
					}
					if fault == "no cursor" {
						return `{"size":9,"text":"abc","line_truncated":true}`, nil
					}
					return fmt.Sprintf(`{"size":9,"text":"汉","line_truncated":true,"next_line":1,"next_offset":3,"next_offset_proof":%q,"commit":"abcdef12"}`, proof), nil
				case 2:
					offset := 6
					if fault == "stalled" {
						offset = 3
					}
					if fault == "gap" {
						offset = 7
					}
					commit := "abcdef12"
					if fault == "changed commit" {
						commit = "abcdef13"
					}
					return fmt.Sprintf(`{"size":9,"text":"abc","line_truncated":true,"next_line":1,"next_offset":%d,"next_offset_proof":"p2","commit":%q}`, offset, commit), nil
				default:
					return `{"size":9,"text":"def"}`, nil
				}
			})
			got, err := All(Env{FS: NewLayerFSBackend(s, nil, "", nil)})[0].Call(context.Background(), []byte(`{"path":"long.js"}`))
			if fault == "" {
				if err != nil || !strings.Contains(got, "汉abcdef") {
					t.Fatal(got, err)
				}
			} else if err == nil || s.Err() == nil || got != "" || calls > 2 {
				t.Fatal(got, err, s.Err(), calls)
			}
		})
	}
}
