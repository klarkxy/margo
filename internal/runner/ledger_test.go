package runner

import (
	"path/filepath"
	"testing"

	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

var _ Ledger = (*state.Book)(nil)

// testLedger is the union of the Ledger interface and the methods runner
// tests use to inspect and seed state. state.Book implements it.
type testLedger interface {
	Ledger
	LoadDraft(id string) (store.Draft, error)
	UpsertPRFindings(entries []store.PRFinding) error
	SetPRFindingStatus(repo string, number int, findingID, status, head string) error
	DiscardDraft(id string) error
	MarkDraftPosted(id string, record store.PostRecord) error
	MarkPRDraftsStale(owner, repo string, number int) error
	Close() error
}

type bookLedger struct {
	*state.Book
}

func (bookLedger) Close() error { return nil }

type ledgerFactory struct {
	name string
	open func(t *testing.T) testLedger
}

var ledgerFactories = []ledgerFactory{
	{name: "book", open: openBookLedger},
}

func openBookLedger(t *testing.T) testLedger {
	t.Helper()
	st, err := state.Open(filepath.Join(t.TempDir(), "state"))
	if err != nil {
		t.Fatal(err)
	}
	book, err := state.OpenBook(st, nil)
	if err != nil {
		t.Fatal(err)
	}
	return bookLedger{book}
}
