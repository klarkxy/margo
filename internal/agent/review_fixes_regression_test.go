package agent

import (
	"encoding/json"
	"testing"
)

func TestBatchHeadReadWindowsPreservesEarlierSectionsWhenLastTruncated(t *testing.T) {
	rawArgs := json.RawMessage(`{"files":[{"path":"a.go","start":1,"end":2},{"path":"b.go","start":1,"end":2}]}`)
	output := "=== [1/2] ===\na.go (lines 1-2 of 10)\n1: package a\n2: var x = 1\n" +
		"\n=== [2/2] ===\nb.go (lines 1-2 of 10)\n1: package b" + hardTruncatedSuffix
	got := BatchHeadReadWindows(rawArgs, output)
	if len(got) != 1 || got[0].Path != "a.go" || got[0].First != 1 || got[0].Last != 2 {
		t.Fatalf("expected only complete first section preserved, got %#v", got)
	}
}

func TestTrimIncompleteUTF8MalformedPrefixAndBounds(t *testing.T) {
	// Input itself is truncated mid-rune ("\xe4\xb8" is 2/3 bytes of '中').
	s := "a\xe4\xb8"
	if got := trimIncompleteUTF8(s, 2); got != 1 {
		t.Fatalf("expected dangling lead byte trimmed to 1, got %d", got)
	}
	if got := trimIncompleteUTF8(s, -5); got != 0 {
		t.Fatalf("expected negative end clamped to 0, got %d", got)
	}
	if got := trimIncompleteUTF8(s, 100); got != len(s) {
		t.Fatalf("expected overflow end clamped to %d, got %d", len(s), got)
	}
}
