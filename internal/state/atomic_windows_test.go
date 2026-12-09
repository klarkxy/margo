//go:build windows

package state

import (
	"strings"
	"testing"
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
