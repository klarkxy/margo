package gitx

import (
	"os"
	"testing"

	"github.com/klarkxy/margo/internal/secret"
)

func TestMain(m *testing.M) {
	secret.UseMemoryForTest(nil)
	os.Exit(m.Run())
}
