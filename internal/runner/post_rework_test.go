package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestValidatePRRequest(t *testing.T) {
	t.Setenv("MARGO_ALLOW_LOCAL_MAGPIE", "")
	if err := ValidatePRRequest(store.Config{}, PRRequest{Model: "magpie/model"}); !errors.Is(err, ErrUsage) {
		t.Fatalf("unauthorized local Magpie selection: %v, want ErrUsage", err)
	}
	local := store.Config{AllowLocalMagpie: true}
	if err := ValidatePRRequest(local, PRRequest{Model: "magpie/model"}); err != nil {
		t.Fatalf("local Magpie selection: %v", err)
	}
	if err := ValidatePRRequest(local, PRRequest{Model: "typo/model"}); !errors.Is(err, ErrUsage) {
		t.Fatalf("unknown local provider error = %v, want ErrUsage", err)
	}
	t.Setenv("MARGO_ALLOW_LOCAL_MAGPIE", "yes")
	if err := ValidatePRRequest(store.Config{}, PRRequest{Model: "magpie/model"}); err != nil {
		t.Fatalf("environment-authorized local Magpie selection: %v", err)
	}
	for _, req := range []PRRequest{
		{Plan: "missing"},
		{Intensity: "extreme"},
		{Timeout: "not-a-duration"},
		{Timeout: "-1s"},
		{Model: "provider/"},
	} {
		if err := ValidatePRRequest(store.Config{}, req); !errors.Is(err, ErrUsage) {
			t.Fatalf("ValidatePRRequest(%#v) error %v", req, err)
		}
	}
	if err := ValidatePRRequest(store.Config{}, PRRequest{Intensity: store.IntensityHeavy}); err != nil {
		t.Fatal(err)
	}
	if err := ValidatePRRequest(store.Config{Plan: "groups"}, PRRequest{}); err != nil {
		t.Fatal(err)
	}
	cfg := store.Config{Providers: []store.ProviderConfig{{Name: "known"}}}
	if err := ValidatePRRequest(cfg, PRRequest{Model: "typo/model"}); !errors.Is(err, ErrUsage) {
		t.Fatalf("unknown provider error = %v, want ErrUsage", err)
	}
	for _, model := range []string{"known/model", "//vendor/model", "bare"} {
		if err := ValidatePRRequest(cfg, PRRequest{Model: model}); err != nil {
			t.Errorf("valid selection %q: %v", model, err)
		}
	}
}

func TestValidatePRRequestSavedModel(t *testing.T) {
	req := PRRequest{Owner: "o", Repo: "r"}
	cfg := store.Config{Model: "typo/global", AllowLocalMagpie: true}
	if err := ValidatePRRequest(cfg, req); !errors.Is(err, ErrUsage) {
		t.Fatalf("invalid global model: %v", err)
	}
	cfg.People = []store.PersonConfig{{Login: "alice", Model: "magpie/model"}}
	if err := ValidatePRRequest(cfg, req); err != nil {
		t.Fatalf("global model may be overridden after fetching the author: %v", err)
	}
	cfg.Repos = []store.RepoConfig{{Name: "o/r", Model: "typo/repo"}}
	if err := ValidatePRRequest(cfg, req); !errors.Is(err, ErrUsage) {
		t.Fatalf("invalid repo model: %v", err)
	}
	req.Model = "magpie/model"
	if err := ValidatePRRequest(cfg, req); err != nil {
		t.Fatalf("valid flag overrides repo model: %v", err)
	}
}

func withMarkPostedHooks(t *testing.T, hook func(db *store.DB, id string, record store.PostRecord) error) {
	t.Helper()
	oldHook := markDraftPosted
	oldDelay := markPostedRetryDelay
	markDraftPosted = hook
	markPostedRetryDelay = time.Millisecond
	t.Cleanup(func() {
		markDraftPosted = oldHook
		markPostedRetryDelay = oldDelay
	})
}

func TestPostMarkDraftPostedRetriesThenSucceeds(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	attempts := 0
	withMarkPostedHooks(t, func(db *store.DB, id string, record store.PostRecord) error {
		attempts++
		if attempts < 3 {
			return errors.New("injected mark failure")
		}
		return db.MarkDraftPosted(id, record)
	})
	result, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes)
	if err != nil {
		t.Fatal(err)
	}
	if result.ReviewID != 123 || attempts != 3 {
		t.Fatalf("result %#v attempts %d", result, attempts)
	}
	loaded, err := db.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Status != store.DraftPosted {
		t.Fatalf("status %q", loaded.Status)
	}
}

func TestPostMarkDraftPostedFailureKeepsClaim(t *testing.T) {
	head := strings.Repeat("a", 40)
	ts := newPostTestServer(t, head, "open")
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, []finding.Finding{postTestFinding()})
	attempts := 0
	withMarkPostedHooks(t, func(*store.DB, string, store.PostRecord) error {
		attempts++
		return errors.New("injected mark failure")
	})
	_, err := Post(context.Background(), postDeps(db, ts), d.ID, nil, confirmYes)
	if err == nil || !strings.Contains(err.Error(), "review was posted at https://example.test/review/123") {
		t.Fatalf("error %v", err)
	}
	if attempts != 4 {
		t.Fatalf("attempts %d, want initial try plus 3 retries", attempts)
	}
	if _, _, claimErr := db.ClaimDraft(d.ID); !errors.Is(claimErr, store.ErrDraftBusy) {
		t.Fatalf("claim was released after mark failure: %v", claimErr)
	}
	_, posts := ts.counts()
	if posts != 1 {
		t.Fatalf("posts %d", posts)
	}
}
