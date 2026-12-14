package policy

import (
	"slices"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

func TestDiscovery_T26ChecksFailureDeadline(t *testing.T) {
	in := baseInput()
	in.Settings.WaitForChecks = true
	in.Checks = &Checks{State: gh.ChecksFailed, At: in.Now, Failed: true}
	due := in.Now.Add(in.Settings.Interval)
	for _, now := range []time.Time{due.Add(-time.Nanosecond), due, due.Add(time.Second)} {
		in.Now = now
		if d := Decide(in); d.Action != ActionWait || d.Reason != ReasonChecksFailed || !d.At.Equal(due) || d.NeedChecks != !now.Before(due) {
			t.Fatalf("at %v got %+v", now, d)
		}
	}
	in.Settings.WaitForChecks = false
	if d := Decide(in); d.Action != ActionRun || d.NeedChecks {
		t.Fatalf("disabled checks: %+v", d)
	}
}

// F58's open pulls; the remaining repositories contribute no eligible keys.
// This tests initial filtering, not worker quotas, debounce or completed heads.
func TestDiscovery_T28EligibilityMatrix(t *testing.T) {
	const spaces, dot, plugins = "klarkxy/dsh-spaces#61", "klarkxy/ds-dot#232", "klarkxy/dsh-plugins#110"
	const bot = "klarkxy/deepseek-bot#13"
	fixtures := []struct {
		key, author, role string
		draft, fork       bool
		reviewers         []string
	}{
		{spaces, "klarkxy", "OWNER", false, false, []string{}},
		{dot, "guest-a", "CONTRIBUTOR", false, false, []string{"KLARKXY"}},
		{plugins, "guest-b", "CONTRIBUTOR", false, false, []string{}},
		{bot, "klarkxy", "OWNER", false, true, []string{}},
		{"klarkxy/deepseek-bot#12", "klarkxy", "OWNER", true, true, []string{}},
	}
	contributors := []string{"OWNER", "MEMBER", "COLLABORATOR", "CONTRIBUTOR"}
	for i, tc := range []struct {
		who         string
		authors     []string
		includeFork bool
		want        []string
	}{
		{"mine", nil, false, []string{spaces}},
		{"all", nil, false, []string{spaces}},
		{"requested", nil, false, nil},
		{"requested", contributors, false, []string{dot}},
		{"all", contributors, false, []string{spaces, dot, plugins}},
		{"mine", nil, true, []string{spaces, bot}},
		{"all", contributors, true, []string{spaces, dot, plugins, bot}},
		{"all", []string{}, false, nil},
	} {
		settings, err := store.ResolveWatch(store.Config{Watch: store.WatchConfig{Who: tc.who, Authors: tc.authors}})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, f := range fixtures {
			if f.fork && !tc.includeFork {
				continue
			}
			in := baseInput()
			in.Settings, in.Me = settings, "klarkxy"
			in.Pull.Author, in.Pull.AuthorAssociation, in.Pull.Draft = f.author, f.role, f.draft
			in.Pull.ReviewersKnown, in.Pull.RequestedReviewers = true, f.reviewers
			if Decide(in).Eligible {
				got = append(got, f.key)
			}
		}
		if !slices.Equal(got, tc.want) {
			t.Errorf("row %d: got %v want %v", i+1, got, tc.want)
		}
	}
}

func TestDiscovery_T28RequestedHistoryOnlyBypassesReviewerMatch(t *testing.T) {
	in := baseInput()
	in.Settings.Who = "requested"
	in.Pull.RequestedReviewers = []string{"bot"} // never trust a list marked unknown
	if d := Decide(in); d.Action != ActionWait || d.Reason != ReasonReviewersUnknown || d.Eligible {
		t.Fatalf("unconfirmed: %+v", d)
	}
	if ok, _ := ShouldAutoPost(in, TriggerWatch); ok {
		t.Fatal("unconfirmed reviewer allowed publish")
	}
	in.Pull.ReviewersKnown = true
	in.Pull.RequestedReviewers = []string{}
	in.Doc.Tracked = true
	if d := Decide(in); d.Stop != StopWatch || d.Eligible {
		t.Fatalf("withdrawn: %+v", d)
	}
	in.Doc.HasPostedDraft = true
	if d := Decide(in); d.Action != ActionRun || !d.Eligible {
		t.Fatalf("history ignored: %+v", d)
	}
	for _, reason := range []Reason{ReasonDraftPR, ReasonAuthorNotAllowed, ReasonLockedNoAccess} {
		in.Pull.Draft = reason == ReasonDraftPR
		in.Pull.AuthorAssociation = "OWNER"
		if reason == ReasonAuthorNotAllowed {
			in.Pull.AuthorAssociation = "NONE"
		}
		in.Pull.Locked = reason == ReasonLockedNoAccess
		if d := Decide(in); d.Eligible || d.Reason != reason || d.Stop != StopWatch {
			t.Fatalf("%s: %+v", reason, d)
		}
		if ok, got := ShouldAutoPost(in, TriggerWatch); ok || got != reason {
			t.Fatalf("publish allowed or wrong reason: %v %s", ok, got)
		}
	}
}
