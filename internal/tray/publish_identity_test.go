package tray

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/klarkxy/margo/internal/api"
)

func TestManualPublishDialogShowsVerifiedIdentityWithoutChangingPreview(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name        string
		login       string
		identityErr error
		wantLogin   bool
	}{
		{"verified", "service-bot", nil, true},
		{"verification error", "not-verified", errors.New("identity endpoint unavailable"), false},
		{"empty identity", "", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := draft("d1")
			d.HeadSHA = "abc12345678"
			f := &fakeClient{status: api.Status{Language: "en"}, githubLogin: tc.login, identityErr: tc.identityErr}
			f.drafts = append(f.drafts, d)
			m := NewModel(f)
			if _, err := m.Refresh(ctx); err != nil {
				t.Fatal(err)
			}
			m.SetDropped(d.ID, "b", true)
			if err := m.PreparePublish(ctx, d.ID); err != nil {
				t.Fatal(err)
			}
			tester := ui.NewTester(m.publishDialog, 1180, 760)
			for _, label := range []string{"o/r#7", "Head abc1234", "Selected 1 / 2", "preview"} {
				if !tester.HasText(label) {
					t.Errorf("publish dialog missing %q", label)
				}
			}
			accountLabel := fmt.Sprintf(m.Text("publishVerifiedAccount"), "@"+tc.login)
			if tc.wantLogin {
				if !tester.HasText(accountLabel) ||
					tester.HasText(m.Text("publishIdentityUnavailable")) {
					t.Fatal("dialog did not distinguish a verified account")
				}
			} else if !tester.HasText(m.Text("publishIdentityUnavailable")) || tester.HasText(accountLabel) {
				t.Fatal("dialog did not show the unverifiable-account warning")
			}
			if got := m.publishState(); got == nil || got.preview != "preview" || got.kept != 1 || f.postCalls != 0 ||
				!reflect.DeepEqual(f.previewDrops, []string{"b"}) {
				t.Fatalf("identity lookup changed the existing draft preview or posted a review: %+v", got)
			}
		})
	}
}

type discardRecordingClient struct {
	*fakeClient
	discards chan string
}

func (f *discardRecordingClient) DiscardDraft(_ context.Context, id string) error {
	f.discards <- id
	return nil
}

func TestDraftDiscardUIRequiresSeparateConfirmation(t *testing.T) {
	f := &discardRecordingClient{fakeClient: &fakeClient{status: api.Status{Language: "en"}}, discards: make(chan string, 4)}
	m := NewModel(f)
	d := draft("draft-to-discard")
	m.SetDropped(d.ID, "b", true)
	if _, err := m.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	tester := ui.NewTester(func(c *ui.Context) {
		m.rechecksAndButtons(c, PRItem{Draft: d})
		m.discardDialog(c)
	}, 1100, 700)
	click := func(key string) {
		t.Helper()
		if err := tester.Click(m.Text(key)); err != nil {
			t.Fatal(err)
		}
		tester.Frame()
	}
	assertNoDiscard := func() {
		t.Helper()
		select {
		case id := <-f.discards:
			t.Fatalf("draft %q discarded without confirming", id)
		default:
		}
	}
	click("discardDraft")
	assertNoDiscard()
	if !tester.HasText(m.Text("discardDraftQuestion")) ||
		!tester.HasText(fmt.Sprintf(m.Text("discardDraftTarget"), d.ID, "o/r#7")) {
		t.Fatal("confirmation did not identify the target draft")
	}
	click("cancel")
	assertNoDiscard()
	if got := m.DropList(d.ID); !reflect.DeepEqual(got, []string{"b"}) {
		t.Fatalf("cancel modified the draft selection: %v", got)
	}
	click("discardDraft")
	click("discardDraftConfirm")
	select {
	case id := <-f.discards:
		if id != d.ID {
			t.Fatalf("discarded %q; wanted %q", id, d.ID)
		}
	case <-time.After(time.Second):
		t.Fatal("confirm did not discard the selected draft")
	}
	deadline := time.Now().Add(time.Second)
	for {
		if prompt, _ := m.discardState(); prompt == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("confirmation did not close after discard succeeded")
		}
		time.Sleep(time.Millisecond)
	}
	assertNoDiscard()
}
