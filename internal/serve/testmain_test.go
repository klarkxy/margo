package serve

import (
	"os"
	"testing"

	"github.com/klarkxy/margo/internal/secret"
)

func TestMain(m *testing.M) {
	secret.UseMemoryForTest(nil)
	os.Exit(m.Run())
}

func secretSetGitHubForServeTest(login, token string) error {
	return secret.SetGitHub(login, token)
}
