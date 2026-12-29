package filepeek

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestFirstNonBlankLine(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "empty", content: "", want: ""},
		{name: "blank lines only", content: "   \n\t\r\n  \n", want: ""},
		{name: "simple line", content: "hello world\nsecond\n", want: "hello world"},
		{name: "leading blank lines", content: "\n  \t \n  #import <Foundation/Foundation.h>  \n", want: "#import <Foundation/Foundation.h>"},
		{name: "utf8 bom on first line", content: "\ufeff@interface Foo : NSObject\n", want: "@interface Foo : NSObject"},
		{name: "utf8 bom before blank lines", content: "\ufeff\n\n  function y = f(x)\r\n", want: "function y = f(x)"},
		{name: "utf8 bom only", content: "\ufeff   \n", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := FirstNonBlankLine(tc.content); got != tc.want {
				t.Fatalf("FirstNonBlankLine(%q) = %q, want %q", tc.content, got, tc.want)
			}
		})
	}
}

func TestFirstNonBlankLineFromReader(t *testing.T) {
	t.Run("strips BOM and skips blanks", func(t *testing.T) {
		got := FirstNonBlankLineFromReader(strings.NewReader("\ufeff  \n\t\n  #import <UIKit/UIKit.h>\n"))
		if got != "#import <UIKit/UIKit.h>" {
			t.Fatalf("got %q, want %q", got, "#import <UIKit/UIKit.h>")
		}
	})

	t.Run("caps reading at ReadLimit", func(t *testing.T) {
		// Put ReadLimit blank bytes before a non-blank line; the cap must stop before seeing it.
		input := strings.Repeat("\n", ReadLimit) + "after-limit\n"
		if got := FirstNonBlankLineFromReader(strings.NewReader(input)); got != "" {
			t.Fatalf("got %q, want empty string past ReadLimit", got)
		}
	})

	t.Run("reads content within ReadLimit", func(t *testing.T) {
		input := strings.Repeat("\n", ReadLimit-16) + "visible\n"
		if got := FirstNonBlankLineFromReader(strings.NewReader(input)); got != "visible" {
			t.Fatalf("got %q, want %q", got, "visible")
		}
	})

	t.Run("truncates single line exceeding ReadLimit", func(t *testing.T) {
		input := strings.Repeat("a", ReadLimit+128)
		got := FirstNonBlankLineFromReader(strings.NewReader(input))
		if len(got) != ReadLimit {
			t.Fatalf("len(got) = %d, want %d", len(got), ReadLimit)
		}
	})
}

func TestFromRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()

	if err := os.WriteFile(filepath.Join(root, "ok.m"), []byte("\ufeff\n#import <Foundation/Foundation.h>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret.m"), []byte("top secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("API_KEY=secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "outside.m"), []byte("escaped\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("reads regular file with nil denied", func(t *testing.T) {
		line, ok := FromRoot(root, "ok.m", nil)
		if !ok || line != "#import <Foundation/Foundation.h>" {
			t.Fatalf("FromRoot(ok.m) = (%q, %v), want (%q, true)", line, ok, "#import <Foundation/Foundation.h>")
		}
	})

	t.Run("empty rootDir fails closed", func(t *testing.T) {
		if line, ok := FromRoot("", "ok.m", nil); ok || line != "" {
			t.Fatalf("FromRoot('', ok.m) = (%q, %v), want ('', false)", line, ok)
		}
	})

	t.Run("directory fails closed", func(t *testing.T) {
		if line, ok := FromRoot(root, "subdir", nil); ok || line != "" {
			t.Fatalf("FromRoot(subdir) = (%q, %v), want ('', false)", line, ok)
		}
	})

	t.Run("repopath denied file fails closed", func(t *testing.T) {
		if line, ok := FromRoot(root, ".env", nil); ok || line != "" {
			t.Fatalf("FromRoot(.env) = (%q, %v), want ('', false)", line, ok)
		}
	})

	t.Run("caller denied callback fails closed", func(t *testing.T) {
		denied := func(p string) bool { return p == "secret.m" }
		if line, ok := FromRoot(root, "secret.m", denied); ok || line != "" {
			t.Fatalf("FromRoot(secret.m, denied) = (%q, %v), want ('', false)", line, ok)
		}
		if line, ok := FromRoot(root, "ok.m", denied); !ok || line != "#import <Foundation/Foundation.h>" {
			t.Fatalf("FromRoot(ok.m, denied) = (%q, %v), want (%q, true)", line, ok, "#import <Foundation/Foundation.h>")
		}
	})

	t.Run("symlinks", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlink creation requires elevated privileges on Windows")
		}
		if err := os.Symlink(filepath.Join(outside, "outside.m"), filepath.Join(root, "escape.m")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(".env", filepath.Join(root, "envlink.m")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("secret.m", filepath.Join(root, "secretlink.m")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("ok.m", filepath.Join(root, "oklink.m")); err != nil {
			t.Fatal(err)
		}

		if line, ok := FromRoot(root, "escape.m", nil); ok || line != "" {
			t.Fatalf("escaping symlink returned (%q, %v), want ('', false)", line, ok)
		}
		if line, ok := FromRoot(root, "envlink.m", nil); ok || line != "" {
			t.Fatalf("symlink to .env returned (%q, %v), want ('', false)", line, ok)
		}
		if line, ok := FromRoot(root, "secretlink.m", func(p string) bool { return p == "secret.m" }); ok || line != "" {
			t.Fatalf("symlink to caller-denied target returned (%q, %v), want ('', false)", line, ok)
		}
		if line, ok := FromRoot(root, "oklink.m", nil); !ok || line != "#import <Foundation/Foundation.h>" {
			t.Fatalf("in-root symlink to ok.m returned (%q, %v), want (%q, true)", line, ok, "#import <Foundation/Foundation.h>")
		}
	})
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v failed: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestFromGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}

	// Isolate user cache directory so gitx.Command passes store.testUserDirGuard
	// across Linux, macOS, and Windows without importing internal/store.
	cacheDir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cacheDir)
	t.Setenv("HOME", cacheDir)
	t.Setenv("LocalAppData", cacheDir)

	repo := t.TempDir()
	runGit(t, repo, "init")
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", "objc.m"), []byte("\ufeff\n#import <Foundation/Foundation.h>\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "blank.m"), []byte("   \n\t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	largeContent := "#import <AppKit/AppKit.h>\n" + strings.Repeat("x", ReadLimit+4096)
	if err := os.WriteFile(filepath.Join(repo, "large.m"), []byte(largeContent), 0o600); err != nil {
		t.Fatal(err)
	}
	largeBlank := strings.Repeat("\n", ReadLimit+1024) + "past-limit\n"
	if err := os.WriteFile(filepath.Join(repo, "large_blank.m"), []byte(largeBlank), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, repo, "add", ".")
	runGit(t, repo, "commit", "-m", "initial")

	t.Run("reads committed blob", func(t *testing.T) {
		line, ok := FromGit(context.Background(), repo, "HEAD", "sub/objc.m")
		if !ok || line != "#import <Foundation/Foundation.h>" {
			t.Fatalf("FromGit(sub/objc.m) = (%q, %v), want (%q, true)", line, ok, "#import <Foundation/Foundation.h>")
		}
	})

	t.Run("accepts nil context", func(t *testing.T) {
		var nilCtx context.Context
		line, ok := FromGit(nilCtx, repo, "HEAD", "sub/objc.m")
		if !ok || line != "#import <Foundation/Foundation.h>" {
			t.Fatalf("FromGit(nil ctx) = (%q, %v), want (%q, true)", line, ok, "#import <Foundation/Foundation.h>")
		}
	})

	t.Run("blank file returns empty line", func(t *testing.T) {
		line, _ := FromGit(context.Background(), repo, "HEAD", "blank.m")
		if line != "" {
			t.Fatalf("FromGit(blank.m) line = %q, want empty", line)
		}
	})

	t.Run("large blob returns first line", func(t *testing.T) {
		line, ok := FromGit(context.Background(), repo, "HEAD", "large.m")
		if !ok || line != "#import <AppKit/AppKit.h>" {
			t.Fatalf("FromGit(large.m) = (%q, %v), want (%q, true)", line, ok, "#import <AppKit/AppKit.h>")
		}
	})

	t.Run("large blank blob stops at ReadLimit", func(t *testing.T) {
		line, ok := FromGit(context.Background(), repo, "HEAD", "large_blank.m")
		if !ok || line != "" {
			t.Fatalf("FromGit(large_blank.m) = (%q, %v), want ('', true)", line, ok)
		}
	})

	t.Run("missing file and tree object return false", func(t *testing.T) {
		if line, ok := FromGit(context.Background(), repo, "HEAD", "missing.m"); ok || line != "" {
			t.Fatalf("FromGit(missing.m) = (%q, %v), want ('', false)", line, ok)
		}
		if line, ok := FromGit(context.Background(), repo, "HEAD", "sub"); ok || line != "" {
			t.Fatalf("FromGit(sub tree) = (%q, %v), want ('', false)", line, ok)
		}
	})

	t.Run("input guards reject unsafe inputs", func(t *testing.T) {
		guardCases := []struct {
			name     string
			dir      string
			ref      string
			cleanRel string
		}{
			{name: "empty dir", dir: "", ref: "HEAD", cleanRel: "sub/objc.m"},
			{name: "empty ref", dir: repo, ref: "", cleanRel: "sub/objc.m"},
			{name: "empty tree SHA", dir: repo, ref: EmptyTreeSHA, cleanRel: "sub/objc.m"},
			{name: "leading dash ref", dir: repo, ref: "--all", cleanRel: "sub/objc.m"},
			{name: "ref with CR", dir: repo, ref: "HEAD\r", cleanRel: "sub/objc.m"},
			{name: "ref with LF", dir: repo, ref: "HEAD\nHEAD", cleanRel: "sub/objc.m"},
			{name: "ref with NUL", dir: repo, ref: "HEAD\x00", cleanRel: "sub/objc.m"},
			{name: "cleanRel with CR", dir: repo, ref: "HEAD", cleanRel: "sub/objc.m\r"},
			{name: "cleanRel with LF", dir: repo, ref: "HEAD", cleanRel: "sub/objc.m\nHEAD:blank.m"},
			{name: "cleanRel with NUL", dir: repo, ref: "HEAD", cleanRel: "sub/objc.m\x00"},
		}
		for _, tc := range guardCases {
			t.Run(tc.name, func(t *testing.T) {
				if line, ok := FromGit(context.Background(), tc.dir, tc.ref, tc.cleanRel); ok || line != "" {
					t.Fatalf("FromGit(%q, %q, %q) = (%q, %v), want ('', false)", tc.dir, tc.ref, tc.cleanRel, line, ok)
				}
			})
		}
	})
}
