package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/finding"
	"github.com/klarkxy/margo/internal/store"
)

func TestPRKeyParseFormatLowercase(t *testing.T) {
	key := NewPRKey("Acme", "Acme.GitHub.io", 3)
	if key.Owner != "acme" || key.Repo != "acme.github.io" || key.Number != 3 {
		t.Errorf("NewPRKey did not lowercase: %#v", key)
	}
	if key.String() != "acme/acme.github.io#3" {
		t.Errorf("String() = %q", key.String())
	}
	if key.FullName() != "acme/acme.github.io" {
		t.Errorf("FullName() = %q", key.FullName())
	}
	parsed, err := ParsePRKey("Acme/Acme.github.io#3")
	if err != nil {
		t.Fatal(err)
	}
	if parsed != key {
		t.Errorf("ParsePRKey = %#v, want %#v", parsed, key)
	}
	for _, bad := range []string{
		"", "o", "o/r", "o/r#", "o/r#x", "o/r#0", "o/r#-1", "/r#1", "o/#1", "o/r/x#1", "o/r#1x",
		"o~1/r#1", "o/r~1#1", "../r#1", "o/..#1", "./r#1", "o/.#1", "o/a..b#1",
		`o\x/r#1`, `o/r\x#1`, "o x/r#1", "o/r\tx#1", "o/r:1#1", "o/r*#1", "o/r?#1", "o/r<1#1", "o/r>1#1", "o/r|1#1", `o/r"1#1`, "o/r\x00#1",
	} {
		if _, err := ParsePRKey(bad); err == nil {
			t.Errorf("ParsePRKey(%q) did not fail", bad)
		}
	}
	if got, err := ParsePRKey("Org/.github#4"); err != nil || got != NewPRKey("org", ".github", 4) {
		t.Errorf("ParsePRKey(.github) = %#v, %v", got, err)
	}
}

func TestValidatePRKeyAndWriteFileAtomicValidation(t *testing.T) {
	s := openTestStore(t)
	for _, bad := range []PRKey{
		{Owner: "", Repo: "r", Number: 1},
		{Owner: "o", Repo: "", Number: 1},
		{Owner: "O", Repo: "r", Number: 1},
		{Owner: "o", Repo: "R", Number: 1},
		{Owner: "o", Repo: "r", Number: 0},
		{Owner: "o", Repo: "r", Number: -2},
		{Owner: "..", Repo: "r", Number: 1},
		{Owner: "o", Repo: "a~b", Number: 1},
	} {
		if err := ValidatePRKey(bad); err == nil {
			t.Errorf("ValidatePRKey(%#v) did not fail", bad)
		}
		if _, _, err := s.LoadPR(bad); err == nil {
			t.Errorf("LoadPR(%#v) did not fail", bad)
		}
	}
	for _, badName := range []string{"", ".", "..", "a/b.json", `a\b.json`, "../escape.json", "foo..bar.json", "bad:name.json", "bad\x00.json"} {
		if err := s.WriteFileAtomic(badName, []byte("x")); err == nil {
			t.Errorf("WriteFileAtomic(%q) did not fail", badName)
		}
	}
	if err := s.WriteFileAtomic("provenance.json", []byte("{}\n")); err != nil {
		t.Fatalf("WriteFileAtomic valid name failed: %v", err)
	}
}

func TestPRKeyJSONTextForm(t *testing.T) {
	key := NewPRKey("Owner", "Repo", 42)
	data, err := json.Marshal(struct {
		PR PRKey `json:"pr"`
	}{PR: key})
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"pr":"owner/repo#42"}` {
		t.Fatalf("marshal = %s", data)
	}
	var decoded struct {
		PR PRKey `json:"pr"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.PR != key {
		t.Fatalf("unmarshal = %#v, want %#v", decoded.PR, key)
	}
}

func TestPRFileName(t *testing.T) {
	key := NewPRKey("Acme", "acme.github.io", 3)
	if got := key.fileName(); got != "acme~acme.github.io~3.json" {
		t.Errorf("fileName = %q", got)
	}
}

