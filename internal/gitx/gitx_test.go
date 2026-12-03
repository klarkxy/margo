package gitx

import (
	"context"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestCredentialEnvOnlyInsideCachedClones(t *testing.T) {
	cleanup := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(cleanup)
	cache, err := store.CacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if env := credentialEnv(context.Background(), cache, cache); env != nil {
		t.Errorf("outside repos dir: got %v", env)
	}
	env := credentialEnv(context.Background(), cache, cache+"/../etc")
	if env != nil {
		t.Errorf("traversal outside repos dir: got %v", env)
	}
	dir := cache + "/repos/owner/repo"
	found := false
	for _, e := range credentialEnv(context.Background(), cache, dir) {
		if e == "GIT_TERMINAL_PROMPT=0" {
			found = true
		}
	}
	if !found {
		t.Error("cached clone must disable terminal prompts")
	}
	if env := credentialEnv(context.Background(), cache, "/home/user/project"); env != nil {
		t.Errorf("regular working copy must stay untouched: %v", env)
	}
}
