package llm

import (
	"os"
	"testing"

	"github.com/klarkxy/margo/internal/secret"
)

func TestMain(m *testing.M) {
	secret.UseMemoryForTest(nil)
	os.Exit(m.Run())
}

func ResetRejectedFieldsForTest() {
	rejectedFieldsMu.Lock()
	clear(rejectedFieldsCache)
	rejectedFieldsMu.Unlock()
}

func setModelsSnapshotForTest(snap *ModelsSnapshot) func() {
	snapshotOverrideMu.Lock()
	prev := snapshotOverride
	snapshotOverride = snap
	snapshotOverrideMu.Unlock()
	return func() {
		snapshotOverrideMu.Lock()
		snapshotOverride = prev
		snapshotOverrideMu.Unlock()
	}
}
