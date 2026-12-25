package finding

import (
	"slices"
	"testing"
)

func TestDedupeSemanticCrossDirectionMergesNearbySameSymbolAndCause(t *testing.T) {
	c1 := Candidate{
		Kind:      KindBug,
		Severity:  SeverityWarning,
		Path:      "internal/config/load.go",
		StartLine: 42,
		EndLine:   44,
		Title:     "Nil pointer dereference when `parseConfig` returns nil",
		Scenario:  "Calling `parseConfig` on an empty file returns nil and the caller dereferences it without checking.",
		Evidence: []Ref{
			{Path: "internal/config/load.go", StartLine: 42, EndLine: 44, Note: "parseConfig returns nil on empty input"},
			{Path: "internal/config/caller.go", StartLine: 10, EndLine: 12, Note: "entrypoint passes empty path"},
		},
		Group: 1,
	}
	c2 := Candidate{
		Kind:      KindBug,
		Severity:  SeverityError,
		Path:      "internal/config/load.go",
		StartLine: 48,
		EndLine:   50,
		Title:     "`parseConfig` result is dereferenced without nil guard",
		Scenario:  "Missing nil check after `parseConfig` causes a panic on nil pointer dereference.",
		Evidence: []Ref{
			{Path: "internal/config/load.go", StartLine: 48, EndLine: 50, Note: "dereference without nil check"},
			{Path: "internal/config/load.go", StartLine: 42, EndLine: 44, Note: "parseConfig return site"},
		},
		Group: 2,
	}

	f1 := CandidateToFinding(c1)
	f2 := CandidateToFinding(c2)
	f1.Inline = true
	f2.Inline = true

	for _, in := range [][]Finding{{f1, f2}, {f2, f1}} {
		out := Dedupe(in)
		if len(out) != 1 {
			t.Fatalf("expected cross-direction nearby semantic duplicate to merge into 1, got %d: %#v", len(out), out)
		}
		got := out[0]
		if got.Severity != SeverityError || got.Title != f2.Title {
			t.Fatalf("expected higher-severity finding preserved, got %#v", got)
		}
		if got.StartLine != 48 || got.EndLine != 50 {
			t.Fatalf("expected non-overlapping anchor kept on winning finding (48-50), got %d-%d", got.StartLine, got.EndLine)
		}
		// Should merge unique evidence from both directions (caller.go:10-12 + load.go:42-44 + load.go:48-50).
		if len(got.Evidence) != 3 {
			t.Fatalf("expected 3 merged unique evidence refs, got %d: %#v", len(got.Evidence), got.Evidence)
		}
	}
}

func TestDedupeSemanticCrossDirectionPrefersRicherEvidenceOnEqualSeverity(t *testing.T) {
	sparse := CandidateToFinding(Candidate{
		Kind:      KindBug,
		Severity:  SeverityWarning,
		Path:      "pkg/cache/store.go",
		StartLine: 80,
		EndLine:   82,
		Title:     "Data race on `sessionCache` map in `PutSession`",
		Scenario:  "Concurrent write to `sessionCache` without mutex.",
		Evidence: []Ref{
			{Path: "pkg/cache/store.go", StartLine: 80, EndLine: 82, Note: "unsynchronized write"},
		},
		Group: 1,
	})
	rich := CandidateToFinding(Candidate{
		Kind:      KindBug,
		Severity:  SeverityWarning,
		Path:      "pkg/cache/store.go",
		StartLine: 86,
		EndLine:   88,
		Title:     "Concurrent map access on `sessionCache` causes data race",
		Scenario:  "`PutSession` mutates `sessionCache` without holding the lock.",
		Evidence: []Ref{
			{Path: "pkg/cache/store.go", StartLine: 86, EndLine: 88, Note: "map write without lock"},
			{Path: "pkg/cache/store.go", StartLine: 120, EndLine: 124, Note: "concurrent reader in GetSession"},
			{Path: "pkg/server/http.go", StartLine: 55, EndLine: 60, Note: "invoked concurrently per HTTP request"},
		},
		Group: 2,
	})
	sparse.Inline = true
	rich.Inline = true

	for _, in := range [][]Finding{{sparse, rich}, {rich, sparse}} {
		out := Dedupe(in)
		if len(out) != 1 {
			t.Fatalf("expected 1 merged finding, got %d: %#v", len(out), out)
		}
		if out[0].Title != rich.Title {
			t.Fatalf("expected richer-evidence finding to win equal-severity tie, got %q", out[0].Title)
		}
		if len(out[0].Evidence) != 4 {
			t.Fatalf("expected 4 merged unique evidence refs, got %d: %#v", len(out[0].Evidence), out[0].Evidence)
		}
	}
}

