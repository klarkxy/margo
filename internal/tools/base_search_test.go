package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/layerfs"
	"github.com/klarkxy/margo/internal/llm"
	"github.com/klarkxy/margo/internal/ptc"
)

func TestBaseGrepAndFindDeletedAndRenamedFiles(t *testing.T) {
	dir := initRepo(t)
	gitRun(t, dir, "config", "core.autocrlf", "false")

	writeFile(t, dir, "pkg/legacy.go", "package pkg\n\nfunc OldLegacyHelper() int {\n\treturn 42\n}\n\nfunc callLegacy() int {\n\treturn OldLegacyHelper()\n}\n")
	writeFile(t, dir, "pkg/old_name.go", "package pkg\n\nconst OldOnlyToken = \"base_val\"\n")
	writeFile(t, dir, "pkg/shared.go", "package pkg\n\nconst SharedState = \"shared_v1\"\n")
	writeFile(t, dir, "config/app.yaml", "service: margo\nold_feature_flag: true\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	gitRun(t, dir, "rm", "pkg/legacy.go")
	gitRun(t, dir, "mv", "pkg/old_name.go", "pkg/new_name.go")
	writeFile(t, dir, "pkg/new_name.go", "package pkg\n\nconst NewToken = \"head_val\"\n")
	writeFile(t, dir, "pkg/shared.go", "package pkg\n\nconst SharedState = \"shared_v2\"\n")
	writeFile(t, dir, "config/app.yaml", "service: margo\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "head")

	// Add uncommitted dirty edit and untracked file to verify base=true ignores head worktree and never mutates it.
	writeFile(t, dir, "pkg/shared.go", "package pkg\n\nconst SharedState = \"shared_dirty\"\n")
	writeFile(t, dir, "untracked.go", "package main\n\n// OldLegacyHelper in untracked head file\n")
	statusBefore := gitRun(t, dir, "status", "--porcelain")

	env := Env{RepoDir: dir, MainDir: dir, Base: base, Worktree: true}

	// Default head grep does not see deleted legacy.go, sees untracked.go, and has no SIDE: base prefix.
	headGrep := callTool(t, env, "grep", `{"pattern":"OldLegacyHelper"}`)
	if strings.Contains(headGrep, "SIDE: base") || strings.Contains(headGrep, "pkg/legacy.go") || !strings.Contains(headGrep, "untracked.go") {
		t.Fatalf("unexpected head grep: %q", headGrep)
	}

	// base=true grep finds deleted function and caller in base with SIDE/REVISION prefix and base line numbers.
	baseGrep := callTool(t, env, "grep", `{"pattern":"OldLegacyHelper","base":true,"context":1}`)
	wantPrefix := "SIDE: base\nREVISION: " + base + "\n" + baseGrepNotice + "\n"
	if !strings.HasPrefix(baseGrep, wantPrefix) {
		t.Fatalf("missing base header prefix:\n%s", baseGrep)
	}
	for _, want := range []string{"pkg/legacy.go:3:func OldLegacyHelper() int {", "pkg/legacy.go:8:\treturn OldLegacyHelper()", "pkg/legacy.go-4-\treturn 42"} {
		if !strings.Contains(baseGrep, want) {
			t.Errorf("base grep missing %q:\n%s", want, baseGrep)
		}
	}
	if strings.Contains(baseGrep, "untracked.go") {
		t.Errorf("base grep leaked untracked head file:\n%s", baseGrep)
	}

	// Renamed file is searchable by old path and old symbol; head-only symbol is absent.
	renamedGrep := callTool(t, env, "grep", `{"pattern":"oldonlytoken","ignore_case":true,"base":true}`)
	if !strings.HasPrefix(renamedGrep, wantPrefix) || !strings.Contains(renamedGrep, "pkg/old_name.go:3:const OldOnlyToken") || strings.Contains(renamedGrep, "pkg/new_name.go") {
		t.Fatalf("renamed base grep unexpected:\n%s", renamedGrep)
	}

	// Removed config key is searchable with glob filter.
	cfgGrep := callTool(t, env, "grep", `{"pattern":"old_feature_flag","glob":"config/*.yaml","base":true}`)
	if !strings.HasPrefix(cfgGrep, wantPrefix) || !strings.Contains(cfgGrep, "config/app.yaml:2:old_feature_flag: true") {
		t.Fatalf("config base grep unexpected:\n%s", cfgGrep)
	}

	// Modified file reflects committed base content, not committed head or dirty worktree.
	sharedBase := callTool(t, env, "grep", `{"pattern":"shared_v1","base":true}`)
	if !strings.Contains(sharedBase, "pkg/shared.go:3:const SharedState = \"shared_v1\"") {
		t.Fatalf("shared base grep unexpected:\n%s", sharedBase)
	}
	for _, headOnly := range []string{"shared_v2", "shared_dirty"} {
		miss := callTool(t, env, "grep", fmt.Sprintf(`{"pattern":%q,"base":true}`, headOnly))
		if !strings.HasPrefix(miss, wantPrefix) || !strings.Contains(miss, "Found 0 matches in 0 files") {
			t.Fatalf("base grep unexpectedly matched %s:\n%s", headOnly, miss)
		}
	}

	// Modes: files, count, and pagination (max_results + offset).
	filesMode := callTool(t, env, "grep", `{"pattern":"OldLegacyHelper","mode":"files","base":true}`)
	if !strings.HasPrefix(filesMode, wantPrefix) || !strings.Contains(filesMode, "Found 1 files (showing 1, offset 0)\npkg/legacy.go\n") {
		t.Fatalf("files mode unexpected:\n%s", filesMode)
	}
	countMode := callTool(t, env, "grep", `{"pattern":"OldLegacyHelper","mode":"count","base":true}`)
	if !strings.HasPrefix(countMode, wantPrefix) || !strings.Contains(countMode, "Found 2 matches in 1 files (showing 1 files, offset 0)\npkg/legacy.go:2\n") {
		t.Fatalf("count mode unexpected:\n%s", countMode)
	}
	page1 := callTool(t, env, "grep", `{"pattern":"OldLegacyHelper","max_results":1,"offset":0,"base":true}`)
	if !strings.HasPrefix(page1, wantPrefix) || !strings.Contains(page1, "Use offset=1 to continue.") || strings.Contains(page1, ":8:") {
		t.Fatalf("page1 unexpected:\n%s", page1)
	}
	page2 := callTool(t, env, "grep", `{"pattern":"OldLegacyHelper","max_results":1,"offset":1,"base":true}`)
	if !strings.HasPrefix(page2, wantPrefix) || !strings.Contains(page2, "pkg/legacy.go:8:") || strings.Contains(page2, ":3:") {
		t.Fatalf("page2 unexpected:\n%s", page2)
	}

	// find_files with base=true discovers deleted and old renamed paths, not head-only or untracked files.
	baseFind := callTool(t, env, "find_files", `{"glob":"**/*.go","base":true}`)
	wantFindPrefix := "SIDE: base\nREVISION: " + base + "\n" + baseFindNotice + "\n"
	if !strings.HasPrefix(baseFind, wantFindPrefix) {
		t.Fatalf("find_files base missing prefix:\n%s", baseFind)
	}
	body := strings.TrimPrefix(baseFind, wantFindPrefix)
	if body != "pkg/legacy.go\npkg/old_name.go\npkg/shared.go\n" {
		t.Fatalf("find_files base body = %q", body)
	}
	emptyFind := callTool(t, env, "find_files", `{"glob":"**/*.rs","base":true}`)
	if emptyFind != wantFindPrefix {
		t.Fatalf("empty find_files base = %q, want %q", emptyFind, wantFindPrefix)
	}

	// Default find_files (base=false) stays on head and omits SIDE: base.
	headFind := callTool(t, env, "find_files", `{"glob":"**/*.go","base":false}`)
	if strings.Contains(headFind, "SIDE: base") || strings.Contains(headFind, "pkg/legacy.go") || !strings.Contains(headFind, "pkg/new_name.go") {
		t.Fatalf("head find_files unexpected:\n%s", headFind)
	}

	// Head worktree must remain untouched.
	if statusAfter := gitRun(t, dir, "status", "--porcelain"); statusAfter != statusBefore {
		t.Fatalf("worktree mutated:\nbefore: %q\nafter:  %q", statusBefore, statusAfter)
	}
	sharedData, err := os.ReadFile(filepath.Join(dir, "pkg", "shared.go"))
	if err != nil || !strings.Contains(string(sharedData), "shared_dirty") {
		t.Fatalf("dirty file altered: %q %v", sharedData, err)
	}
}

func TestBaseSearchNoBaseAvailable(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.go", "package a\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "initial")

	env := Env{RepoDir: dir, Worktree: true}
	set := All(env)
	host := agent.RunConfig{Tools: set}.PTCHost()

	for _, tc := range []struct{ name, args string }{
		{"grep", `{"pattern":"package","base":true}`},
		{"find_files", `{"glob":"*.go","base":true}`},
	} {
		for _, tool := range set {
			if tool.Name() != tc.name {
				continue
			}
			out, err := tool.Call(t.Context(), json.RawMessage(tc.args))
			if err == nil || !strings.Contains(err.Error(), "no base version is available") || out != "" {
				t.Errorf("native %s without base: out=%q err=%v", tc.name, out, err)
			}
		}
		if data, err := host.Call(t.Context(), tc.name, json.RawMessage(tc.args)); err == nil || data != nil {
			t.Errorf("PTC %s without base: data=%s err=%v", tc.name, data, err)
		}
	}

	// External LayerFS snapshot without BaseSHA fails clearly without invoking LayerFS or poisoning Snapshot.Err().
	calls := 0
	s := &layerfs.Snapshot{
		Backend: "layerfs-strict",
		Project: "s/p",
		Head:    "main",
		Base:    "main",
		HeadSHA: "head1234",
		Client:  layerStub(func([]string) (string, error) { calls++; return `{"items":[]}`, nil }),
	}
	snapSet := All(Env{Snapshot: s})
	for _, tc := range []struct{ name, args string }{
		{"grep", `{"pattern":"x","base":true}`},
		{"find_files", `{"glob":"*","base":true}`},
	} {
		for _, tool := range snapSet {
			if tool.Name() != tc.name {
				continue
			}
			out, err := tool.Call(t.Context(), json.RawMessage(tc.args))
			if err == nil || !strings.Contains(err.Error(), "no base version is available") || out != "" {
				t.Errorf("external layerfs %s without base: out=%q err=%v", tc.name, out, err)
			}
		}
	}
	if calls != 0 || s.Err() != nil {
		t.Fatalf("unexpected LayerFS calls=%d or strict failure=%v", calls, s.Err())
	}
}

func TestBaseSearchSecurityPolicyAndSymlinks(t *testing.T) {
	dir := initRepo(t)
	gitRun(t, dir, "config", "core.autocrlf", "false")

	writeFile(t, dir, "ok.go", "package p\n// needle allowed\n")
	writeFile(t, dir, ".env", "SECRET=needle\n")
	writeFile(t, dir, "certs/server.key", "PRIVATE KEY needle\n")
	writeFile(t, dir, "private.go", "package p\n// needle sensitive\n")
	writeFile(t, dir, "renamed_secret_old.txt", "needle old secret\n")
	writeFile(t, dir, "vendor/pkg/dep.js", "needle base dep\n")
	writeFile(t, dir, "vendor/.env-alias/dep.js", "needle denied dep\n")
	gitRun(t, dir, "add", "-f", ".")

	// Commit a 120000 symlink whose target string contains "needle" and escapes the repo.
	writeFile(t, dir, "tmp_target", "../outside/needle.txt")
	linkBlob := strings.TrimSpace(gitRun(t, dir, "hash-object", "-w", "tmp_target"))
	_ = os.Remove(filepath.Join(dir, "tmp_target"))
	gitRun(t, dir, "update-index", "--add", "--cacheinfo", "120000,"+linkBlob+",link_escape.go")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	// Mutate head and local MainDir vendor files to confirm base=true never reads local disk.
	gitRun(t, dir, "rm", "-r", "vendor")
	gitRun(t, dir, "mv", "renamed_secret_old.txt", "renamed_secret_new.txt")
	gitRun(t, dir, "commit", "-am", "head")
	mainDir := t.TempDir()
	writeFile(t, mainDir, "vendor/pkg/dep.js", "needle local disk\n")
	writeFile(t, dir, "vendor/pkg/dep.js", "needle head worktree\n")

	env := Env{
		RepoDir:        dir,
		MainDir:        mainDir,
		Base:           base,
		Worktree:       true,
		SensitivePaths: []string{"PRIVATE.go", "renamed_secret_old.txt", "renamed_secret_new.txt"},
	}

	forbidden := []string{".env", "server.key", "private.go", "renamed_secret_old.txt", "link_escape.go", ".env-alias", "local disk", "head worktree"}

	for _, mode := range []string{"content", "files", "count"} {
		out := callTool(t, env, "grep", fmt.Sprintf(`{"pattern":"needle","mode":%q,"base":true}`, mode))
		if !strings.Contains(out, "ok.go") || !strings.Contains(out, "vendor/pkg/dep.js") {
			t.Errorf("grep mode=%s missing allowed base matches:\n%s", mode, out)
		}
		for _, bad := range forbidden {
			if strings.Contains(out, bad) {
				t.Errorf("grep mode=%s leaked %q:\n%s", mode, bad, out)
			}
		}
	}

	findOut := callTool(t, env, "find_files", `{"glob":"**/*","base":true}`)
	if !strings.Contains(findOut, "ok.go") || !strings.Contains(findOut, "vendor/pkg/dep.js") {
		t.Fatalf("find_files base missing allowed files:\n%s", findOut)
	}
	for _, bad := range forbidden {
		if strings.Contains(findOut, bad) {
			t.Errorf("find_files base leaked %q:\n%s", bad, findOut)
		}
	}

	// Dependency glob with base=true strictly searches base commit, never local/head disk.
	depGrep := callTool(t, env, "grep", `{"pattern":"needle","glob":"vendor/**/*.js","base":true}`)
	if !strings.Contains(depGrep, "vendor/pkg/dep.js:1:needle base dep") || strings.Contains(depGrep, "local disk") || strings.Contains(depGrep, "head worktree") || strings.Contains(depGrep, ".env-alias") {
		t.Fatalf("dep base grep unexpected:\n%s", depGrep)
	}
	depFind := callTool(t, env, "find_files", `{"glob":"vendor/**/*.js","base":true}`)
	if !strings.Contains(depFind, "vendor/pkg/dep.js") || strings.Contains(depFind, ".env-alias") {
		t.Fatalf("dep base find unexpected:\n%s", depFind)
	}

	// Adversarial / denied globs must be rejected with policy error on both native and PTC.
	// Also verify empty glob on find_files(base=true) is rejected while grep(base=true) without glob searches all files.
	for _, tool := range All(env) {
		if tool.Name() == "find_files" {
			if out, err := tool.Call(t.Context(), json.RawMessage(`{"glob":"","base":true}`)); err == nil || out != "" {
				t.Errorf("native find_files accepted empty base glob: out=%q err=%v", out, err)
			}
		}
	}
	emptyHost := agent.RunConfig{Tools: All(env)}.PTCHost()
	if data, err := emptyHost.Call(t.Context(), "find_files", json.RawMessage(`{"glob":"","base":true}`)); err == nil || data != nil {
		t.Errorf("PTC find_files accepted empty base glob: data=%s err=%v", data, err)
	}
	badGlobs := []string{
		"../outside/*",
		"sub/../../outside/*",
		"/etc/passwd",
		`C:\Windows\*`,
		":(exclude)*.go",
		"./:(exclude)*.go",
		".",
		"./",
		"./.",
		"vendor/.env-alias/**/*.js",
		".env",
		".git/**",
		"PRIVATE.go",
		"a\x00b",
		"a\nb",
	}
	set := All(env)
	host := agent.RunConfig{Tools: set}.PTCHost()
	for _, glob := range badGlobs {
		for _, tc := range []struct {
			name string
			args any
		}{
			{"find_files", map[string]any{"glob": glob, "base": true}},
			{"grep", map[string]any{"pattern": "needle", "glob": glob, "base": true}},
		} {
			raw, _ := json.Marshal(tc.args)
			for _, tool := range set {
				if tool.Name() != tc.name {
					continue
				}
				if out, err := tool.Call(t.Context(), raw); err == nil || out != "" {
					t.Errorf("native %s accepted bad glob %q: out=%q err=%v", tc.name, glob, out, err)
				}
			}
			if data, err := host.Call(t.Context(), tc.name, raw); err == nil || data != nil {
				t.Errorf("PTC %s accepted bad glob %q: data=%s err=%v", tc.name, glob, data, err)
			}
		}
	}
}

func TestBaseSearchDeterministicAcrossLayerFSAndGit(t *testing.T) {
	dir := initRepo(t)
	gitRun(t, dir, "config", "core.autocrlf", "false")
	const oldA = "package p\nfunc OldNeedle() {}\n// needle\n"
	writeFile(t, dir, "a.go", oldA)
	writeFile(t, dir, "z.go", "package p\n")
	writeFile(t, dir, "private.go", "needle secret\n")
	writeFile(t, dir, ".env", "needle hidden\n")
	writeFile(t, dir, "asset.bin", "\x00needle\n")
	gitRun(t, dir, "add", "-f", ".")
	writeFile(t, dir, "tmp_link_target", "../outside/needle.go")
	linkBlob := strings.TrimSpace(gitRun(t, dir, "hash-object", "-w", "tmp_link_target"))
	_ = os.Remove(filepath.Join(dir, "tmp_link_target"))
	gitRun(t, dir, "update-index", "--add", "--cacheinfo", "120000,"+linkBlob+",link_escape.go")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	writeFile(t, dir, "a.go", "package p\nfunc HeadOnly() {}\n")
	gitRun(t, dir, "rm", "z.go")
	gitRun(t, dir, "commit", "-am", "head")
	head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	env := Env{RepoDir: dir, Base: base, SensitivePaths: []string{"PRIVATE.go"}, OutputCap: 400}
	cases := []struct{ name, args string }{
		{"grep", `{"pattern":"needle","glob":"**/*.go","ignore_case":true,"context":1,"max_results":1,"base":true}`},
		{"grep", `{"pattern":"needle","glob":"**/*.go","ignore_case":true,"mode":"files","base":true}`},
		{"grep", `{"pattern":"needle","glob":"**/*.go","ignore_case":true,"mode":"count","base":true}`},
		{"grep", `{"pattern":"needle","base":true}`},
		{"find_files", `{"glob":"**/*","base":true}`},
	}
	want := make([]string, len(cases))
	for i, c := range cases {
		want[i] = callTool(t, env, c.name, c.args)
		if !strings.HasPrefix(want[i], "SIDE: base\nREVISION: "+base+"\n") {
			t.Fatalf("case %d missing base prefix: %q", i, want[i])
		}
	}

	stub := layerStub(func(a []string) (string, error) {
		if a[3] != "base" {
			return "", fmt.Errorf("expected base branch, got %q", a)
		}
		switch a[1] {
		case "glob":
			if slices.Contains(a, "--cursor") {
				return `{"items":[{"path":"/a.go","type":"file"},{"path":"/asset.bin","type":"file"},{"path":"/.env","type":"file"}]}`, nil
			}
			return `{"items":[{"path":"/z.go","type":"file"},{"path":"/private.go","type":"file"},{"path":"/escape/../a.go","type":"file"},{"path":"/link","type":"symlink"}],"next_cursor":"more"}`, nil
		case "grep":
			if !slices.Contains(a, "--include") {
				return `{"items":[],"skipped_binary":1}`, nil
			}
			if slices.Contains(a, "--count") {
				return `{"items":[{"path":"/a.go","count":2},{"path":"/link_escape.go","type":"symlink","count":1}]}`, nil
			}
			if slices.Contains(a, "--files-only") {
				return `{"items":[{"path":"/a.go"},{"path":"/link_escape.go","type":"symlink"}]}`, nil
			}
			return `{"items":[{"path":"/a.go","line":3,"text":"// needle"},{"path":"/a.go","line":2,"text":"func OldNeedle() {}","context":true},{"path":"/private.go","line":1,"text":"secret"},{"path":"/link_escape.go","type":"symlink","line":1,"text":"../outside/needle.go"},{"path":"/a.go","line":1,"text":"package p","context":true},{"path":"/a.go","line":2,"text":"func OldNeedle() {}"}]}`, nil
		}
		return "", fmt.Errorf("unexpected request %q", a)
	})

	for _, mode := range []string{"layerfs-strict", "auto", "layerfs"} {
		s := &layerfs.Snapshot{Backend: mode, Client: stub, Project: "s/p", Head: "head", Base: "base", GitDir: dir, HeadSHA: head, BaseSHA: base}
		if mode != "layerfs-strict" {
			s.Client = layerStub(func([]string) (string, error) { return "", &layerfs.Error{Code: "Busy"} })
		}
		snapEnv := env
		snapEnv.Snapshot = s
		for i, c := range cases {
			if got := callTool(t, snapEnv, c.name, c.args); got != want[i] {
				t.Errorf("%s %s %s:\ngot:  %q\nwant: %q", mode, c.name, c.args, got, want[i])
			}
		}
		if s.Err() != nil {
			t.Fatalf("%s snapshot error: %v", mode, s.Err())
		}
	}

	// Verify layerfs-strict records Busy error and does not fall back to Git.
	for _, tc := range []struct{ name, args string }{
		{"grep", `{"pattern":"needle","base":true}`},
		{"find_files", `{"glob":"**/*","base":true}`},
	} {
		busy := &layerfs.Error{Code: "Busy"}
		s := &layerfs.Snapshot{Backend: "layerfs-strict", Client: layerStub(func([]string) (string, error) { return "", busy }), Project: "s/p", Head: "head", Base: "base", GitDir: dir, HeadSHA: head, BaseSHA: base}
		for _, tool := range All(Env{Snapshot: s}) {
			if tool.Name() != tc.name {
				continue
			}
			if out, err := tool.Call(t.Context(), json.RawMessage(tc.args)); !errors.Is(err, busy) || !errors.Is(s.Err(), busy) || out != "" {
				t.Errorf("strict %s: out=%q err=%v snapErr=%v", tc.name, out, err, s.Err())
			}
		}
	}

	// Verify external LayerFS snapshot (GitDir == "") pins --at BaseSHA on base branch.
	ext := &layerfs.Snapshot{
		Backend: "layerfs-strict",
		Project: "s/p",
		Head:    "dev",
		Base:    "main",
		HeadSHA: "head1234",
		BaseSHA: "base1234",
		Client: layerStub(func(a []string) (string, error) {
			if a[3] != "main" {
				return "", fmt.Errorf("expected main branch: %q", a)
			}
			if idx := slices.Index(a, "--at"); idx < 0 || a[idx+1] != "base1234" {
				return "", fmt.Errorf("missing base pin: %q", a)
			}
			if a[1] == "glob" {
				return `{"items":[{"path":"/old.go","type":"file"},{"path":"/link_escape.go","type":"symlink"}]}`, nil
			}
			return `{"items":[{"path":"/old.go","line":4,"text":"func Old() {}"},{"path":"/link_escape.go","type":"symlink","line":1,"text":"func Old() {}"}]}`, nil
		}),
	}
	extEnv := Env{Snapshot: ext}
	if out := callTool(t, extEnv, "find_files", `{"glob":"*.go","base":true}`); !strings.Contains(out, "REVISION: base1234\n") || !strings.Contains(out, "old.go\n") || strings.Contains(out, "link_escape.go") {
		t.Fatalf("external find_files base: %q", out)
	}
	if out := callTool(t, extEnv, "grep", `{"pattern":"Old","base":true}`); !strings.Contains(out, "REVISION: base1234\n") || !strings.Contains(out, "old.go:4:func Old() {}") || strings.Contains(out, "link_escape.go") {
		t.Fatalf("external grep base: %q", out)
	}
}

func TestBaseSearchPTCAndOutputStore(t *testing.T) {
	dir := initRepo(t)
	gitRun(t, dir, "config", "core.autocrlf", "false")
	writeFile(t, dir, "old.go", "package p\nfunc Deleted() {}\nfunc call() { Deleted() }\n")
	writeFile(t, dir, "hidden.go", "package p\nfunc Deleted() {}\n")
	writeFile(t, dir, ".env", "Deleted=1\n")
	gitRun(t, dir, "add", "-f", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	gitRun(t, dir, "rm", "old.go")
	writeFile(t, dir, "new.go", "package p\nfunc Added() {}\n")
	gitRun(t, dir, "add", "-A")
	gitRun(t, dir, "commit", "-m", "head")

	env := Env{RepoDir: dir, Base: base, Worktree: true, SensitivePaths: []string{"hidden.go"}}
	set := All(env)
	host := agent.RunConfig{Tools: set}.PTCHost()

	runPTC := func(code string) ptc.Result {
		t.Helper()
		res, failure := ptc.Run(ptc.Request{Code: code}, func(n string, a json.RawMessage) (json.RawMessage, error) {
			return host.Call(t.Context(), n, a)
		})
		if failure != nil {
			t.Fatalf("ptc failure: %v", failure)
		}
		return res
	}

	// PTC find_files with base:true returns side, revision, version="base", and excludes denied/sensitive paths.
	res := runPTC(`emit(find_files({glob:"**/*.go",base:true}))`)
	if res.Partial || len(res.Emits) != 1 {
		t.Fatalf("ptc find_files: %+v", res)
	}
	var findPage struct {
		Side      string       `json:"side"`
		Revision  string       `json:"revision"`
		Items     []searchItem `json:"items"`
		Truncated bool         `json:"truncated"`
	}
	if err := json.Unmarshal(res.Emits[0], &findPage); err != nil {
		t.Fatal(err)
	}
	if findPage.Side != "base" || findPage.Revision != base || findPage.Truncated || len(findPage.Items) != 1 || findPage.Items[0].Path != "old.go" || findPage.Items[0].Version != "base" || findPage.Items[0].Kind != "file" {
		t.Fatalf("unexpected ptc find_files base page: %+v", findPage)
	}

	// PTC grep with base:true supports content pagination, files, count, and empty results.
	res = runPTC(`emit(grep({pattern:"Deleted",base:true,max_results:1,context:1}))`)
	if res.Partial || len(res.Emits) != 1 {
		t.Fatalf("ptc grep: %+v", res)
	}
	var grepPage struct {
		Side       string       `json:"side"`
		Revision   string       `json:"revision"`
		Items      []searchItem `json:"items"`
		Truncated  bool         `json:"truncated"`
		NextOffset int          `json:"next_offset"`
	}
	if err := json.Unmarshal(res.Emits[0], &grepPage); err != nil {
		t.Fatal(err)
	}
	if grepPage.Side != "base" || grepPage.Revision != base || !grepPage.Truncated || grepPage.NextOffset != 1 || len(grepPage.Items) != 1 {
		t.Fatalf("unexpected ptc grep page1: %+v", grepPage)
	}
	item := grepPage.Items[0]
	if item.Path != "old.go" || item.Version != "base" || item.Kind != "match" || item.Line != 2 || item.Text == nil || *item.Text != "func Deleted() {}" {
		t.Fatalf("unexpected ptc grep item: %+v", item)
	}

	res = runPTC(`emit([grep({pattern:"Deleted",base:true,mode:"files"}), grep({pattern:"Deleted",base:true,mode:"count"}), grep({pattern:"Absent",base:true})])`)
	if res.Partial || len(res.Emits) != 1 {
		t.Fatalf("ptc grep modes: %+v", res)
	}
	raw := string(res.Emits[0])
	if !strings.Contains(raw, `"side":"base"`) || !strings.Contains(raw, `"revision":"`+base+`"`) || !strings.Contains(raw, `"count":2`) || strings.Contains(raw, "hidden.go") || strings.Contains(raw, ".env") {
		t.Fatalf("ptc grep modes output: %s", raw)
	}

	// PTC head grep omits side/revision for backward compatibility.
	headRes := runPTC(`emit(grep({pattern:"Added"}))`)
	if headRes.Partial || strings.Contains(string(headRes.Emits[0]), `"side"`) || strings.Contains(string(headRes.Emits[0]), `"revision"`) {
		t.Fatalf("head ptc grep should omit side/revision: %s", headRes.Emits[0])
	}

	// Schema rejects non-boolean base parameter.
	if err := host.Validate(t.Context(), "grep", json.RawMessage(`{"pattern":"Deleted","base":"yes"}`)); err == nil {
		t.Fatal("expected schema rejection for string base on grep")
	}
	if err := host.Validate(t.Context(), "find_files", json.RawMessage(`{"glob":"*.go","base":1}`)); err == nil {
		t.Fatal("expected schema rejection for integer base on find_files")
	}

	// Budget accounting includes side/revision envelope bytes in PTC searchPageJSON.
	tightHost := agent.RunConfig{Tools: set, ToolOutputCap: 40}.PTCHost()
	if data, err := tightHost.Call(t.Context(), "find_files", json.RawMessage(`{"glob":"**/*.go","base":true}`)); !errors.Is(err, agent.ErrReadBudget) || data != nil {
		t.Fatalf("expected ErrReadBudget for tiny cap, got data=%s err=%v", data, err)
	}

	// OutputStore integration: oversized base grep saves full result with SIDE/REVISION prefix and returns read_result handle.
	var big strings.Builder
	for i := range 80 {
		fmt.Fprintf(&big, "line %02d DeletedToken %s\n", i+1, strings.Repeat("x", 60))
	}
	writeFile(t, dir, "big.go", big.String())
	gitRun(t, dir, "add", "big.go")
	gitRun(t, dir, "commit", "-m", "big-base")
	bigBase := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	gitRun(t, dir, "rm", "big.go")
	gitRun(t, dir, "commit", "-m", "remove-big")

	storeDir := t.TempDir()
	outputs := &agent.OutputStore{Dir: storeDir}
	defer outputs.Close()
	storeEnv := Env{Outputs: outputs, OutputCap: agent.ProgramOutputCap, RepoDir: dir, Base: bigBase, Worktree: true}

	var seenResult string
	step := 0
	stream := fakeStreamer(func(req llm.Request) []llm.Event {
		step++
		switch step {
		case 1:
			return []llm.Event{
				{Kind: llm.EventToolCallStart, ToolCall: &llm.ToolCallDelta{ID: "g1", Name: "grep"}},
				{Kind: llm.EventToolCallArgsDelta, ToolCall: &llm.ToolCallDelta{Args: `{"pattern":"DeletedToken","base":true}`}},
				{Kind: llm.EventToolCallEnd, ToolCall: &llm.ToolCallDelta{}},
				{Kind: llm.EventDone, StopReason: "tool_use"},
			}
		case 2:
			seenResult = req.Messages[len(req.Messages)-1].Parts[0].ToolResult.Content
			return []llm.Event{
				{Kind: llm.EventTextDelta, Text: "done"},
				{Kind: llm.EventDone, StopReason: "end_turn"},
			}
		default:
			t.Fatalf("unexpected step %d", step)
			return nil
		}
	})
	_, err := agent.Run(t.Context(), stream, agent.RunConfig{
		Model:         "fake",
		Tools:         All(storeEnv),
		ToolOutputCap: 600,
	}, []llm.Part{{Kind: llm.PartText, Text: "check"}})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(seenResult, "SIDE: base\nREVISION: "+bigBase+"\n") || !strings.Contains(seenResult, "[read_result id=") {
		t.Fatalf("expected base prefix and read_result handle:\n%s", seenResult)
	}
	idStart := strings.Index(seenResult, "[read_result id=") + len("[read_result id=")
	idEnd := strings.IndexByte(seenResult[idStart:], ' ') + idStart
	savedPage, err := outputs.Call(t.Context(), json.RawMessage(fmt.Sprintf(`{"id":%q,"offset":0}`, seenResult[idStart:idEnd])))
	if err != nil || !strings.Contains(savedPage, "SIDE: base\\nREVISION: "+bigBase) {
		t.Fatalf("saved output page missing base header: %q err=%v", savedPage, err)
	}
}

func TestBaseGrepNULParsingBlocksColonMisattribution(t *testing.T) {
	// Verify NUL-delimited parsing never misattributes a denied .key/.pem match to a crafted non-denied path prefix.
	rev := "deadbeef"
	b := worktreeBackend{Env: Env{Base: rev}.withSensitivePaths(), rev: rev}
	rawContent := strings.Join([]string{
		rev + ":certs/server.key\x001\x001\x001:safe.txt:1:needle_secret",
		rev + ":certs/server.pem\x002\x00context_secret",
		rev + ":ok.go\x005\x003\x00needle_ok",
		rev + ":ok.go\x006\x00after_ok",
		"Binary file " + rev + ":certs/bin.key matches",
	}, "\n") + "\n"
	matches := parseBaseGrepOutput(b, rawContent, GrepRequest{Mode: "content", Context: 1})
	if len(matches) != 2 || matches[0].Path != "ok.go" || !matches[0].IsHit || matches[0].Line != 5 || matches[0].Column != 3 || matches[1].Path != "ok.go" || matches[1].IsHit || matches[1].Line != 6 {
		t.Fatalf("unexpected parsed base content matches: %+v", matches)
	}

	// End-to-end git repo test: denied .key file containing ":1:safe.txt:1:needle" must never leak.
	dir := initRepo(t)
	gitRun(t, dir, "config", "core.autocrlf", "false")
	writeFile(t, dir, "certs/server.key", "before\n:1:safe.txt:1:needle_secret\nafter\n")
	writeFile(t, dir, "safe.txt", "unrelated\n")
	gitRun(t, dir, "add", "-f", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	env := Env{RepoDir: dir, Base: base, Worktree: true}
	for _, args := range []string{
		`{"pattern":"needle_secret","base":true}`,
		`{"pattern":"needle_secret","context":1,"base":true}`,
		`{"pattern":"needle_secret","mode":"files","base":true}`,
		`{"pattern":"needle_secret","mode":"count","base":true}`,
	} {
		out := callTool(t, env, "grep", args)
		if strings.Contains(out, "server.key") || strings.Contains(out, "safe.txt") || strings.Contains(out, "needle_secret") {
			t.Fatalf("denied key content leaked for %s:\n%s", args, out)
		}
	}
}

func TestBaseGrepLongPathListUsesFullTreeFallback(t *testing.T) {
	// Fewer than maxBaseTreePathArgs paths can still exceed Windows CreateProcessW command-line limits if paths are long.
	longPaths := make([]string, 100)
	for i := range longPaths {
		longPaths[i] = fmt.Sprintf("deep/%s/%s/file_%03d.go", strings.Repeat("a", 60), strings.Repeat("b", 60), i)
	}
	if !useFullBaseTree(longPaths) {
		t.Fatal("expected useFullBaseTree=true for 100 long paths exceeding byte threshold")
	}
	if useFullBaseTree([]string{"a.go", "b.go"}) {
		t.Fatal("expected useFullBaseTree=false for small path list")
	}

	// End-to-end verification in a real git repo with >12 KB total matched path bytes.
	dir := initRepo(t)
	gitRun(t, dir, "config", "core.autocrlf", "false")
	for _, p := range longPaths {
		writeFile(t, dir, p, "package p\n// long_path_needle\n")
	}
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	env := Env{RepoDir: dir, Base: base, Worktree: true}
	out := callTool(t, env, "grep", `{"pattern":"long_path_needle","mode":"files","base":true}`)
	if !strings.HasPrefix(out, "SIDE: base\nREVISION: "+base+"\n") || !strings.Contains(out, "Found 100 files (showing 100, offset 0)\n") {
		t.Fatalf("long path base grep failed:\n%s", out)
	}
}

type fakeStreamer func(llm.Request) []llm.Event

func (f fakeStreamer) Stream(_ context.Context, req llm.Request) iter.Seq2[llm.Event, error] {
	return func(yield func(llm.Event, error) bool) {
		for _, ev := range f(req) {
			if !yield(ev, nil) {
				return
			}
		}
	}
}
