//go:build windows

package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"golang.org/x/sys/windows"
)

func TestWindowsExtendedPath(t *testing.T) {
	short := `C:\short\file.json`
	if got := windowsExtendedPath(short); got != short {
		t.Errorf("short path changed: %q", got)
	}
	already := `\\?\C:\` + strings.Repeat("a", 260)
	if got := windowsExtendedPath(already); got != already {
		t.Errorf("already-extended path changed: %q", got)
	}
	longLocal := `C:\` + strings.Repeat("a", 250) + `\file.json`
	if got := windowsExtendedPath(longLocal); got != `\\?\`+longLocal {
		t.Errorf("long local path = %q", got)
	}
	longUNC := `\\server\share\` + strings.Repeat("b", 250) + `\file.json`
	if got := windowsExtendedPath(longUNC); got != `\\?\UNC\server\share\`+strings.Repeat("b", 250)+`\file.json` {
		t.Errorf("long UNC path = %q", got)
	}
}

func TestRenameFileRetriesTransientLock(t *testing.T) {
	t.Run("succeeds after transient lock releases", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src.tmp")
			dst := filepath.Join(dir, "dst.json")
			if err := os.WriteFile(dst, []byte("before"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(src, []byte("after"), 0o600); err != nil {
				t.Fatal(err)
			}
			reader, err := os.Open(dst)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()

			result := make(chan error, 1)
			go func() {
				result <- RenameFile(src, dst)
			}()
			synctest.Wait()
			if err := reader.Close(); err != nil {
				t.Fatal(err)
			}
			if err := <-result; err != nil {
				t.Fatalf("RenameFile after lock release: %v", err)
			}
			if _, err := os.Stat(src); !os.IsNotExist(err) {
				t.Fatalf("src still exists: %v", err)
			}
			got, err := os.ReadFile(dst)
			if err != nil || string(got) != "after" {
				t.Fatalf("dst = %q, %v", got, err)
			}
		})
	})

	t.Run("preserves destination when lock persists", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			dir := t.TempDir()
			src := filepath.Join(dir, "src.tmp")
			dst := filepath.Join(dir, "dst.json")
			if err := os.WriteFile(dst, []byte("before"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(src, []byte("after"), 0o600); err != nil {
				t.Fatal(err)
			}
			reader, err := os.Open(dst)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()

			err = RenameFile(src, dst)
			if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
				t.Fatalf("RenameFile with persistent lock = %v, want ERROR_ACCESS_DENIED", err)
			}
			got, err := os.ReadFile(dst)
			if err != nil || string(got) != "before" {
				t.Fatalf("dst = %q, %v", got, err)
			}
			if _, err := os.Stat(src); err != nil {
				t.Fatalf("src missing after failed rename: %v", err)
			}
		})
	})
}