func TestDedupeSemanticCrossDirectionMultilingual(t *testing.T) {
	f1 := CandidateToFinding(Candidate{
		Kind:      KindBug,
		Severity:  SeverityError,
		Path:      "internal/server/webhook.go",
		StartLine: 100,
		EndLine:   104,
		Title:     "`handleWebhook` 并发写入 `clients` map 存在数据竞争",
		Scenario:  "多个请求同时调用 `handleWebhook` 读写 `clients` 未加锁。",
		Evidence:  []Ref{{Path: "internal/server/webhook.go", StartLine: 100, EndLine: 104, Note: "未加锁写入"}},
		Group:     1,
	})
	f2 := CandidateToFinding(Candidate{
		Kind:      KindBug,
		Severity:  SeverityWarning,
		Path:      "internal/server/webhook.go",
		StartLine: 108,
		EndLine:   111,
		Title:     "未加锁访问 `clients` 导致 `handleWebhook` 数据竞争",
		Scenario:  "并发回调期间 `clients` 缺少互斥锁保护。",
		Evidence:  []Ref{{Path: "internal/server/webhook.go", StartLine: 108, EndLine: 111, Note: "并发读取"}},
		Group:     2,
	})

	out := Dedupe([]Finding{f1, f2})
	if len(out) != 1 {
		t.Fatalf("expected Chinese cross-direction duplicate to merge, got %d: %#v", len(out), out)
	}
	if out[0].Severity != SeverityError || len(out[0].Evidence) != 2 {
		t.Fatalf("unexpected merged multilingual finding: %#v", out[0])
	}
}

func TestDedupeSemanticDoesNotCollapseDistinctBugsInSameFile(t *testing.T) {
	cases := []struct {
		name string
		a, b Finding
	}{
		{
			name: "distinct root causes on same function symbol",
			a: CandidateToFinding(Candidate{
				Kind:      KindBug,
				Severity:  SeverityError,
				Path:      "pkg/config/load.go",
				StartLine: 40,
				EndLine:   42,
				Title:     "`parseConfig` leaks file descriptor on JSON decode error",
				Scenario:  "The opened file is never closed when decoding fails.",
				Evidence:  []Ref{{Path: "pkg/config/load.go", StartLine: 40, EndLine: 42, Note: "open without defer Close"}},
				Group:     1,
			}),
			b: CandidateToFinding(Candidate{
				Kind:      KindBug,
				Severity:  SeverityWarning,
				Path:      "pkg/config/load.go",
				StartLine: 50,
				EndLine:   52,
				Title:     "`parseConfig` silently accepts negative retry counts",
				Scenario:  "Negative `max_retries` skips validation and disables backoff.",
				Evidence:  []Ref{{Path: "pkg/config/load.go", StartLine: 50, EndLine: 52, Note: "missing validation"}},
				Group:     2,
			}),
		},
		{
			name: "same direction intentionally emits two nearby non-overlapping findings",
			a: CandidateToFinding(Candidate{
				Kind:      KindBug,
				Severity:  SeverityError,
				Path:      "pkg/config/load.go",
				StartLine: 40,
				EndLine:   42,
				Title:     "Nil pointer dereference on `parseConfig` result in branch A",
				Scenario:  "`parseConfig` returns nil and branch A panics.",
				Group:     1,
			}),
			b: CandidateToFinding(Candidate{
				Kind:      KindBug,
				Severity:  SeverityError,
				Path:      "pkg/config/load.go",
				StartLine: 48,
				EndLine:   50,
				Title:     "Nil pointer dereference on `parseConfig` result in branch B",
				Scenario:  "`parseConfig` returns nil and branch B panics.",
				Group:     1,
			}),
		},
		{
			name: "too far apart beyond proximity window",
			a: CandidateToFinding(Candidate{
				Kind:      KindBug,
				Severity:  SeverityWarning,
				Path:      "pkg/config/load.go",
				StartLine: 20,
				EndLine:   22,
				Title:     "Nil pointer dereference on `parseConfig` result",
				Scenario:  "`parseConfig` returns nil without nil check.",
				Group:     1,
			}),
			b: CandidateToFinding(Candidate{
				Kind:      KindBug,
				Severity:  SeverityWarning,
				Path:      "pkg/config/load.go",
				StartLine: 90,
				EndLine:   92,
				Title:     "`parseConfig` result dereferenced without nil check",
				Scenario:  "Missing nil check after `parseConfig`.",
				Group:     2,
			}),
		},
		{
			name: "shared distant entrypoint evidence does not conflate distinct bugs",
			a: CandidateToFinding(Candidate{
				Kind:      KindBug,
				Severity:  SeverityWarning,
				Path:      "pkg/http/handler.go",
				StartLine: 40,
				EndLine:   42,
				Title:     "`parseHeader` panics on malformed input",
				Scenario:  "Slice index out of range when header has no colon.",
				Evidence: []Ref{
					{Path: "pkg/http/handler.go", StartLine: 10, EndLine: 12, Note: "ServeHTTP dispatches request"},
					{Path: "pkg/http/handler.go", StartLine: 40, EndLine: 42, Note: "parseHeader splits without check"},
				},
				Group: 1,
			}),
			b: CandidateToFinding(Candidate{
				Kind:      KindBug,
				Severity:  SeverityWarning,
				Path:      "pkg/http/handler.go",
				StartLine: 52,
				EndLine:   54,
				Title:     "`writeResponse` ignores flush error",
				Scenario:  "Failed write error is silently dropped.",
				Evidence: []Ref{
					{Path: "pkg/http/handler.go", StartLine: 10, EndLine: 12, Note: "ServeHTTP dispatches request"},
					{Path: "pkg/http/handler.go", StartLine: 52, EndLine: 54, Note: "writeResponse discards error"},
				},
				Group: 2,
			}),
		},
		{
			name: "different kind stays separate",
			a: CandidateToFinding(Candidate{
				Kind:      KindBug,
				Severity:  SeverityError,
				Path:      "pkg/auth/token.go",
				StartLine: 30,
				EndLine:   32,
				Title:     "`verifyToken` bypasses auth check on empty header",
				Scenario:  "Empty header returns early without auth check.",
				Group:     1,
			}),
			b: CandidateToFinding(Candidate{
				Kind:      KindSecurity,
				Severity:  SeverityError,
				Path:      "pkg/auth/token.go",
				StartLine: 33,
				EndLine:   35,
				Title:     "`verifyToken` allows auth bypass with empty header",
				Scenario:  "Missing authorization validation in `verifyToken`.",
				Group:     2,
			}),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := Dedupe([]Finding{tc.a, tc.b})
			if len(out) != 2 {
				t.Fatalf("distinct findings were falsely merged: %#v", out)
			}
		})
	}
}

