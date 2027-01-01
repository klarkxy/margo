package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/state"
	"github.com/klarkxy/margo/internal/store"
)

func savedReviewOwnerFixture(t *testing.T, db testLedger, publisher int64) store.Draft {
	t.Helper()
	d := savePostTestDraft(t, db, nil)
	_, token, err := db.ClaimDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	intent, err := db.BeginPublish(d.ID, token, store.PublishIntent{Verdict: "approved"})
	if err != nil {
		t.Fatal(err)
	}
	rec := store.PostRecord{PublishID: intent.ID, ReviewID: 123, HTMLURL: "https://example.test/review/123",
		PostedAt: time.Now(), PublisherID: publisher, Verdict: intent.Verdict}
	if err := db.FinishPublish(d.ID, token, rec, nil, true); err != nil {
		t.Fatal(err)
	}
	if err := db.ReleaseDraft(d.ID, token); err != nil {
		t.Fatal(err)
	}
	saved, err := db.LoadDraft(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	return saved
}

func TestSavedReviewOwnerVerification(t *testing.T) {
	for _, mode := range []string{"legacy", "renamed", "foreign", "missing", "wrong review", "wrong head", "part", "pending", "wrong marker", "no author", "missing numeric identity", "app", "foreign app", "unavailable", "rate limited", "wrong account no effects"} {
		t.Run(mode, func(t *testing.T) {
			db := openPostTestDB(t)
			var publisher int64
			if mode == "missing numeric identity" {
				publisher = 11
			}
			if mode == "wrong account no effects" {
				publisher = 22
			}
			d := savedReviewOwnerFixture(t, db, publisher)
			var writes, lists, checks atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /user":
					switch mode {
					case "missing numeric identity":
						fmt.Fprint(w, `{"login":"Alice"}`)
					case "app", "foreign app":
						http.Error(w, "installation", http.StatusForbidden)
					case "rate limited":
						http.Error(w, "rate limited", http.StatusTooManyRequests)
					case "unavailable":
						http.Error(w, "unavailable", http.StatusNotFound)
					default:
						fmt.Fprint(w, `{"login":"Alice","id":11}`)
					}
				case "GET /repos/o/r/pulls/7/reviews":
					lists.Add(1)
					review := gh.PullReview{ID: 123, NodeID: "review123", Body: publishMarker(d.PublishIntent.ID), CommitID: d.HeadSHA,
						State: "COMMENTED", SubmittedAt: d.Posted.PostedAt, User: gh.Identity{Login: "alice", ID: 11}}
					switch mode {
					case "legacy", "missing numeric identity":
						review.User.ID = 0
					case "renamed":
						review.User.Login = "old-login"
					case "foreign":
						review.User.ID = 22
					case "missing":
						fmt.Fprint(w, "[]")
						return
					case "wrong review":
						review.ID = 124
					case "wrong head":
						review.CommitID = "other"
					case "part":
						review.Body = publishPartMarker(d.PublishIntent.ID)
					case "pending":
						review.State = "PENDING"
						review.SubmittedAt = time.Time{}
					case "wrong marker":
						review.Body = publishMarker("other")
					case "no author":
						review.User = gh.Identity{}
					}
					if err := json.NewEncoder(w).Encode([]gh.PullReview{review}); err != nil {
						t.Error(err)
					}
				case "POST /graphql":
					checks.Add(1)
					var body struct {
						Query     string
						Variables struct{ ID string }
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !strings.Contains(body.Query, "viewerDidAuthor") || body.Variables.ID != "review123" {
						t.Errorf("authorship query: %+v %v", body, err)
					}
					fmt.Fprintf(w, `{"data":{"node":{"viewerDidAuthor":%t}}}`, mode == "app")
				case "GET /repos/o/r/labels":
					fmt.Fprint(w, `[{"name":"reviewed"}]`)
				case "GET /repos/o/r/issues/7/labels":
					fmt.Fprint(w, "[]")
				case "POST /repos/o/r/issues/7/labels":
					writes.Add(1)
					fmt.Fprint(w, "[]")
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			deps := Deps{Ledger: db, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}}
			if mode != "wrong account no effects" {
				deps.Config.Labels.Approved = "reviewed"
			}
			res, err := Reconcile(t.Context(), deps, d.ID, d.PublishIntent.ID)
			after, loadErr := db.LoadDraft(d.ID)
			if loadErr != nil || after.Posting || after.Posted == nil || res.ReviewID != 123 || res.HTMLURL != d.Posted.HTMLURL {
				t.Fatalf("lost receipt: %+v %v %v", res, loadErr, err)
			}
			if mode == "legacy" || mode == "renamed" || mode == "app" {
				if err != nil || !res.Reconciled || after.PublishIntent != nil || writes.Load() != 1 {
					t.Fatalf("verified owner blocked: %+v writes=%d err=%v", res, writes.Load(), err)
				}
			} else if !errors.Is(err, store.ErrPublishPending) || !strings.Contains(err.Error(), "original publishing account") ||
				res.Reconciled || after.PublishIntent == nil || after.PublishIntent.ID != d.PublishIntent.ID || writes.Load() != 0 {
				t.Fatalf("unproven owner: %+v writes=%d err=%v", res, writes.Load(), err)
			}
			if (mode == "app" || mode == "foreign app") != (checks.Load() == 1) {
				t.Fatalf("viewerDidAuthor calls=%d", checks.Load())
			}
			if (mode == "unavailable" || mode == "rate limited" || mode == "wrong account no effects") && lists.Load() != 0 {
				t.Fatal("bypassed account failure")
			}
		})
	}
}

func TestReconcileBindsVerifiedCredentialThroughLabelWrite(t *testing.T) {
	db := openPostTestDB(t)
	d := savedReviewOwnerFixture(t, db, 11)
	var client *gh.Client
	var users, writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /user":
			if users.Add(1) == 1 {
				fmt.Fprint(w, `{"id":11,"login":"alice"}`)
				return
			}
			http.Error(w, "refresh", http.StatusUnauthorized)
		case "GET /repos/o/r/labels":
			fmt.Fprint(w, `[{"name":"reviewed"}]`)
		case "GET /repos/o/r/issues/7/labels":
			// Another read on this client rotates the credential after
			// authorization and immediately before the label mutation.
			if _, err := client.CurrentUser(t.Context()); err == nil {
				t.Error("expected simulated refresh")
			}
			fmt.Fprint(w, "[]")
		case "POST /repos/o/r/issues/7/labels":
			writes.Add(1)
			fmt.Fprint(w, "[]")
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client = &gh.Client{BaseURL: server.URL, HTTP: server.Client(), Token: "test-one", TokenFunc: func(context.Context) (string, error) { return "test-two", nil }}
	deps := Deps{Ledger: db, GitHub: client}
	deps.Config.Labels.Approved = "reviewed"
	result, err := Reconcile(t.Context(), deps, d.ID, d.PublishIntent.ID)
	got, loadErr := db.LoadDraft(d.ID)
	if !errors.Is(err, store.ErrPublishPending) || result.Reconciled || result.ReviewID != 123 || users.Load() != 2 || writes.Load() != 0 ||
		loadErr != nil || got.PublishIntent == nil || got.PublishIntent.LabelsSynced {
		t.Fatalf("rotation escaped verification: result=%+v users=%d writes=%d error=%v", result, users.Load(), writes.Load(), err)
	}
}

func TestVerifiedLegacyReceiptSurvivesPendingEffects(t *testing.T) {
	st, err := state.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	reopen := func() bookLedger {
		t.Helper()
		b, err := state.OpenBook(st, nil)
		if err != nil {
			t.Fatal(err)
		}
		return bookLedger{b}
	}
	db := reopen()
	d := savedReviewOwnerFixture(t, db, 0)
	id := d.PublishIntent.ID
	doc, ok, err := st.LoadPR(state.NewPRKey("o", "r", 7))
	if err != nil || !ok || len(doc.Drafts) != 1 {
		t.Fatalf("legacy fixture: %v %v", ok, err)
	}
	doc.Drafts[0].Posted.PublishID = ""
	if err := st.SavePR(doc); err != nil {
		t.Fatal(err)
	}
	var lists, labels, writes atomic.Int32
	var viewer atomic.Int64
	viewer.Store(11)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /user":
			fmt.Fprintf(w, `{"login":"alice","id":%d}`, viewer.Load())
		case "GET /repos/o/r/pulls/7/reviews":
			if lists.Add(1) > 1 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprintf(w, `[{"id":123,"user":{"id":11,"login":"alice"},"state":"COMMENTED","commit_id":%q,"submitted_at":"2026-01-03T03:04:05Z","body":%q}]`, d.HeadSHA, publishMarker(id))
		case "GET /repos/o/r/labels":
			if labels.Add(1) == 1 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `[{"name":"reviewed"}]`)
		case "GET /repos/o/r/issues/7/labels":
			fmt.Fprint(w, "[]")
		case "POST /repos/o/r/issues/7/labels":
			writes.Add(1)
			fmt.Fprint(w, "[]")
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	deps := Deps{Ledger: reopen(), GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}}
	deps.Config.Labels.Approved = "reviewed"
	if res, err := Reconcile(t.Context(), deps, d.ID, id); !errors.Is(err, store.ErrPublishPending) || res.ReviewID != 123 || res.Reconciled {
		t.Fatalf("missing pending receipt: %+v %v", res, err)
	}
	db = reopen()
	saved, err := db.LoadDraft(d.ID)
	if err != nil || saved.Posted == nil || saved.Posted.PublisherID != 11 || saved.Posted.PublishID != id ||
		saved.PublishIntent == nil || saved.PublishIntent.ID != id || saved.PublishIntent.LabelsSynced || saved.Posting {
		t.Fatalf("owner not persisted: %+v intent=%+v err=%v", saved.Posted, saved.PublishIntent, err)
	}
	deps.Ledger = db
	viewer.Store(22)
	if _, err := Reconcile(t.Context(), deps, d.ID, id); !errors.Is(err, store.ErrPublishPending) || writes.Load() != 0 || labels.Load() != 1 {
		t.Fatalf("foreign publisher reached label sync: %v", err)
	}
	viewer.Store(11)
	res, err := Reconcile(t.Context(), deps, d.ID, id)
	saved, readErr := reopen().LoadDraft(d.ID)
	if err != nil || readErr != nil || !res.Reconciled || res.ReviewID != 123 || lists.Load() != 1 || writes.Load() != 1 ||
		saved.PublishIntent != nil || saved.Posted == nil || saved.Posted.PublisherID != 11 || saved.Posted.PublishID != id {
		t.Fatalf("recovery: %+v %v, receipt=%+v lists=%d writes=%d", res, err, saved.Posted, lists.Load(), writes.Load())
	}
}