func TestUsageTotal(t *testing.T) {
	u := Usage{
		UncachedInput: 1000,
		CacheRead:     2000,
		CacheWrite:    300,
		Output:        400,
		Reasoning:     999,
	}
	if got := u.Total(); got != 3700 {
		t.Fatalf("Total() = %d, want 3700", got)
	}
	if got := (Usage{}).Total(); got != 0 {
		t.Fatalf("zero Total() = %d, want 0", got)
	}
}

func openTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestOpenEmptyDirWritesFormat(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if s.Dir() != dir {
		t.Errorf("Dir() = %q", s.Dir())
	}
	data, err := os.ReadFile(filepath.Join(dir, "format.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"format": 1`) {
		t.Errorf("format.json = %q", data)
	}
	if _, err := Open(dir); err != nil {
		t.Fatal(err)
	}
}

func TestOpenUnsupportedFormat(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "format.json"), []byte(`{"format": 2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Open(dir)
	if !errors.Is(err, ErrUnsupportedFormat) {
		t.Errorf("err = %v, want ErrUnsupportedFormat", err)
	}
}

func TestOpenUnknownLayout(t *testing.T) {
	for _, sub := range []string{"prs", "attempts"} {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
		_, err := Open(dir)
		if !errors.Is(err, ErrUnknownLayout) {
			t.Errorf("%s: err = %v, want ErrUnknownLayout", sub, err)
		}
	}
}

func testDraft(id string, createdAt time.Time) store.Draft {
	return store.Draft{
		ID:         id,
		Owner:      "Acme",
		Repo:       "acme.github.io",
		Number:     3,
		Title:      "title",
		Status:     store.DraftPosted,
		CreatedAt:  createdAt,
		Findings:   []finding.Finding{{ID: "f-1", Kind: finding.KindBug, Severity: finding.SeverityError, Path: "x.go", Title: "t", Scenario: "s", Status: "open"}},
		RetryDrops: []string{},
		Posted: &store.PostRecord{
			ReviewID: 42,
			HTMLURL:  "https://github.test/acme/acme.github.io/pull/3#review-42",
			PostedAt: createdAt.Add(time.Hour),
		},
		PublishIntent: &store.PublishIntent{ID: "pub-1", Rechecks: []finding.Recheck{}},
	}
}

func testDoc() PRDoc {
	key := NewPRKey("Acme", "acme.github.io", 3)
	createdAt := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	return PRDoc{
		Key:    key,
		Repo:   key.FullName(),
		Number: key.Number,
		Request: &Request{
			Params:      ReviewParams{Model: "m", Effort: "high", Full: true, Intensity: "medium", FSBackend: "git-tree"},
			RequestedAt: createdAt,
			Via:         "legacy",
		},
		Drafts: []store.Draft{testDraft("acme.github.io-3-aaaaaaa-1", createdAt)},
		Findings: []FindingEntry{{
			PRFinding: store.PRFinding{
				Repo:            "acme/acme.github.io",
				Number:          3,
				Finding:         finding.Finding{ID: "f-1", Kind: finding.KindBug, Severity: finding.SeverityWarning, Path: "x.go", Title: "t", Scenario: "s", Status: "open"},
				Status:          store.PRFindingOpen,
				CommentID:       100,
				PostedDraftID:   "acme.github.io-3-aaaaaaa-1",
				LastCheckedHead: "aaaaaaa",
			},
			UpdatedAt:    createdAt,
			LastReviewID: 7,
		}},
	}
}

func TestSaveLoadPRRoundtrip(t *testing.T) {
	s := openTestStore(t)
	doc := testDoc()
	if err := s.SavePR(doc); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Dir(), "prs", "acme~acme.github.io~3.json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("PR file missing: %v", err)
	}
	loaded, found, err := s.LoadPR(doc.Key)
	if err != nil || !found {
		t.Fatalf("LoadPR found=%v err=%v", found, err)
	}
	if loaded.Key != doc.Key {
		t.Errorf("key = %#v", loaded.Key)
	}
	if len(loaded.Drafts) != 1 {
		t.Fatalf("drafts = %d", len(loaded.Drafts))
	}
	draft := loaded.Drafts[0]
	if draft.ID != "acme.github.io-3-aaaaaaa-1" || draft.Status != store.DraftPosted {
		t.Errorf("draft = %#v", draft)
	}
	if draft.Owner != "Acme" || draft.Repo != "acme.github.io" {
		t.Errorf("draft owner/repo casing lost: %q %q", draft.Owner, draft.Repo)
	}
	if draft.PublishIntent == nil || draft.PublishIntent.ID != "pub-1" {
		t.Errorf("publish intent = %#v", draft.PublishIntent)
	}
	if draft.Posted == nil || draft.Posted.ReviewID != 42 {
		t.Errorf("posted = %#v", draft.Posted)
	}
	if !draft.CreatedAt.Equal(doc.Drafts[0].CreatedAt) {
		t.Errorf("created at = %v, want %v", draft.CreatedAt, doc.Drafts[0].CreatedAt)
	}
	if len(loaded.Findings) != 1 {
		t.Fatalf("findings = %d", len(loaded.Findings))
	}
	entry := loaded.Findings[0]
	if entry.Finding.ID != "f-1" || entry.Status != store.PRFindingOpen || entry.CommentID != 100 || entry.LastReviewID != 7 || entry.LastCheckedHead != "aaaaaaa" {
		t.Errorf("finding = %#v", entry)
	}
	if !entry.UpdatedAt.Equal(doc.Findings[0].UpdatedAt) {
		t.Errorf("updated at = %v, want %v", entry.UpdatedAt, doc.Findings[0].UpdatedAt)
	}
	if loaded.Request == nil || loaded.Request.Via != "legacy" || loaded.Request.Params.Model != "m" || !loaded.Request.Params.Full || loaded.Request.Params.FSBackend != "git-tree" {
		t.Errorf("request = %#v", loaded.Request)
	}
	rawPR, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawPR), `"fs_backend": "git-tree"`) {
		t.Errorf("saved PR JSON missing fs_backend:\n%s", rawPR)
	}

	docs, report, err := s.LoadPRs()
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || report.Files != 1 {
		t.Fatalf("LoadPRs docs=%d files=%d", len(docs), report.Files)
	}

	if _, found, err := s.LoadPR(NewPRKey("o", "r", 99)); err != nil || found {
		t.Errorf("missing PR found=%v err=%v", found, err)
	}
}

func TestSavePREmptyDocWritesEmptySlices(t *testing.T) {
	s := openTestStore(t)
	key := NewPRKey("o", "r", 1)
	doc := PRDoc{Key: key, Repo: key.FullName(), Number: 1}
	if err := s.SavePR(doc); err != nil {
		t.Fatal(err)
	}
	if doc.Drafts != nil || doc.Findings != nil {
		t.Errorf("SavePR mutated the caller's doc: %#v", doc)
	}
	data, err := os.ReadFile(filepath.Join(s.Dir(), "prs", "o~r~1.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"drafts": []`, `"findings": []`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("file missing %s:\n%s", want, data)
		}
	}
	if strings.Contains(string(data), "null") {
		t.Errorf("file contains null:\n%s", data)
	}
}