func TestDedupeSemanticMutualAnchorEvidenceMerges(t *testing.T) {
	f1 := CandidateToFinding(Candidate{
		Kind:      KindBug,
		Severity:  SeverityWarning,
		Path:      "pkg/retry/loop.go",
		StartLine: 30,
		EndLine:   33,
		Title:     "Backoff timer resets on transient failure",
		Scenario:  "Resetting the attempt counter causes infinite retry on 503.",
		Evidence: []Ref{
			{Path: "pkg/retry/loop.go", StartLine: 30, EndLine: 33, Note: "counter reset"},
			{Path: "pkg/retry/loop.go", StartLine: 45, EndLine: 48, Note: "retry condition never terminates"},
		},
		Group: 1,
	})
	f2 := CandidateToFinding(Candidate{
		Kind:      KindBug,
		Severity:  SeverityError,
		Path:      "pkg/retry/loop.go",
		StartLine: 45,
		EndLine:   48,
		Title:     "Retry loop never exits when upstream returns 503",
		Scenario:  "Because attempts are reset above, the loop retries forever.",
		Evidence: []Ref{
			{Path: "pkg/retry/loop.go", StartLine: 45, EndLine: 48, Note: "loop exit condition"},
			{Path: "pkg/retry/loop.go", StartLine: 30, EndLine: 33, Note: "counter reset to zero"},
		},
		Group: 2,
	})

	out := Dedupe([]Finding{f1, f2})
	if len(out) != 1 {
		t.Fatalf("expected mutual-evidence nearby findings to merge, got %d: %#v", len(out), out)
	}
	if out[0].Severity != SeverityError {
		t.Fatalf("expected error severity retained, got %q", out[0].Severity)
	}
	wantRef := Ref{Path: "pkg/retry/loop.go", StartLine: 30, EndLine: 33, Note: "counter reset to zero"}
	if !slices.Contains(out[0].Evidence, wantRef) {
		t.Fatalf("expected merged evidence to include %#v, got %#v", wantRef, out[0].Evidence)
	}
}