func TestReviewReceiptRecordsPublisherWithoutInlineComments(t *testing.T) {
	db := openPostTestDB(t)
	d := savePostTestDraft(t, db, nil)
	var posts, labels atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /user":
			fmt.Fprint(w, `{"login":"other","id":22}`)
		case "GET /repos/o/r/pulls/7":
			fmt.Fprintf(w, `{"number":7,"base":{"repo":{"full_name":"o/r"}},"state":"open","head":{"sha":%q}}`, d.HeadSHA)
		case "POST /repos/o/r/pulls/7/reviews":
			posts.Add(1)
			fmt.Fprint(w, `{"id":123,"user":{"id":11,"login":"alice"},"submitted_at":"2026-01-01T00:00:00Z"}`)
		case "GET /repos/o/r/labels":
			labels.Add(1)
			http.Error(w, "failed", http.StatusServiceUnavailable)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	deps := Deps{Ledger: db, GitHub: &gh.Client{BaseURL: server.URL, HTTP: server.Client()}}
	deps.Config.Labels.Approved = "reviewed"
	if _, err := Post(t.Context(), deps, d.ID, nil, confirmYes); !errors.Is(err, store.ErrPublishPending) {
		t.Fatal(err)
	}
	saved, err := db.LoadDraft(d.ID)
	if err != nil || saved.Posted == nil || saved.Posted.PublisherID != 11 || saved.PublishIntent == nil {
		t.Fatalf("publisher not saved: %+v %v", saved.Posted, err)
	}
	res, err := Post(t.Context(), deps, d.ID, nil, nil)
	if !errors.Is(err, store.ErrPublishPending) || res.Reconciled || res.ReviewID != 123 || posts.Load() != 1 || labels.Load() != 1 {
		t.Fatalf("implicit recovery: %+v %v", res, err)
	}
}
