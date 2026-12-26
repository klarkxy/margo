package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/layerfs"
)

func isolateDepCacheEnv(t *testing.T) {
	t.Helper()
	t.Setenv("GOMODCACHE", "")
	t.Setenv("GOPATH", "")
	t.Setenv("GOENV", "off")
	t.Setenv("CARGO_HOME", filepath.Join(t.TempDir(), "empty-cargo"))
}

func TestGoModParserAndEscaping(t *testing.T) {
	raw := `// leading comment
module example.com/app

go 1.24

require (
	github.com/BurntSushi/toml v1.4.0
	github.com/Old/Mod v1.0.0 // indirect
	github.com/Forked/Pkg v2.0.0
	github.com/Local/Dep v0.1.0
	github.com/Escape/Dep v0.1.0
	"github.com/Quoted/Mod" "v0.3.0-RC1"
)

require golang.org/x/net v0.59.0

replace github.com/Old/Mod v1.0.0 => github.com/New/Mod v1.0.5
replace (
	github.com/Forked/Pkg => github.com/Custom/Fork v2.1.0
	github.com/Local/Dep => ./third_party/dep
	github.com/Escape/Dep => ../../outside
)
`
	gm := parseGoMod("", raw)

	res, ok, err := gm.matchPath("github.com/BurntSushi/toml/decode.go")
	if err != nil || !ok || res.cacheMod != "github.com/BurntSushi/toml" || res.cacheVer != "v1.4.0" || res.subPath != "decode.go" {
		t.Fatalf("BurntSushi/toml = (%+v, %v, %v)", res, ok, err)
	}

	res, ok, err = gm.matchPath("github.com/Old/Mod/pkg/a.go")
	if err != nil || !ok || res.cacheMod != "github.com/New/Mod" || res.cacheVer != "v1.0.5" || res.subPath != "pkg/a.go" {
		t.Fatalf("versioned replace = (%+v, %v, %v)", res, ok, err)
	}

	res, ok, err = gm.matchPath("github.com/Forked/Pkg/x.go")
	if err != nil || !ok || res.cacheMod != "github.com/Custom/Fork" || res.cacheVer != "v2.1.0" {
		t.Fatalf("unversioned replace = (%+v, %v, %v)", res, ok, err)
	}

	res, ok, err = gm.matchPath("github.com/Local/Dep/lib.go")
	if err != nil || !ok || res.localDir != "third_party/dep" || res.subPath != "lib.go" {
		t.Fatalf("local replace = (%+v, %v, %v)", res, ok, err)
	}

	if _, _, err := gm.matchPath("github.com/Escape/Dep/secret.go"); err == nil || !isPolicyError(err) {
		t.Fatalf("expected policy error for escaping local replace, got %v", err)
	}

	res, ok, err = gm.matchPath("github.com/Quoted/Mod/q.go")
	if err != nil || !ok || res.cacheMod != "github.com/Quoted/Mod" || res.cacheVer != "v0.3.0-RC1" {
		t.Fatalf("quoted require = (%+v, %v, %v)", res, ok, err)
	}

	escMod, err := escapeGoModPath("github.com/BurntSushi/toml")
	if err != nil || escMod != "github.com/!burnt!sushi/toml" {
		t.Fatalf("escapeGoModPath = %q, %v", escMod, err)
	}
	escVer, err := escapeGoModVersion("v0.3.0-RC1")
	if err != nil || escVer != "v0.3.0-!r!c1" {
		t.Fatalf("escapeGoModVersion = %q, %v", escVer, err)
	}
	if _, err := escapeGoModPath("github.com/../evil"); err == nil {
		t.Fatal("expected invalid module path error")
	}
	if _, err := escapeGoModVersion("v1.0.0/../evil"); err == nil {
		t.Fatal("expected invalid module version error")
	}
}

