package policy

import (
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
)

func TestSharedListRecoveryThroughDiscovery(t *testing.T) {
	f := newReadFixture(t, 503, "")
	list := readA
	list.Operation = "list_pulls"
	ctx := gh.WithReadLimits(t.Context(), 5*time.Second, f.now)
	for _, repo := range []string{"a", "b", "c"} {
		list.Repo = "org/" + repo
		p := f.take(t, list)
		_, _, err := f.client.ListOpenPulls(ctx, "org", repo, gh.PullsCache{})
		p.Record(err)
	}
	identity := GitHubReadKey{Host: list.Host, Identity: list.Identity, Operation: "current_user"}
	if s := f.Check(identity); s.Allowed || s.Scope != "shared" {
		t.Fatalf("early discovery: %+v", s)
	}
	f.seconds.Store(60)
	for range 2 {
		for _, op := range []string{"current_user", "list_repos", "get"} {
			key := identity
			key.Operation = op
			p := f.take(t, key)
			if f.Check(list).Allowed {
				t.Fatal("concurrent probe admitted")
			}
			p.Record(nil)
		}
		if f.Check(readA).Allowed || !f.Check(list).Probe {
			t.Fatal("prerequisite confirmed list recovery")
		}
		f.take(t, list).Record(nil)
	}
	if s := f.Check(readA); !s.Allowed || s.Probe {
		t.Fatalf("list recovery: %+v", s)
	}
}

func TestQuotaProbeRepoDenialYieldsToHealthyRepo(t *testing.T) {
	for _, code := range []int{403, 404} {
		f := newReadFixture(t, 429, "")
		denied := newReadFixture(t, code, "")
		f.take(t, readA).Record(f.failure(t, readA))
		f.seconds.Store(60)
		f.take(t, readA).Record(denied.failure(t, readA))
		if f.Check(readA).Allowed || !f.Check(readB).Probe {
			t.Fatalf("HTTP %d: denied=%+v healthy=%+v", code, f.Check(readA), f.Check(readB))
		}
		f.take(t, readB).Record(nil)
		if !f.Check(readB).Probe {
			t.Fatalf("HTTP %d counted as quota recovery", code)
		}
		f.take(t, readB).Record(nil)
		if s := f.Check(readB); !s.Allowed || s.Probe || f.Check(readA).Allowed {
			t.Fatalf("HTTP %d: healthy=%+v denied=%+v", code, s, f.Check(readA))
		}
	}
}