func TestOpenRemovesLeftoverTempFiles(t *testing.T) {
	dir := t.TempDir()
	if _, err := Open(dir); err != nil {
		t.Fatal(err)
	}
	prs := filepath.Join(dir, "prs")
	if err := os.MkdirAll(prs, 0o700); err != nil {
		t.Fatal(err)
	}
	temps := []string{
		filepath.Join(dir, ".format.json-123.tmp"),
		filepath.Join(dir, ".settings.json-456.tmp"),
		filepath.Join(prs, ".o~r~1.json-789.tmp"),
	}
	for _, path := range temps {
		if err := os.WriteFile(path, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	decoys := []string{
		filepath.Join(dir, "regular.tmp"),
		filepath.Join(dir, ".hidden.txt"),
		filepath.Join(dir, "format.json"),
	}
	for _, path := range decoys[:2] {
		if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := Open(dir); err != nil {
		t.Fatal(err)
	}
	for _, path := range temps {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("temp file %s survived Open", path)
		}
	}
	for _, path := range decoys {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("decoy %s removed: %v", path, err)
		}
	}
}

func TestSavePRRejectsMismatch(t *testing.T) {
	s := openTestStore(t)
	key := NewPRKey("o", "r", 1)
	for _, doc := range []PRDoc{
		{Key: key, Repo: "o/other", Number: 1},
		{Key: key, Repo: "o/r", Number: 2},
		{Key: PRKey{Owner: "O", Repo: "r", Number: 1}, Repo: "O/r", Number: 1},
		{Key: PRKey{Owner: "o", Repo: "R", Number: 1}, Repo: "o/R", Number: 1},
	} {
		if err := s.SavePR(doc); err == nil {
			t.Errorf("SavePR(%#v) did not fail", doc)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(s.Dir(), "prs")); err == nil && len(entries) != 0 {
		t.Errorf("rejected saves left %d files", len(entries))
	}
}

func TestLoadPRsCorruptFile(t *testing.T) {
	s := openTestStore(t)
	if err := s.SavePR(testDoc()); err != nil {
		t.Fatal(err)
	}
	prs := filepath.Join(s.Dir(), "prs")
	if err := os.WriteFile(filepath.Join(prs, "o~r~1.json"), []byte(`{"repo":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.LoadPRs(); err == nil {
		t.Error("LoadPRs did not fail on a corrupt file")
	}
	if err := os.Remove(filepath.Join(prs, "o~r~1.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prs, "o~r~1.json"), []byte(`{"repo":"o/r","number":2,"drafts":[],"findings":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.LoadPRs(); err == nil {
		t.Error("LoadPRs did not fail on a misnamed file")
	}
	if _, _, err := s.LoadPR(NewPRKey("o", "r", 1)); err == nil {
		t.Error("LoadPR did not fail on a misnamed file")
	}
	if err := os.Remove(filepath.Join(prs, "o~r~1.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prs, "o~r~0.json"), []byte(`{"repo":"o/r","number":0,"drafts":[],"findings":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.LoadPRs(); err == nil {
		t.Error("LoadPRs did not fail on number=0")
	}
	if err := os.Remove(filepath.Join(prs, "o~r~0.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prs, "o~r~1.json"), []byte(`{"repo":"O/r","number":1,"drafts":[],"findings":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.LoadPRs(); err == nil {
		t.Error("LoadPRs did not fail on non-lowercase repo")
	}
}

func TestNoTempFilesAfterSaves(t *testing.T) {
	s := openTestStore(t)
	for i := 1; i <= 3; i++ {
		doc := testDoc()
		doc.Key = NewPRKey("o", "r", i)
		doc.Repo = doc.Key.FullName()
		doc.Number = i
		if err := s.SavePR(doc); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SaveSettings(Settings{Paused: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveWatchCache(WatchCache{OwnerWatch: map[string]store.OwnerWatchSnapshot{"o": {Private: []string{"o/r"}}}}); err != nil {
		t.Fatal(err)
	}
	var temps []string
	err := filepath.Walk(s.Dir(), func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && strings.HasSuffix(info.Name(), ".tmp") {
			temps = append(temps, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(temps) != 0 {
		t.Errorf("temp files left behind: %v", temps)
	}
	settings, err := s.LoadSettings()
	if err != nil || !settings.Paused {
		t.Errorf("settings = %#v err=%v", settings, err)
	}
	cache, err := s.LoadWatchCache()
	if err != nil || len(cache.OwnerWatch) != 1 || cache.OwnerWatch["o"].Private[0] != "o/r" {
		t.Errorf("watch cache = %#v err=%v", cache, err)
	}
}

func TestSettingsAndWatchCacheMissingAreZero(t *testing.T) {
	s := openTestStore(t)
	settings, err := s.LoadSettings()
	if err != nil || settings != (Settings{}) {
		t.Errorf("settings = %#v err=%v", settings, err)
	}
	cache, err := s.LoadWatchCache()
	if err != nil || cache.OwnerWatch != nil {
		t.Errorf("watch cache = %#v err=%v", cache, err)
	}
}

func attemptEvent(id string, at time.Time) AttemptEvent {
	return AttemptEvent{Ev: EvStarted, ID: id, At: at, PR: "o/r#1", Head: "aaaaaaa", Trigger: "watch"}
}

func TestAppendScanAttemptsAcrossMonths(t *testing.T) {
	s := openTestStore(t)
	jan1 := attemptEvent("a", time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC))
	jan2 := attemptEvent("b", time.Date(2024, 1, 20, 10, 0, 0, 0, time.UTC))
	feb := attemptEvent("c", time.Date(2024, 2, 15, 10, 0, 0, 0, time.UTC))
	for _, ev := range []AttemptEvent{jan1, feb, jan2} {
		if err := s.AppendAttempt(ev); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"2024-01.jsonl", "2024-02.jsonl"} {
		if _, err := os.Stat(filepath.Join(s.Dir(), "attempts", name)); err != nil {
			t.Errorf("shard %s missing: %v", name, err)
		}
	}
	var ids []string
	report, err := s.ScanAttempts(func(ev AttemptEvent) error {
		ids = append(ids, ev.ID)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ids, ",") != "a,b,c" {
		t.Errorf("scan order = %v", ids)
	}
	if report.Files != 2 || report.Events != 3 || len(report.Skipped) != 0 {
		t.Errorf("report = %#v", report)
	}
}

func TestScanAttemptsTruncatedLastLine(t *testing.T) {
	s := openTestStore(t)
	at := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	if err := s.AppendAttempt(attemptEvent("a", at)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Dir(), "attempts", "2024-01.jsonl")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString(`{"ev":"star`); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	var events int
	report, err := s.ScanAttempts(func(AttemptEvent) error { events++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if events != 1 || len(report.Skipped) != 1 {
		t.Fatalf("events=%d skipped=%v", events, report.Skipped)
	}
	if report.Skipped[0].File != "2024-01.jsonl" || report.Skipped[0].Line != 2 {
		t.Errorf("skipped = %#v", report.Skipped[0])
	}
	if err := s.AppendAttempt(attemptEvent("b", at)); err != nil {
		t.Fatal(err)
	}
	var ids []string
	report, err = s.ScanAttempts(func(ev AttemptEvent) error { ids = append(ids, ev.ID); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ids, ",") != "a,b" {
		t.Errorf("ids = %v", ids)
	}
	if len(report.Skipped) != 1 {
		t.Errorf("skipped = %v", report.Skipped)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), `{"ev":"star{`) {
		t.Errorf("truncated line was not terminated before appending:\n%s", data)
	}
}

func TestScanAttemptsCorruptMiddleLine(t *testing.T) {
	s := openTestStore(t)
	at := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	if err := s.AppendAttempt(attemptEvent("a", at)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Dir(), "attempts", "2024-01.jsonl")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("not json\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendAttempt(attemptEvent("b", at)); err != nil {
		t.Fatal(err)
	}
	var ids []string
	report, err := s.ScanAttempts(func(ev AttemptEvent) error { ids = append(ids, ev.ID); return nil })
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ids, ",") != "a,b" {
		t.Errorf("ids = %v", ids)
	}
	if len(report.Skipped) != 1 || report.Skipped[0].Line != 2 {
		t.Errorf("skipped = %#v", report.Skipped)
	}
}

func TestScanAttemptsFnErrorAborts(t *testing.T) {
	s := openTestStore(t)
	at := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	for _, id := range []string{"a", "b"} {
		if err := s.AppendAttempt(attemptEvent(id, at)); err != nil {
			t.Fatal(err)
		}
	}
	boom := errors.New("boom")
	if _, err := s.ScanAttempts(func(AttemptEvent) error { return boom }); !errors.Is(err, boom) {
		t.Errorf("err = %v, want boom", err)
	}
}

func TestAppendAttemptValidation(t *testing.T) {
	s := openTestStore(t)
	at := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	if err := s.AppendAttempt(AttemptEvent{ID: "x", At: at}); err == nil {
		t.Error("empty ev accepted")
	}
	if err := s.AppendAttempt(AttemptEvent{Ev: EvStarted, At: at}); err == nil {
		t.Error("empty id accepted")
	}
	if err := s.AppendAttempt(AttemptEvent{Ev: EvStarted, ID: "x"}); err == nil {
		t.Error("zero At accepted")
	}
}

func TestScanAttemptsSkipsBlankLines(t *testing.T) {
	s := openTestStore(t)
	at := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	if err := s.AppendAttempt(attemptEvent("a", at)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Dir(), "attempts", "2024-01.jsonl")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteString("\n   \r\n"); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.AppendAttempt(attemptEvent("b", at)); err != nil {
		t.Fatal(err)
	}
	var ids []string
	report, err := s.ScanAttempts(func(ev AttemptEvent) error {
		ids = append(ids, ev.ID)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(ids, ",") != "a,b" || len(report.Skipped) != 0 {
		t.Fatalf("ids=%v skipped=%v", ids, report.Skipped)
	}
}

func TestRenameFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	dst := filepath.Join(dir, "dst.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RenameFile(src, dst); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("src still exists: %v", err)
	}
	data, err := os.ReadFile(dst)
	if err != nil || string(data) != "hello" {
		t.Fatalf("dst = %q, %v", data, err)
	}
}

func TestRenameFileDirectory(t *testing.T) {
	dir := t.TempDir()
	srcDir := filepath.Join(dir, "clone-tmp")
	dstDir := filepath.Join(dir, "repo")
	nested := filepath.Join(srcDir, "sub", "file.txt")
	if err := os.MkdirAll(filepath.Dir(nested), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nested, []byte("cloned"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RenameFile(srcDir, dstDir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(srcDir); !os.IsNotExist(err) {
		t.Fatalf("srcDir still exists: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dstDir, "sub", "file.txt"))
	if err != nil || string(data) != "cloned" {
		t.Fatalf("dstDir nested file = %q, %v", data, err)
	}
}

func TestConcurrentSaveAndAppend(t *testing.T) {
	s := openTestStore(t)
	at := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	var wg sync.WaitGroup
	errs := make(chan error, 200)
	for g := 0; g < 4; g++ {
		wg.Add(2)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				number := g*25 + i + 1
				key := NewPRKey("o", "r", number)
				doc := PRDoc{Key: key, Repo: key.FullName(), Number: number, Drafts: []store.Draft{}, Findings: []FindingEntry{}}
				if err := s.SavePR(doc); err != nil {
					errs <- err
				}
			}
		}(g)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				if err := s.AppendAttempt(attemptEvent(fmt.Sprintf("g%d-%d", g, i), at)); err != nil {
					errs <- err
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	docs, report, err := s.LoadPRs()
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 100 || report.Files != 100 {
		t.Errorf("docs=%d files=%d", len(docs), report.Files)
	}
	var events int
	scan, err := s.ScanAttempts(func(AttemptEvent) error { events++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if events != 100 || len(scan.Skipped) != 0 {
		t.Errorf("events=%d skipped=%v", events, scan.Skipped)
	}
	lines, err := os.ReadFile(filepath.Join(s.Dir(), "attempts", "2024-01.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Count(strings.TrimRight(string(lines), "\n"), "\n") + 1; got != 100 {
		t.Errorf("lines = %d, want 100 intact lines", got)
	}
}

func TestValidRequestID(t *testing.T) {
	const id = "0000000000001aaaaaaaaaaaaaaaa"
	if !ValidRequestID(id) || ValidAttemptID(id) {
		t.Fatal("request ID not distinguished from attempt ID")
	}
	for _, invalid := range []string{"", "legacy-1", id[:21], id[:28], id + "a", id[:28] + "G", id[:28] + "/"} {
		if ValidRequestID(invalid) {
			t.Errorf("accepted request ID %q", invalid)
		}
	}
}

func TestValidAttemptID(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want bool
	}{
		{"0000000000001aaaaaaaa", true},
		{"legacy-12", true},
		{"legacy-0", true},
		{"legacy-", false},
		{"legacy--1", false},
		{"legacy-01x", false},
		{"", false},
		{"0000000000001aaaaa", false},
		{"0000000000001aaaaag", false},
	} {
		if got := ValidAttemptID(tc.id); got != tc.want {
			t.Errorf("ValidAttemptID(%q)=%v want %v", tc.id, got, tc.want)
		}
	}
}