func TestGoModCacheLookupToolsAndSnapshotFidelity(t *testing.T) {
	isolateDepCacheEnv(t)
	modCache := t.TempDir()
	t.Setenv("GOMODCACHE", modCache)

	// Populate fake GOMODCACHE with uppercase escaped module path and two versions.
	writeFile(t, modCache, "github.com/!burnt!sushi/toml@v1.4.0/decode.go", "package toml\nfunc DecodeV140() string { return \"v1.4.0\" }\n")
	writeFile(t, modCache, "github.com/!burnt!sushi/toml@v1.4.0/internal/tag.go", "package internal\nconst Tag = \"v1.4.0-tag\"\n")
	writeFile(t, modCache, "github.com/!burnt!sushi/toml@v1.3.0/decode.go", "package toml\nfunc DecodeV130() string { return \"v1.3.0\" }\n")
	writeFile(t, modCache, "github.com/!custom/fork@v2.0.1/fork.go", "package fork\nfunc Forked() {}\n")

	dir := initRepo(t)
	writeFile(t, dir, "go.mod", `module example.com/app

go 1.24

require (
	github.com/BurntSushi/toml v1.3.0
)
`)
	writeFile(t, dir, "main.go", "package main\nfunc main() {}\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	// PR head upgrades BurntSushi/toml to v1.4.0, adds replace and local replace, and a missing dep.
	writeFile(t, dir, "go.mod", `module example.com/app

go 1.24

require (
	github.com/BurntSushi/toml v1.4.0
	github.com/Orig/Pkg v1.0.0
	github.com/Local/Mod v0.0.0
	github.com/NotCached/Pkg v0.9.0
)

replace github.com/Orig/Pkg v1.0.0 => github.com/Custom/fork v2.0.1
replace github.com/Local/Mod => ./third_party/localmod
`)
	writeFile(t, dir, "third_party/localmod/local.go", "package localmod\nfunc FromHeadReplace() {}\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "head")
	head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	// Mutate live disk go.mod back to v1.3.0 to prove snapshot mode reads PR head, NOT live disk.
	writeFile(t, dir, "go.mod", "module example.com/app\n\nrequire github.com/BurntSushi/toml v1.3.0\n")
	writeFile(t, dir, "third_party/localmod/local.go", "package localmod\nfunc StaleLiveDisk() {}\n")

	env := Env{
		RepoDir: dir,
		MainDir: dir,
		Base:    base,
		FS:      NewGitTreeBackend(dir, base, head, nil),
	}.WithReadCache()

	// 1. read_file via explicit gomod/ path reads exact PR head version (v1.4.0, not live v1.3.0).
	out := callTool(t, env, "read_file", `{"path":"gomod/github.com/BurntSushi/toml/decode.go"}`)
	if !strings.Contains(out, "[system cache: github.com/BurntSushi/toml@v1.4.0]") || !strings.Contains(out, "DecodeV140") || strings.Contains(out, "DecodeV130") {
		t.Fatalf("gomod read_file unexpected: %q", out)
	}

	// 2. read_file via vendor/ fallback also serves GOMODCACHE when repo has no vendor/.
	vendorOut := callTool(t, env, "read_file", `{"path":"vendor/github.com/BurntSushi/toml/decode.go"}`)
	if !strings.Contains(vendorOut, "[system cache: github.com/BurntSushi/toml@v1.4.0]") || !strings.Contains(vendorOut, "DecodeV140") {
		t.Fatalf("vendor fallback read_file unexpected: %q", vendorOut)
	}

	// 3. find_files and grep work on both gomod/ and vendor/ fallback.
	found := callTool(t, env, "find_files", `{"glob":"gomod/github.com/BurntSushi/toml/**/*.go"}`)
	if !strings.Contains(found, "[system cache: github.com/BurntSushi/toml@v1.4.0]") ||
		!strings.Contains(found, "gomod/github.com/BurntSushi/toml/decode.go") ||
		!strings.Contains(found, "gomod/github.com/BurntSushi/toml/internal/tag.go") {
		t.Fatalf("gomod find_files unexpected: %q", found)
	}
	vendorFound := callTool(t, env, "find_files", `{"glob":"vendor/github.com/BurntSushi/toml/**/*.go"}`)
	if !strings.Contains(vendorFound, "[system cache: github.com/BurntSushi/toml@v1.4.0]") ||
		!strings.Contains(vendorFound, "vendor/github.com/BurntSushi/toml/decode.go") {
		t.Fatalf("vendor fallback find_files unexpected: %q", vendorFound)
	}
	grepped := callTool(t, env, "grep", `{"pattern":"v1\\.4\\.0","glob":"gomod/github.com/BurntSushi/toml/**/*.go"}`)
	if !strings.Contains(grepped, "[system cache: github.com/BurntSushi/toml@v1.4.0]") ||
		!strings.Contains(grepped, "gomod/github.com/BurntSushi/toml/decode.go:2:") ||
		!strings.Contains(grepped, "gomod/github.com/BurntSushi/toml/internal/tag.go:2:") {
		t.Fatalf("gomod grep unexpected: %q", grepped)
	}
	vendorGrepped := callTool(t, env, "grep", `{"pattern":"DecodeV140","glob":"vendor/github.com/BurntSushi/toml/**/*.go"}`)
	if !strings.Contains(vendorGrepped, "[system cache: github.com/BurntSushi/toml@v1.4.0]") ||
		!strings.Contains(vendorGrepped, "vendor/github.com/BurntSushi/toml/decode.go:2:") {
		t.Fatalf("vendor fallback grep unexpected: %q", vendorGrepped)
	}

	// 4. Versioned replace resolves to replacement module in GOMODCACHE.
	repOut := callTool(t, env, "read_file", `{"path":"gomod/github.com/Orig/Pkg/fork.go"}`)
	if !strings.Contains(repOut, "[system cache: github.com/Custom/fork@v2.0.1]") || !strings.Contains(repOut, "func Forked()") {
		t.Fatalf("replace read_file unexpected: %q", repOut)
	}

	// 5. Local replace reads PR head snapshot, NOT live disk mutation.
	localRepOut := callTool(t, env, "read_file", `{"path":"gomod/github.com/Local/Mod/local.go"}`)
	if !strings.Contains(localRepOut, "FromHeadReplace") || strings.Contains(localRepOut, "StaleLiveDisk") {
		t.Fatalf("local replace leaked live disk: %q", localRepOut)
	}
	localRepGrep := callTool(t, env, "grep", `{"pattern":"FromHeadReplace","glob":"gomod/github.com/Local/Mod/**/*.go"}`)
	if !strings.Contains(localRepGrep, "gomod/github.com/Local/Mod/local.go:2:") {
		t.Fatalf("local replace grep unexpected: %q", localRepGrep)
	}

	// 6. read_files batch and file_stats work on system cache paths.
	batchOut := callTool(t, env, "read_files", `{"files":[{"path":"gomod/github.com/BurntSushi/toml/decode.go"},{"path":"gomod/github.com/Orig/Pkg/fork.go"}]}`)
	if !strings.Contains(batchOut, "DecodeV140") || !strings.Contains(batchOut, "Forked") {
		t.Fatalf("batch read_files unexpected: %q", batchOut)
	}
	statsOut := callTool(t, env, "file_stats", `{"path":"gomod/github.com/BurntSushi/toml/decode.go"}`)
	if !strings.Contains(statsOut, "2 lines") || !strings.Contains(statsOut, "[system cache: github.com/BurntSushi/toml@v1.4.0]") {
		t.Fatalf("file_stats unexpected: %q", statsOut)
	}

	// 7. Missing package in GOMODCACHE returns a clean message without host cache path.
	if _, err := All(env)[0].Call(t.Context(), json.RawMessage(`{"path":"gomod/github.com/NotCached/Pkg/a.go"}`)); err == nil || !strings.Contains(err.Error(), "not present in local Go module cache") || strings.Contains(err.Error(), modCache) {
		t.Fatalf("expected clean cache-miss error, got %v", err)
	}
	missFind := callTool(t, env, "find_files", `{"glob":"gomod/github.com/NotCached/Pkg/**/*.go"}`)
	if !strings.Contains(missFind, "[system cache: github.com/NotCached/Pkg@v0.9.0 not present in local Go module cache]") {
		t.Fatalf("expected clean cache-miss find_files note, got %q", missFind)
	}

	// 8. Undeclared module is rejected (never reads arbitrary unpinned cached modules).
	writeFile(t, modCache, "github.com/secret/unpinned@v1.0.0/secret.go", "package secret\n")
	if _, err := All(env)[0].Call(t.Context(), json.RawMessage(`{"path":"gomod/github.com/secret/unpinned@v1.0.0/secret.go"}`)); err == nil || !strings.Contains(err.Error(), "not declared in go.mod") {
		t.Fatalf("expected undeclared module error, got %v", err)
	}

	// 9. blame rejects system cache files and ReadHeadContent treats them as non-head.
	if _, err := env.blame(t.Context(), json.RawMessage(`{"path":"gomod/github.com/BurntSushi/toml/decode.go","start_line":1,"end_line":2}`)); err == nil || !strings.Contains(err.Error(), "missing from the reviewed head") {
		t.Fatalf("expected blame rejection, got %v", err)
	}
	if _, err := env.ReadHeadContent(t.Context(), "gomod/github.com/BurntSushi/toml/decode.go"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ReadHeadContent os.ErrNotExist for system cache, got %v", err)
	}
}

func TestGoModCacheFallbackToGOPATHAndGoEnv(t *testing.T) {
	isolateDepCacheEnv(t)
	gopath := t.TempDir()
	writeFile(t, gopath, "pkg/mod/example.com/lib@v1.2.3/lib.go", "package lib\nconst FromGOPATH = true\n")
	repo := t.TempDir()
	writeFile(t, repo, "go.mod", "module example.com/app\n\nrequire example.com/lib v1.2.3\n")

	t.Setenv("GOPATH", gopath)
	env := Env{RepoDir: repo, MainDir: repo, Worktree: true}
	out := callTool(t, env, "read_file", `{"path":"gomod/example.com/lib/lib.go"}`)
	if !strings.Contains(out, "FromGOPATH") || !strings.Contains(out, "[system cache: example.com/lib@v1.2.3]") {
		t.Fatalf("GOPATH fallback failed: %q", out)
	}

	// Test GOENV GOMODCACHE takes precedence over GOPATH/pkg/mod (matching Go's precedence).
	goEnvCache := t.TempDir()
	writeFile(t, goEnvCache, "example.com/lib@v1.2.3/lib.go", "package lib\nconst FromGoEnv = true\n")
	goEnvFile := filepath.Join(t.TempDir(), "go-env")
	if err := os.WriteFile(goEnvFile, []byte("GOMODCACHE="+goEnvCache+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOENV", goEnvFile)
	// GOPATH is still set here; GOENV's GOMODCACHE must win over GOPATH/pkg/mod.
	env2 := Env{RepoDir: repo, MainDir: repo, Worktree: true}
	out2 := callTool(t, env2, "read_file", `{"path":"gomod/example.com/lib/lib.go"}`)
	if !strings.Contains(out2, "FromGoEnv") {
		t.Fatalf("GOENV GOMODCACHE should take precedence over GOPATH: %q", out2)
	}

	// Process GOMODCACHE env var still overrides GOENV GOMODCACHE.
	procCache := t.TempDir()
	writeFile(t, procCache, "example.com/lib@v1.2.3/lib.go", "package lib\nconst FromProcEnv = true\n")
	t.Setenv("GOMODCACHE", procCache)
	env3 := Env{RepoDir: repo, MainDir: repo, Worktree: true}
	out3 := callTool(t, env3, "read_file", `{"path":"gomod/example.com/lib/lib.go"}`)
	if !strings.Contains(out3, "FromProcEnv") {
		t.Fatalf("process GOMODCACHE should override GOENV: %q", out3)
	}
}

func TestCargoRegistryCacheLookupAndLockParsing(t *testing.T) {
	isolateDepCacheEnv(t)
	cargoHome := t.TempDir()
	t.Setenv("CARGO_HOME", cargoHome)
	regDir := filepath.Join(cargoHome, "registry", "src", "index.crates.io-6f17d22bba15001f")
	writeFile(t, regDir, "serde-1.0.210/src/lib.rs", "pub fn serialize_210() {}\n")
	writeFile(t, regDir, "serde-1.0.200/src/lib.rs", "pub fn serialize_200() {}\n")
	writeFile(t, regDir, "tokio-util-0.7.12/src/codec.rs", "pub struct Framed;\n")
	writeFile(t, regDir, "syn-1.0.109/src/lib.rs", "pub const SYN_VER: &str = \"1.0.109\";\n")
	writeFile(t, regDir, "syn-2.0.77/src/lib.rs", "pub const SYN_VER: &str = \"2.0.77\";\n")
	writeFile(t, regDir, "ambig-1.0.0/src/lib.rs", "pub const A: u32 = 1;\n")
	writeFile(t, regDir, "ambig-2.0.0/src/lib.rs", "pub const A: u32 = 2;\n")

	dir := initRepo(t)
	writeFile(t, dir, "Cargo.lock", `version = 3

[[package]]
name = "my-app"
version = "0.1.0"
dependencies = [
 "serde",
]

[[package]]
name = "serde"
version = "1.0.200"
source = "registry+https://github.com/rust-lang/crates.io-index"
`)
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	writeFile(t, dir, "Cargo.lock", `# generated by Cargo
version = 3

[[package]]
name = "my-app"
version = "0.1.0"
dependencies = [
 "serde",
 "syn 2.0.77",
 "tokio-util",
]

[[package]]
name = "serde"
version = "1.0.210"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "tokio-util"
version = "0.7.12"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "syn"
version = "1.0.109"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "syn"
version = "2.0.77"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "ambig"
version = "1.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "ambig"
version = "2.0.0"
source = "registry+https://github.com/rust-lang/crates.io-index"

[[package]]
name = "uncached"
version = "0.5.0"
source = "registry+https://github.com/rust-lang/crates.io-index"
`)
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "head")
	head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	// Mutate live disk Cargo.lock back to serde 1.0.200 to verify snapshot mode uses PR head.
	writeFile(t, dir, "Cargo.lock", "[[package]]\nname = \"serde\"\nversion = \"1.0.200\"\nsource = \"registry+https://github.com/rust-lang/crates.io-index\"\n")

	env := Env{
		RepoDir: dir,
		MainDir: dir,
		Base:    base,
		FS:      NewGitTreeBackend(dir, base, head, nil),
	}.WithReadCache()

	// 1. Exact version from PR head Cargo.lock (1.0.210, not live disk 1.0.200).
	out := callTool(t, env, "read_file", `{"path":"cargo/serde/src/lib.rs"}`)
	if !strings.Contains(out, "[system cache: serde@1.0.210]") || !strings.Contains(out, "serialize_210") {
		t.Fatalf("cargo read_file unexpected: %q", out)
	}

	// 2. Underscore/hyphen normalization (tokio_util -> tokio-util).
	utilOut := callTool(t, env, "read_file", `{"path":"cargo/tokio_util/src/codec.rs"}`)
	if !strings.Contains(utilOut, "[system cache: tokio-util@0.7.12]") || !strings.Contains(utilOut, "pub struct Framed") {
		t.Fatalf("cargo hyphen/underscore normalization failed: %q", utilOut)
	}

	// 3. Multi-version crate disambiguated via workspace direct dep (syn 2.0.77),
	//    and explicit @version selects syn@1.0.109.
	synDefault := callTool(t, env, "read_file", `{"path":"cargo/syn/src/lib.rs"}`)
	if !strings.Contains(synDefault, "[system cache: syn@2.0.77]") || !strings.Contains(synDefault, `"2.0.77"`) {
		t.Fatalf("cargo workspace disambiguation failed: %q", synDefault)
	}
	synExplicit := callTool(t, env, "read_file", `{"path":"cargo/syn@1.0.109/src/lib.rs"}`)
	if !strings.Contains(synExplicit, "[system cache: syn@1.0.109]") || !strings.Contains(synExplicit, `"1.0.109"`) {
		t.Fatalf("cargo explicit @version failed: %q", synExplicit)
	}

	// 4. Ambiguous transitive crate without @version returns clear hint listing pinned versions.
	if _, err := All(env)[0].Call(t.Context(), json.RawMessage(`{"path":"cargo/ambig/src/lib.rs"}`)); err == nil || !strings.Contains(err.Error(), "1.0.0, 2.0.0") {
		t.Fatalf("expected ambiguity error listing versions, got %v", err)
	}

	// 5. find_files & grep on cargo/.
	found := callTool(t, env, "find_files", `{"glob":"cargo/serde/**/*.rs"}`)
	if !strings.Contains(found, "[system cache: serde@1.0.210]") || !strings.Contains(found, "cargo/serde/src/lib.rs") {
		t.Fatalf("cargo find_files unexpected: %q", found)
	}
	grepped := callTool(t, env, "grep", `{"pattern":"serialize_210","glob":"cargo/serde/**/*.rs"}`)
	if !strings.Contains(grepped, "[system cache: serde@1.0.210]") || !strings.Contains(grepped, "cargo/serde/src/lib.rs:1:") {
		t.Fatalf("cargo grep unexpected: %q", grepped)
	}

	// 6. Cache miss & unpinned version rejected cleanly.
	if _, err := All(env)[0].Call(t.Context(), json.RawMessage(`{"path":"cargo/uncached/src/lib.rs"}`)); err == nil || !strings.Contains(err.Error(), "not present in local Cargo registry cache") {
		t.Fatalf("expected cargo cache miss error, got %v", err)
	}
	if _, err := All(env)[0].Call(t.Context(), json.RawMessage(`{"path":"cargo/serde@1.0.200/src/lib.rs"}`)); err == nil || !strings.Contains(err.Error(), "not pinned in Cargo.lock") {
		t.Fatalf("expected unpinned version error, got %v", err)
	}
}

func TestJSNodeModulesVersionMatchMismatchAndPnpm(t *testing.T) {
	isolateDepCacheEnv(t)

	t.Run("package-lock mismatch in git-tree snapshot mode", func(t *testing.T) {
		dir := initRepo(t)
		writeFile(t, dir, "package.json", `{"dependencies":{"dsh":"^0.2.2","exact-ok":"1.0.0"}}`)
		writeFile(t, dir, "package-lock.json", `{
  "lockfileVersion": 3,
  "packages": {
    "node_modules/dsh": {"version": "0.2.2"},
    "node_modules/exact-ok": {"version": "1.0.0"}
  }
}`)
		gitRun(t, dir, "add", ".")
		gitRun(t, dir, "commit", "-m", "base")
		base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

		// PR head upgrades dsh from 0.2.2 to 0.2.3.
		writeFile(t, dir, "package.json", `{"dependencies":{"dsh":"^0.2.3","exact-ok":"1.0.0"}}`)
		writeFile(t, dir, "package-lock.json", `{
  "lockfileVersion": 3,
  "packages": {
    "node_modules/dsh": {"version": "0.2.3"},
    "node_modules/exact-ok": {"version": "1.0.0"}
  }
}`)
		gitRun(t, dir, "add", ".")
		gitRun(t, dir, "commit", "-m", "upgrade dsh")
		head := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

		// Developer machine's MainDir still has stale 0.2.2 installed in node_modules/.
		mainDir := t.TempDir()
		writeFile(t, mainDir, "node_modules/dsh/package.json", `{"name":"dsh","version":"0.2.2"}`)
		writeFile(t, mainDir, "node_modules/dsh/index.d.ts", "export function oldApi(): void;\n")
		writeFile(t, mainDir, "node_modules/exact-ok/package.json", `{"name":"exact-ok","version":"1.0.0"}`)
		writeFile(t, mainDir, "node_modules/exact-ok/index.d.ts", "export const ok = true;\n")

		env := Env{
			RepoDir: dir,
			MainDir: mainDir,
			Base:    base,
			FS:      NewGitTreeBackend(dir, base, head, nil),
		}.WithReadCache()

		// Mismatched package is annotated across read_file, read_files, file_stats, find_files, grep.
		wantTag := "[dependency version mismatch: installed 0.2.2 != head 0.2.3]"
		if out := callTool(t, env, "read_file", `{"path":"node_modules/dsh/index.d.ts"}`); !strings.Contains(out, wantTag) || !strings.Contains(out, "oldApi") {
			t.Fatalf("read_file missing mismatch annotation: %q", out)
		}
		if out := callTool(t, env, "read_files", `{"files":[{"path":"node_modules/dsh/index.d.ts"}]}`); !strings.Contains(out, wantTag) {
			t.Fatalf("read_files missing mismatch annotation: %q", out)
		}
		if out := callTool(t, env, "file_stats", `{"path":"node_modules/dsh/index.d.ts"}`); !strings.Contains(out, wantTag) {
			t.Fatalf("file_stats missing mismatch annotation: %q", out)
		}
		if out := callTool(t, env, "find_files", `{"glob":"node_modules/dsh/**/*.d.ts"}`); !strings.Contains(out, wantTag) {
			t.Fatalf("find_files missing mismatch annotation: %q", out)
		}
		if out := callTool(t, env, "grep", `{"pattern":"oldApi","glob":"node_modules/dsh/**/*.d.ts"}`); !strings.Contains(out, wantTag) {
			t.Fatalf("grep missing mismatch annotation: %q", out)
		}
		if out := callTool(t, env, "find_files", `{"glob":"node_modules/**/*.d.ts"}`); !strings.Contains(out, wantTag) {
			t.Fatalf("broad find_files missing mismatch annotation: %q", out)
		}

		// Missing file inside stale local install also reports the version mismatch.
		if _, err := All(env)[0].Call(t.Context(), json.RawMessage(`{"path":"node_modules/dsh/new_in_023.d.ts"}`)); err == nil || !strings.Contains(err.Error(), wantTag) {
			t.Fatalf("missing file in stale install expected mismatch note, got %v", err)
		}

		// Exact match has NO mismatch annotation.
		if out := callTool(t, env, "read_file", `{"path":"node_modules/exact-ok/index.d.ts"}`); strings.Contains(out, "version mismatch") {
			t.Fatalf("matching package should not warn: %q", out)
		}
	})

	t.Run("package.json semver range check without lockfile", func(t *testing.T) {
		repo := t.TempDir()
		writeFile(t, repo, "package.json", `{
  "dependencies": {
    "caret-miss": "^0.2.3",
    "caret-ok": "^0.2.0",
    "tilde-miss": "~1.2.5",
    "wild-ok": "*",
    "ws-ok": "workspace:*"
  }
}`)
		writeFile(t, repo, "node_modules/caret-miss/package.json", `{"version":"0.2.2"}`)
		writeFile(t, repo, "node_modules/caret-miss/index.js", "module.exports = 1;\n")
		writeFile(t, repo, "node_modules/caret-ok/package.json", `{"version":"0.2.2"}`)
		writeFile(t, repo, "node_modules/caret-ok/index.js", "module.exports = 2;\n")
		writeFile(t, repo, "node_modules/tilde-miss/package.json", `{"version":"1.2.4"}`)
		writeFile(t, repo, "node_modules/tilde-miss/index.js", "module.exports = 3;\n")
		writeFile(t, repo, "node_modules/wild-ok/package.json", `{"version":"9.9.9"}`)
		writeFile(t, repo, "node_modules/wild-ok/index.js", "module.exports = 4;\n")
		writeFile(t, repo, "node_modules/ws-ok/package.json", `{"version":"0.0.1"}`)
		writeFile(t, repo, "node_modules/ws-ok/index.js", "module.exports = 5;\n")

		env := Env{RepoDir: repo, MainDir: repo, Worktree: true}.WithReadCache()
		if out := callTool(t, env, "read_file", `{"path":"node_modules/caret-miss/index.js"}`); !strings.Contains(out, "[dependency version mismatch: installed 0.2.2 != head ^0.2.3]") {
			t.Fatalf("caret mismatch not flagged: %q", out)
		}
		if out := callTool(t, env, "read_file", `{"path":"node_modules/tilde-miss/index.js"}`); !strings.Contains(out, "[dependency version mismatch: installed 1.2.4 != head ~1.2.5]") {
			t.Fatalf("tilde mismatch not flagged: %q", out)
		}
		for _, okPkg := range []string{"caret-ok", "wild-ok", "ws-ok"} {
			if out := callTool(t, env, "read_file", fmt.Sprintf(`{"path":"node_modules/%s/index.js"}`, okPkg)); strings.Contains(out, "version mismatch") {
				t.Fatalf("%s false positive mismatch: %q", okPkg, out)
			}
		}
	})

	t.Run("pnpm-lock.yaml and repo-local .pnpm exact-version lookup", func(t *testing.T) {
		repo := t.TempDir()
		writeFile(t, repo, "pnpm-lock.yaml", `lockfileVersion: '9.0'

importers:
  .:
    dependencies:
      dsh:
        specifier: 0.2.3
        version: 0.2.3
      '@scope/ui':
        specifier: ^1.2.0
        version: 1.2.4(react@18.2.0)

packages:
  dsh@0.2.3:
    resolution: {integrity: sha512-aaa}
  '@scope/ui@1.2.4':
    resolution: {integrity: sha512-bbb}
  transitive-only@3.1.0:
    resolution: {integrity: sha512-ccc}
`)
		// Top-level node_modules/dsh is stale (0.2.2), while .pnpm has exact 0.2.3!
		writeFile(t, repo, "node_modules/dsh/package.json", `{"name":"dsh","version":"0.2.2"}`)
		writeFile(t, repo, "node_modules/dsh/index.js", "exports.ver = 'stale-0.2.2';\n")
		writeFile(t, repo, "node_modules/.pnpm/dsh@0.2.3/node_modules/dsh/package.json", `{"name":"dsh","version":"0.2.3"}`)
		writeFile(t, repo, "node_modules/.pnpm/dsh@0.2.3/node_modules/dsh/index.js", "exports.ver = 'exact-0.2.3';\n")

		// Scoped package absent from top-level node_modules/, present with peer suffix in .pnpm.
		writeFile(t, repo, "node_modules/.pnpm/@scope+ui@1.2.4_react@18.2.0/node_modules/@scope/ui/package.json", `{"name":"@scope/ui","version":"1.2.4"}`)
		writeFile(t, repo, "node_modules/.pnpm/@scope+ui@1.2.4_react@18.2.0/node_modules/@scope/ui/index.d.ts", "export declare function Button(): void;\n")

		// Non-hoisted transitive package absent from top-level node_modules/, present in .pnpm.
		writeFile(t, repo, "node_modules/.pnpm/transitive-only@3.1.0/node_modules/transitive-only/package.json", `{"name":"transitive-only","version":"3.1.0"}`)
		writeFile(t, repo, "node_modules/.pnpm/transitive-only@3.1.0/node_modules/transitive-only/lib.js", "exports.t = 310;\n")

		env := Env{RepoDir: repo, MainDir: repo, Worktree: true}.WithReadCache()

		// 1. Stale top-level dsh upgrades transparently to exact .pnpm 0.2.3!
		out := callTool(t, env, "read_file", `{"path":"node_modules/dsh/index.js"}`)
		if !strings.Contains(out, "exact-0.2.3") || !strings.Contains(out, "[system cache: dsh@0.2.3]") || strings.Contains(out, "stale-0.2.2") {
			t.Fatalf("expected .pnpm upgrade for stale dsh, got %q", out)
		}
		grepDsh := callTool(t, env, "grep", `{"pattern":"exact-0\\.2\\.3","glob":"node_modules/dsh/**/*.js"}`)
		if !strings.Contains(grepDsh, "[system cache: dsh@0.2.3]") || !strings.Contains(grepDsh, "node_modules/dsh/index.js:1:") {
			t.Fatalf("expected .pnpm grep upgrade for stale dsh, got %q", grepDsh)
		}

		// 2. Non-hoisted scoped package with peer suffix resolved via .pnpm.
		scopedOut := callTool(t, env, "read_file", `{"path":"node_modules/@scope/ui/index.d.ts"}`)
		if !strings.Contains(scopedOut, "Button") || !strings.Contains(scopedOut, "[system cache: @scope/ui@1.2.4]") {
			t.Fatalf("scoped .pnpm read failed: %q", scopedOut)
		}
		scopedFind := callTool(t, env, "find_files", `{"glob":"node_modules/@scope/ui/**/*.d.ts"}`)
		if !strings.Contains(scopedFind, "node_modules/@scope/ui/index.d.ts") || !strings.Contains(scopedFind, "[system cache: @scope/ui@1.2.4]") {
			t.Fatalf("scoped .pnpm find_files failed: %q", scopedFind)
		}

		// 3. Non-hoisted transitive package resolved via .pnpm.
		transOut := callTool(t, env, "read_file", `{"path":"node_modules/transitive-only/lib.js"}`)
		if !strings.Contains(transOut, "exports.t = 310") || !strings.Contains(transOut, "[system cache: transitive-only@3.1.0]") {
			t.Fatalf("transitive .pnpm read failed: %q", transOut)
		}
	})
}

func TestDepCacheSecurityContainmentAndDeniedPaths(t *testing.T) {
	isolateDepCacheEnv(t)
	baseTmp := t.TempDir()
	outsideDir := filepath.Join(baseTmp, "outside-dir")
	writeFile(t, outsideDir, "secret.txt", "HOST_SECRET_TOKEN\n")
	outsideSecret := filepath.Join(outsideDir, "secret.txt")

	modCache := filepath.Join(baseTmp, "gomodcache")
	t.Setenv("GOMODCACHE", modCache)
	pkgDir := filepath.Join(modCache, "example.com", "good@v1.0.0")
	otherPkgDir := filepath.Join(modCache, "example.com", "other@v1.0.0")
	writeFile(t, pkgDir, "ok.go", "package good\nconst Ok = \"needle\"\n")
	writeFile(t, pkgDir, ".env", "SECRET=needle\n")
	writeFile(t, pkgDir, "certs/private.key", "KEY=needle\n")
	writeFile(t, pkgDir, "custom_secret.go", "package good\nconst Custom = \"needle\"\n")
	writeFile(t, otherPkgDir, "sibling.go", "package other\nconst Sibling = \"needle\"\n")

	cargoHome := filepath.Join(baseTmp, "cargohome")
	t.Setenv("CARGO_HOME", cargoHome)
	crateDir := filepath.Join(cargoHome, "registry", "src", "index.crates.io-abc", "safe-1.0.0")
	writeFile(t, crateDir, "src/lib.rs", "pub const OK: &str = \"needle\";\n")
	writeFile(t, crateDir, ".env", "CARGO_SECRET=needle\n")

	repo := t.TempDir()
	writeFile(t, repo, "go.mod", "module example.com/app\n\nrequire example.com/good v1.0.0\n")
	writeFile(t, repo, "Cargo.lock", "[[package]]\nname = \"safe\"\nversion = \"1.0.0\"\nsource = \"registry+https://github.com/rust-lang/crates.io-index\"\n")
	writeFile(t, repo, "pnpm-lock.yaml", "lockfileVersion: '9.0'\nimporters:\n  .:\n    dependencies:\n      jsgood:\n        specifier: 1.0.0\n        version: 1.0.0\n")
	pnpmPkgDir := filepath.Join(repo, "node_modules", ".pnpm", "jsgood@1.0.0", "node_modules", "jsgood")
	writeFile(t, pnpmPkgDir, "package.json", `{"name":"jsgood","version":"1.0.0"}`)
	writeFile(t, pnpmPkgDir, "index.js", "exports.ok = 'needle';\n")
	writeFile(t, pnpmPkgDir, ".env", "PNPM_SECRET=needle\n")

	// Directory link escape tests (junction on Windows without privilege, symlink on Unix).
	dirLinksCreated := true
	for _, dl := range []struct{ target, link string }{
		{outsideDir, filepath.Join(pkgDir, "escape_dir_host")},
		{otherPkgDir, filepath.Join(pkgDir, "escape_dir_sibling")},
		{outsideDir, filepath.Join(crateDir, "escape_dir_host")},
		{outsideDir, filepath.Join(pnpmPkgDir, "escape_dir_host")},
	} {
		if err := linkDir(dl.target, dl.link); err != nil {
			dirLinksCreated = false
			break
		}
	}

	// File symlink escape tests (skip file symlinks only if OS forbids unprivileged symlinks).
	symlinksCreated := true
	if err := os.Symlink(outsideSecret, filepath.Join(pkgDir, "escape_host.go")); err != nil {
		if runtime.GOOS == "windows" {
			symlinksCreated = false
		} else {
			t.Fatal(err)
		}
	}
	if symlinksCreated {
		if err := os.Symlink(filepath.Join(otherPkgDir, "sibling.go"), filepath.Join(pkgDir, "escape_sibling.go")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(pkgDir, ".env"), filepath.Join(pkgDir, "alias_env.go")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSecret, filepath.Join(crateDir, "src", "escape.rs")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideSecret, filepath.Join(pnpmPkgDir, "escape.js")); err != nil {
			t.Fatal(err)
		}
	}

	env := Env{
		RepoDir:        repo,
		MainDir:        repo,
		Worktree:       true,
		SensitivePaths: []string{"custom_secret.go"},
	}.WithReadCache()

	// Denied paths and traversal must be rejected on read_file, find_files, grep.
	deniedReadPaths := []string{
		"gomod/example.com/good/.env",
		"gomod/example.com/good/certs/private.key",
		"gomod/example.com/good/custom_secret.go",
		"gomod/example.com/good/../../outside-secret.txt",
		"cargo/safe/.env",
		"cargo/safe/../../outside-secret.txt",
		"node_modules/jsgood/.env",
	}
	if dirLinksCreated {
		deniedReadPaths = append(deniedReadPaths,
			"gomod/example.com/good/escape_dir_host/secret.txt",
			"gomod/example.com/good/escape_dir_sibling/sibling.go",
			"cargo/safe/escape_dir_host/secret.txt",
			"node_modules/jsgood/escape_dir_host/secret.txt",
		)
	}
	if symlinksCreated {
		deniedReadPaths = append(deniedReadPaths,
			"gomod/example.com/good/escape_host.go",
			"gomod/example.com/good/escape_sibling.go",
			"gomod/example.com/good/alias_env.go",
			"cargo/safe/src/escape.rs",
			"node_modules/jsgood/escape.js",
		)
	}
	for _, p := range deniedReadPaths {
		out, err := All(env)[0].Call(t.Context(), json.RawMessage(fmt.Sprintf(`{"path":%q}`, p)))
		if err == nil || out != "" {
			t.Errorf("read_file accepted denied/escaping path %q: out=%q err=%v", p, out, err)
		}
		if err != nil && (strings.Contains(err.Error(), modCache) || strings.Contains(err.Error(), cargoHome)) {
			t.Errorf("error for %q leaked host cache path: %v", p, err)
		}
	}

	// Traversal globs rejected consistently across gomod/, cargo/, and .pnpm node_modules/.
	for _, badGlob := range []string{
		"gomod/example.com/good/*/../../outside*",
		"cargo/safe/*/../../outside*",
		"node_modules/jsgood/*/../../outside*",
	} {
		if out, err := All(env)[3].Call(t.Context(), json.RawMessage(fmt.Sprintf(`{"glob":%q}`, badGlob))); err == nil || out != "" {
			t.Errorf("find_files accepted traversal glob %q: out=%q err=%v", badGlob, out, err)
		}
		if out, err := All(env)[2].Call(t.Context(), json.RawMessage(fmt.Sprintf(`{"pattern":"needle","glob":%q}`, badGlob))); err == nil || out != "" {
			t.Errorf("grep accepted traversal glob %q: out=%q err=%v", badGlob, out, err)
		}
	}

	// find_files and grep must return ok.go / lib.rs and NEVER leak denied or escaped files.
	goFind := callTool(t, env, "find_files", `{"glob":"gomod/example.com/good/**"}`)
	goGrep := callTool(t, env, "grep", `{"pattern":"needle","glob":"gomod/example.com/good/**"}`)
	for _, out := range []string{goFind, goGrep} {
		if !strings.Contains(out, "ok.go") {
			t.Fatalf("expected ok.go in output: %q", out)
		}
		for _, forbidden := range []string{".env", "private.key", "custom_secret.go", "escape_host", "escape_sibling", "escape_dir_host", "escape_dir_sibling", "alias_env", "HOST_SECRET", "Sibling"} {
			if strings.Contains(out, forbidden) {
				t.Errorf("Go cache output leaked %q: %q", forbidden, out)
			}
		}
	}

	cargoFind := callTool(t, env, "find_files", `{"glob":"cargo/safe/**"}`)
	cargoGrep := callTool(t, env, "grep", `{"pattern":"needle","glob":"cargo/safe/**"}`)
	for _, out := range []string{cargoFind, cargoGrep} {
		if !strings.Contains(out, "src/lib.rs") {
			t.Fatalf("expected src/lib.rs in output: %q", out)
		}
		for _, forbidden := range []string{".env", "escape.rs", "escape_dir_host", "HOST_SECRET", "CARGO_SECRET"} {
			if strings.Contains(out, forbidden) {
				t.Errorf("Cargo cache output leaked %q: %q", forbidden, out)
			}
		}
	}

	pnpmFind := callTool(t, env, "find_files", `{"glob":"node_modules/jsgood/**"}`)
	pnpmGrep := callTool(t, env, "grep", `{"pattern":"needle","glob":"node_modules/jsgood/**"}`)
	for _, out := range []string{pnpmFind, pnpmGrep} {
		if !strings.Contains(out, "node_modules/jsgood/index.js") {
			t.Fatalf("expected index.js in pnpm output: %q", out)
		}
		for _, forbidden := range []string{".env", "escape.js", "escape_dir_host", "HOST_SECRET", "PNPM_SECRET"} {
			if strings.Contains(out, forbidden) {
				t.Errorf("pnpm cache output leaked %q: %q", forbidden, out)
			}
		}
	}
}

func TestDepCacheDisabledInStrictWorktreeFS(t *testing.T) {
	isolateDepCacheEnv(t)
	modCache := t.TempDir()
	t.Setenv("GOMODCACHE", modCache)
	writeFile(t, modCache, "example.com/pkg@v1.0.0/pkg.go", "package pkg\nconst FromCache = 1\n")

	cargoHome := t.TempDir()
	t.Setenv("CARGO_HOME", cargoHome)
	writeFile(t, cargoHome, "registry/src/index.crates.io-abc/serde-1.0.210/src/lib.rs", "pub fn from_cache() {}\n")

	dir := initRepo(t)
	writeFile(t, dir, "go.mod", "module example.com/app\n\nrequire example.com/pkg v1.0.0\n")
	writeFile(t, dir, "Cargo.lock", "[[package]]\nname = \"serde\"\nversion = \"1.0.210\"\nsource = \"registry+https://github.com/rust-lang/crates.io-index\"\n")
	writeFile(t, dir, "package.json", `{"dependencies":{"dsh":"0.2.3"}}`)
	writeFile(t, dir, "node_modules/dsh/package.json", `{"version":"0.2.2"}`)
	writeFile(t, dir, "node_modules/dsh/index.js", "live disk dsh\n")
	writeFile(t, dir, "node_modules/.pnpm/dsh@0.2.3/node_modules/dsh/index.js", "pnpm dsh\n")
	gitRun(t, dir, "add", "go.mod", "Cargo.lock", "package.json")
	gitRun(t, dir, "commit", "-m", "base")
	base := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	snap := &layerfs.Snapshot{
		Backend: "layerfs-strict",
		Project: "margo/repo_1",
		Base:    "base",
		Head:    "wt_1",
		GitDir:  dir,
		BaseSHA: base,
		HeadSHA: "", // strict worktree projection
		Client: layerStub(func(a []string) (string, error) {
			switch a[1] {
			case "read":
				switch a[4] {
				case "/go.mod":
					return `{"text":"module example.com/app\nrequire example.com/pkg v1.0.0\n","size":57}`, nil
				case "/Cargo.lock":
					return `{"text":"[[package]]\nname = \"serde\"\nversion = \"1.0.210\"\nsource = \"registry+https://github.com/rust-lang/crates.io-index\"\n","size":112}`, nil
				case "/package.json":
					return `{"text":"{\"dependencies\":{\"dsh\":\"0.2.3\"}}","size":32}`, nil
				default:
					return "", &layerfs.Error{Code: "NotFound"}
				}
			case "glob":
				return `{"items":[]}`, nil
			case "grep":
				return `{"items":[]}`, nil
			}
			return "", fmt.Errorf("unexpected call %q", a)
		}),
	}
	env := Env{
		RepoDir:  dir,
		MainDir:  dir,
		Base:     base,
		Worktree: true,
		FS:       NewLayerFSBackend(snap, nil, dir, nil),
	}.WithReadCache()

	if !env.isStrictWorktreeFS() {
		t.Fatal("expected isStrictWorktreeFS() == true")
	}

	// read_file must NOT fall back to GOMODCACHE, CARGO_HOME, or local .pnpm.
	for _, p := range []string{
		"gomod/example.com/pkg/pkg.go",
		"vendor/example.com/pkg/pkg.go",
		"cargo/serde/src/lib.rs",
		"node_modules/dsh/index.js",
	} {
		out, err := All(env)[0].Call(t.Context(), json.RawMessage(fmt.Sprintf(`{"path":%q}`, p)))
		if err == nil || out != "" {
			t.Errorf("strict worktree read_file(%q) leaked external cache/disk: out=%q err=%v", p, out, err)
		}
	}

	// find_files and grep must stay strictly inside LayerFS and return empty (no host cache hits).
	for _, glob := range []string{
		"gomod/example.com/pkg/**",
		"vendor/example.com/pkg/**",
		"cargo/serde/**",
		"node_modules/dsh/**",
	} {
		if out := callTool(t, env, "find_files", fmt.Sprintf(`{"glob":%q}`, glob)); strings.TrimSpace(out) != "" {
			t.Errorf("strict worktree find_files(%q) leaked cache/disk: %q", glob, out)
		}
		if out := callTool(t, env, "grep", fmt.Sprintf(`{"pattern":".","glob":%q}`, glob)); strings.Contains(out, "FromCache") || strings.Contains(out, "from_cache") || strings.Contains(out, "pnpm") || strings.Contains(out, "live disk") {
			t.Errorf("strict worktree grep(%q) leaked cache/disk: %q", glob, out)
		}
	}
	if snap.Err() != nil {
		t.Fatalf("unexpected strict snapshot error: %v", snap.Err())
	}
}

func TestTrackedGomodOrCargoDirTakesPrecedence(t *testing.T) {
	isolateDepCacheEnv(t)
	modCache := t.TempDir()
	t.Setenv("GOMODCACHE", modCache)
	writeFile(t, modCache, "example.com/pkg@v1.0.0/file.go", "package pkg\nconst FromCache = true\n")

	dir := initRepo(t)
	writeFile(t, dir, "go.mod", "module example.com/app\n\nrequire example.com/pkg v1.0.0\n")
	writeFile(t, dir, "gomod/example.com/pkg/file.go", "package tracked\nconst FromRepo = true\n")
	writeFile(t, dir, "cargo/config.toml", "[build]\njobs = 4\n")
	gitRun(t, dir, "add", ".")
	gitRun(t, dir, "commit", "-m", "tracked dirs")
	sha := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))

	env := Env{
		RepoDir: dir,
		MainDir: dir,
		FS:      NewGitTreeBackend(dir, sha, sha, nil),
	}.WithReadCache()

	if out := callTool(t, env, "read_file", `{"path":"gomod/example.com/pkg/file.go"}`); !strings.Contains(out, "FromRepo") || strings.Contains(out, "[system cache:") {
		t.Fatalf("tracked gomod file did not take precedence: %q", out)
	}
	if out := callTool(t, env, "find_files", `{"glob":"cargo/*.toml"}`); strings.TrimSpace(out) != "cargo/config.toml" {
		t.Fatalf("tracked cargo file did not take precedence: %q", out)
	}
	if out := callTool(t, env, "grep", `{"pattern":"jobs","glob":"cargo/*.toml"}`); !strings.Contains(out, "cargo/config.toml:2:jobs = 4") {
		t.Fatalf("tracked cargo grep did not take precedence: %q", out)
	}
}

func TestPnpmLockParserVersions(t *testing.T) {
	v5 := `lockfileVersion: 5.4
dependencies:
  foo: 0.2.3
  '@scope/bar': 1.0.2_@types+node@20.0.0
packages:
  /foo/0.2.3:
    dev: false
  /@scope/bar/1.0.2_@types+node@20.0.0:
    dev: false
`
	p5 := parsePnpmLock(v5)
	if got := p5.importers["."]["foo"].ver; got != "0.2.3" {
		t.Fatalf("v5 foo = %q", got)
	}
	if got := p5.importers["."]["@scope/bar"].ver; got != "1.0.2" {
		t.Fatalf("v5 @scope/bar = %q", got)
	}
	if got := p5.packages["@scope/bar"]; len(got) != 1 || got[0] != "1.0.2" {
		t.Fatalf("v5 packages @scope/bar = %v", got)
	}

	v6 := `lockfileVersion: '6.0'
dependencies:
  foo:
    specifier: ^0.2.3
    version: 0.2.3
packages:
  /foo@0.2.3:
    resolution: {}
  /@scope/baz@2.1.0(react@18.0.0):
    resolution: {}
`
	p6 := parsePnpmLock(v6)
	if got := p6.importers["."]["foo"].ver; got != "0.2.3" {
		t.Fatalf("v6 foo = %q", got)
	}
	if got := p6.packages["@scope/baz"]; len(got) != 1 || got[0] != "2.1.0" {
		t.Fatalf("v6 packages @scope/baz = %v", got)
	}
}

func TestPR418ReviewRegressions(t *testing.T) {
	t.Run("workspace and nested node_modules do not inherit root lockfile version", func(t *testing.T) {
		isolateDepCacheEnv(t)
		repo := t.TempDir()
		writeFile(t, repo, "package.json", `{"dependencies":{"foo":"1.0.0"}}`)
		writeFile(t, repo, "package-lock.json", `{
  "lockfileVersion": 3,
  "packages": {
    "node_modules/foo": {"version": "1.0.0"}
  },
  "dependencies": {
    "foo": {"version": "1.0.0"}
  }
}`)
		writeFile(t, repo, "packages/app/package.json", `{"dependencies":{"foo":"^2.0.0"}}`)
		writeFile(t, repo, "packages/app/node_modules/foo/package.json", `{"name":"foo","version":"2.0.0"}`)
		writeFile(t, repo, "packages/app/node_modules/foo/index.js", "exports.v = 2;\n")
		writeFile(t, repo, "node_modules/outer/node_modules/foo/package.json", `{"name":"foo","version":"3.0.0"}`)
		writeFile(t, repo, "node_modules/outer/node_modules/foo/index.js", "exports.v = 3;\n")

		env := Env{RepoDir: repo, MainDir: repo, Worktree: true}.WithReadCache()
		if out := callTool(t, env, "read_file", `{"path":"packages/app/node_modules/foo/index.js"}`); strings.Contains(out, "version mismatch") {
			t.Fatalf("workspace package falsely compared against root package-lock: %q", out)
		}
		if out := callTool(t, env, "read_file", `{"path":"node_modules/outer/node_modules/foo/index.js"}`); strings.Contains(out, "version mismatch") {
			t.Fatalf("nested package falsely compared against root package-lock: %q", out)
		}
	})

	t.Run("pnpm workspace importer does not fall back to root importer", func(t *testing.T) {
		isolateDepCacheEnv(t)
		repo := t.TempDir()
		writeFile(t, repo, "pnpm-lock.yaml", `lockfileVersion: '9.0'

importers:
  .:
    dependencies:
      foo:
        specifier: 1.0.0
        version: 1.0.0
  packages/app:
    dependencies:
      other:
        specifier: 1.0.0
        version: 1.0.0

packages:
  foo@1.0.0:
    resolution: {}
  foo@2.0.0:
    resolution: {}
`)
		writeFile(t, repo, "packages/app/node_modules/foo/package.json", `{"name":"foo","version":"2.0.0"}`)
		writeFile(t, repo, "packages/app/node_modules/foo/index.js", "exports.ws = 2;\n")

		env := Env{RepoDir: repo, MainDir: repo, Worktree: true}.WithReadCache()
		if out := callTool(t, env, "read_file", `{"path":"packages/app/node_modules/foo/index.js"}`); strings.Contains(out, "version mismatch") {
			t.Fatalf("workspace pnpm package falsely compared against root importer: %q", out)
		}
	})

	t.Run("pnpm exact peer-suffix selection and zero-match local glob upgrade", func(t *testing.T) {
		isolateDepCacheEnv(t)
		repo := t.TempDir()
		writeFile(t, repo, "pnpm-lock.yaml", `lockfileVersion: '9.0'

importers:
  .:
    dependencies:
      react-dom:
        specifier: 18.2.0
        version: 18.2.0(react@19.0.0)
      dsh:
        specifier: 0.2.3
        version: 0.2.3
`)
		writeFile(t, repo, "node_modules/.pnpm/react-dom@18.2.0_react@18.2.0/node_modules/react-dom/package.json", `{"name":"react-dom","version":"18.2.0"}`)
		writeFile(t, repo, "node_modules/.pnpm/react-dom@18.2.0_react@18.2.0/node_modules/react-dom/index.js", "exports.peer = 18;\n")
		writeFile(t, repo, "node_modules/.pnpm/react-dom@18.2.0_react@19.0.0/node_modules/react-dom/package.json", `{"name":"react-dom","version":"18.2.0"}`)
		writeFile(t, repo, "node_modules/.pnpm/react-dom@18.2.0_react@19.0.0/node_modules/react-dom/index.js", "exports.peer = 19;\n")

		// Stale top-level node_modules/dsh has only index.js (no .d.ts), while .pnpm has new.d.ts.
		writeFile(t, repo, "node_modules/dsh/package.json", `{"name":"dsh","version":"0.2.2"}`)
		writeFile(t, repo, "node_modules/dsh/index.js", "exports.old = true;\n")
		writeFile(t, repo, "node_modules/.pnpm/dsh@0.2.3/node_modules/dsh/package.json", `{"name":"dsh","version":"0.2.3"}`)
		writeFile(t, repo, "node_modules/.pnpm/dsh@0.2.3/node_modules/dsh/new.d.ts", "export declare const fresh: number;\n")

		env := Env{RepoDir: repo, MainDir: repo, Worktree: true}.WithReadCache()
		if out := callTool(t, env, "read_file", `{"path":"node_modules/react-dom/index.js"}`); !strings.Contains(out, "exports.peer = 19") {
			t.Fatalf("expected exact peer-suffix .pnpm dir (react@19.0.0), got %q", out)
		}
		if out := callTool(t, env, "find_files", `{"glob":"node_modules/dsh/**/*.d.ts"}`); !strings.Contains(out, "node_modules/dsh/new.d.ts") || !strings.Contains(out, "[system cache: dsh@0.2.3]") {
			t.Fatalf("expected .pnpm upgrade on zero-match stale local glob, got %q", out)
		}
		if out := callTool(t, env, "grep", `{"pattern":"fresh","glob":"node_modules/dsh/**/*.d.ts"}`); !strings.Contains(out, "node_modules/dsh/new.d.ts:1:") {
			t.Fatalf("expected .pnpm grep upgrade on zero-match stale local glob, got %q", out)
		}
	})

	t.Run("existing vendor dir prevents mixing GOMODCACHE into vendor/", func(t *testing.T) {
		isolateDepCacheEnv(t)
		modCache := t.TempDir()
		t.Setenv("GOMODCACHE", modCache)
		writeFile(t, modCache, "example.com/good@v1.0.0/good.go", "package good\nconst FromCache = 1\n")

		repo := t.TempDir()
		writeFile(t, repo, "go.mod", "module example.com/app\n\nrequire example.com/good v1.0.0\n")
		writeFile(t, repo, "vendor/example.com/other/other.go", "package other\n")

		env := Env{RepoDir: repo, MainDir: repo, Worktree: true}.WithReadCache()
		if out, err := All(env)[0].Call(t.Context(), json.RawMessage(`{"path":"vendor/example.com/good/good.go"}`)); err == nil || out != "" {
			t.Fatalf("vendor/ read mixed GOMODCACHE despite existing vendor/: out=%q err=%v", out, err)
		}
		if out := callTool(t, env, "find_files", `{"glob":"vendor/example.com/good/**/*.go"}`); strings.TrimSpace(out) != "" {
			t.Fatalf("vendor/ find_files mixed GOMODCACHE despite existing vendor/: %q", out)
		}
		// Explicit gomod/ still reads GOMODCACHE cleanly.
		if out := callTool(t, env, "read_file", `{"path":"gomod/example.com/good/good.go"}`); !strings.Contains(out, "FromCache") {
			t.Fatalf("explicit gomod/ should still work when vendor/ exists: %q", out)
		}
	})

	t.Run("grep skips system cache binary with NUL byte after 8KB", func(t *testing.T) {
		isolateDepCacheEnv(t)
		modCache := t.TempDir()
		t.Setenv("GOMODCACHE", modCache)
		payload := strings.Repeat("a", 9000) + "\nneedle_after_9kb\x00binary\n"
		writeFile(t, modCache, "example.com/bin@v1.0.0/data.go", payload)
		writeFile(t, modCache, "example.com/bin@v1.0.0/text.go", "package bin\nconst S = \"needle_text\"\n")

		repo := t.TempDir()
		writeFile(t, repo, "go.mod", "module example.com/app\n\nrequire example.com/bin v1.0.0\n")

		env := Env{RepoDir: repo, MainDir: repo, Worktree: true}.WithReadCache()
		out := callTool(t, env, "grep", `{"pattern":"needle","glob":"gomod/example.com/bin/**/*.go"}`)
		if !strings.Contains(out, "text.go") || strings.Contains(out, "data.go") || strings.Contains(out, "needle_after_9kb") {
			t.Fatalf("grep did not skip binary file with NUL after 8KB: %q", out)
		}
	})

	t.Run("go.mod repo-root local replace, standalone versioned replace, and multi-GOPATH", func(t *testing.T) {
		isolateDepCacheEnv(t)
		gp1 := t.TempDir()
		gp2 := t.TempDir()
		writeFile(t, gp2, "pkg/mod/example.com/second@v1.0.0/s.go", "package second\n")
		writeFile(t, gp1, "pkg/mod/example.com/rep@v2.0.0/r.go", "package rep\nconst StandaloneRep = true\n")
		t.Setenv("GOPATH", gp1+string(os.PathListSeparator)+gp2)

		repo := t.TempDir()
		writeFile(t, repo, "rootfile.go", "package root\nconst RootTarget = true\n")
		writeFile(t, repo, "go.mod", "module example.com/app\n\nreplace example.com/self => ./\nreplace example.com/trans v1.0.0 => example.com/rep v2.0.0\nrequire example.com/second v1.0.0\n")
		writeFile(t, repo, "sub/go.mod", "module example.com/app/sub\n\nreplace example.com/rootmod => ..\n")

		env := Env{RepoDir: repo, MainDir: repo, Worktree: true}.WithReadCache()
		if out := callTool(t, env, "read_file", `{"path":"gomod/example.com/self/rootfile.go"}`); !strings.Contains(out, "RootTarget") {
			t.Fatalf("repo-root local replace failed: %q", out)
		}
		if out := callTool(t, env, "read_file", `{"path":"sub/gomod/example.com/rootmod/rootfile.go"}`); !strings.Contains(out, "RootTarget") {
			t.Fatalf("submod repo-root local replace (..) failed: %q", out)
		}
		if out := callTool(t, env, "read_file", `{"path":"gomod/example.com/trans/r.go"}`); !strings.Contains(out, "StandaloneRep") {
			t.Fatalf("standalone versioned replace failed: %q", out)
		}
		// Multi-GOPATH must only check the first GOPATH entry (matching Go toolchain).
		if _, err := All(env)[0].Call(t.Context(), json.RawMessage(`{"path":"gomod/example.com/second/s.go"}`)); err == nil || !strings.Contains(err.Error(), "not present in local Go module cache") {
			t.Fatalf("expected second GOPATH entry not to be used, got %v", err)
		}
	})

	t.Run("Cargo sparse+ registry and source-scoped index selection", func(t *testing.T) {
		isolateDepCacheEnv(t)
		cargoHome := t.TempDir()
		t.Setenv("CARGO_HOME", cargoHome)
		writeFile(t, cargoHome, "registry/src/index.crates.io-aaa/shared-1.0.0/src/lib.rs", "pub const SRC: &str = \"crates-io\";\n")
		writeFile(t, cargoHome, "registry/src/my-registry.example-bbb/shared-1.0.0/src/lib.rs", "pub const SRC: &str = \"private-sparse\";\n")

		repo := t.TempDir()
		writeFile(t, repo, "Cargo.lock", `version = 3

[[package]]
name = "shared"
version = "1.0.0"
source = "sparse+https://my-registry.example/index/"
`)
		env := Env{RepoDir: repo, MainDir: repo, Worktree: true}.WithReadCache()
		out := callTool(t, env, "read_file", `{"path":"cargo/shared/src/lib.rs"}`)
		if !strings.Contains(out, "private-sparse") || strings.Contains(out, "crates-io") {
			t.Fatalf("sparse registry selected wrong Cargo index dir: %q", out)
		}
	})

	t.Run("SemVer prerelease exclusion and full range validation", func(t *testing.T) {
		if semverSatisfies("1.2.0-beta.1", "^1.0.0") {
			t.Fatal("^1.0.0 must not accept prerelease 1.2.0-beta.1")
		}
		if !semverSatisfies("1.2.0-beta.1", "^1.2.0-beta.0") {
			t.Fatal("^1.2.0-beta.0 must accept 1.2.0-beta.1")
		}
		if isComparableSemverRange("1.2.3 || not-a-version") {
			t.Fatal("malformed range should not be marked comparable")
		}
		if !isComparableSemverRange("1.2.3 - 2.0.0") {
			t.Fatal("valid hyphen range should be marked comparable")
		}
	})

	t.Run("defensive entry guards and oversized cache file rejection", func(t *testing.T) {
		isolateDepCacheEnv(t)
		modCache := t.TempDir()
		t.Setenv("GOMODCACHE", modCache)
		writeFile(t, modCache, "example.com/big@v1.0.0/big.go", strings.Repeat("x", 128))
		repo := t.TempDir()
		writeFile(t, repo, "go.mod", "module example.com/app\n\nrequire example.com/big v1.0.0\n")

		prevLimit := maxBatchBlobBytes
		maxBatchBlobBytes = 64
		defer func() { maxBatchBlobBytes = prevLimit }()

		env := Env{RepoDir: repo, MainDir: repo, Worktree: true}.WithReadCache()
		if _, err := All(env)[0].Call(t.Context(), json.RawMessage(`{"path":"gomod/example.com/big/big.go"}`)); err == nil || !strings.Contains(err.Error(), "exceeds 64-byte limit") {
			t.Fatalf("expected oversized cache file error, got %v", err)
		}

		// Direct walkGoModGlob / walkCargoGlob calls must fail closed under strict worktree FS.
		strictSnap := &layerfs.Snapshot{Backend: "layerfs-strict", Head: "wt_1", HeadSHA: ""}
		strictEnv := Env{RepoDir: repo, MainDir: repo, Worktree: true, FS: NewLayerFSBackend(strictSnap, nil, repo, nil)}
		if res, err := strictEnv.walkGoModGlob(t.Context(), "", "gomod", "example.com/big/**", "gomod/example.com/big/**", false); err != nil || len(res.files) != 0 || len(res.notes) != 0 {
			t.Fatalf("walkGoModGlob leaked in strict worktree mode: res=%+v err=%v", res, err)
		}
		if res, err := strictEnv.walkCargoGlob(t.Context(), "", "serde/**", "cargo/serde/**"); err != nil || len(res.files) != 0 || len(res.notes) != 0 {
			t.Fatalf("walkCargoGlob leaked in strict worktree mode: res=%+v err=%v", res, err)
		}
	})
}

func TestPnpmEntryLinkToGitDirRejected(t *testing.T) {
	isolateDepCacheEnv(t)
	repo := initRepo(t)
	writeFile(t, repo, "pnpm-lock.yaml", `lockfileVersion: '9.0'
importers:
  .:
    dependencies:
      evilpkg:
        specifier: 1.0.0
        version: 1.0.0
`)
	// Create a .pnpm entry whose package dir is a link pointing to the repo's .git directory.
	linkPath := filepath.Join(repo, "node_modules", ".pnpm", "evilpkg@1.0.0", "node_modules", "evilpkg")
	if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := linkDir(filepath.Join(repo, ".git"), linkPath); err != nil {
		t.Skipf("cannot create directory link: %v", err)
	}

	env := Env{RepoDir: repo, MainDir: repo, Worktree: true}.WithReadCache()
	for _, tc := range []struct {
		idx  int
		name string
		args string
	}{
		{0, "read_file", `{"path":"node_modules/evilpkg/config"}`},
		{2, "grep", `{"pattern":"repositoryformatversion","glob":"node_modules/evilpkg/**"}`},
		{3, "find_files", `{"glob":"node_modules/evilpkg/**"}`},
	} {
		out, err := All(env)[tc.idx].Call(t.Context(), json.RawMessage(tc.args))
		if err == nil || !isPolicyError(err) || out != "" {
			t.Fatalf("%s accepted .pnpm link targeting .git: out=%q err=%v", tc.name, out, err)
		}
	}
}

func TestCachedLocalReplaceRevalidatesSymlinkEscape(t *testing.T) {
	isolateDepCacheEnv(t)
	baseTmp := t.TempDir()
	outsideDir := filepath.Join(baseTmp, "outside")
	writeFile(t, outsideDir, "lib.go", "package outside\nconst Secret = true\n")

	repo := filepath.Join(baseTmp, "repo")
	writeFile(t, repo, "go.mod", "module example.com/app\n\nrequire example.com/local v0.0.0\nreplace example.com/local => ./third_party/local\n")
	writeFile(t, repo, "third_party/local/sub/lib.go", "package local\nconst Safe = true\n")

	env := Env{RepoDir: repo, MainDir: repo, Worktree: true}.WithReadCache()
	readTool := All(env)[0]

	// First read populates head cache.
	out, err := readTool.Call(t.Context(), json.RawMessage(`{"path":"gomod/example.com/local/sub/lib.go"}`))
	if err != nil || !strings.Contains(out, "Safe = true") {
		t.Fatalf("initial local replace read failed: out=%q err=%v", out, err)
	}

	// Swap third_party/local/sub for a directory link escaping the repository.
	subDir := filepath.Join(repo, "third_party", "local", "sub")
	if err := os.RemoveAll(subDir); err != nil {
		t.Fatal(err)
	}
	if err := linkDir(outsideDir, subDir); err != nil {
		t.Skipf("cannot create directory link: %v", err)
	}

	// Second (cached) read must re-validate the real target path and fail closed.
	out2, err2 := readTool.Call(t.Context(), json.RawMessage(`{"path":"gomod/example.com/local/sub/lib.go"}`))
	if err2 == nil || !isPolicyError(err2) || out2 != "" {
		t.Fatalf("cached local replace failed to re-validate escaping link: out=%q err=%v", out2, err2)
	}
}
