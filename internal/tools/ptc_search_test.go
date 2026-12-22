package tools

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSearchJSON(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "vendor"), 0755); err != nil {
		t.Fatal(err)
	}
	const path = "vendor/example.txt"
	long := strings.Repeat("<&界", 500)
	for _, p := range []string{path, "vendor/hidden.txt"} {
		if err := os.WriteFile(filepath.Join(root, p), []byte("before\nNeedle:2:\nnext\nneedle"+long+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	env := Env{RepoDir: root, Worktree: true, SensitivePaths: []string{"vendor/hidden.txt"}}
	type page struct {
		Items     []searchItem `json:"items"`
		Truncated bool         `json:"truncated"`
		Next      int          `json:"next_offset"`
	}
	query := func(name, args string) page {
		t.Helper()
		data, err := env.searchJSON(t.Context(), name, json.RawMessage(args))
		var p page
		if err != nil || len(data) > env.cap() || json.Unmarshal(data, &p) != nil || p.Items == nil {
			t.Fatalf("%s: %s %v", name, data, err)
		}
		return p
	}
	files := query("find_files", `{"glob":"vendor/*.txt"}`)
	if len(files.Items) != 1 || files.Items[0].Path != path || files.Items[0].Version != "local" || files.Items[0].Kind != "file" || files.Truncated {
		t.Fatalf("files %+v", files)
	}
	p := query("grep", `{"glob":"vendor/*.txt","pattern":"needle","ignore_case":true,"context":1,"max_results":1}`)
	if len(p.Items) != 1 || !p.Truncated || p.Next != 1 {
		t.Fatalf("first page %+v", p)
	}
	m := p.Items[0]
	if m.Path != path || m.Version != "local" || m.Kind != "match" || m.Line != 2 || m.Text == nil || *m.Text != "Needle:2:" || len(m.Context) != 2 || m.Context[0].Text != "before" || m.Context[1].Line != 3 {
		t.Fatalf("match %+v", m)
	}
	counts := query("grep", `{"glob":"vendor/*.txt","pattern":"needle","ignore_case":true,"mode":"count"}`)
	if len(counts.Items) != 1 || counts.Items[0].Count != 2 || counts.Items[0].Kind != "count" {
		t.Fatalf("counts %+v", counts)
	}
	env.OutputCap = 220
	p = query("grep", `{"glob":"vendor/*.txt","pattern":"needle","ignore_case":true,"context":0,"offset":1}`)
	if len(p.Items) != 1 || !p.Truncated || p.Next != 0 || p.Items[0].Line != 4 || !p.Items[0].TextClipped || p.Items[0].Text == nil || *p.Items[0].Text == "" || !strings.HasPrefix("needle"+long, *p.Items[0].Text) {
		t.Fatalf("clipped %+v", p)
	}
	if empty := query("grep", `{"glob":"vendor/*.txt","pattern":"absent"}`); len(empty.Items) != 0 || empty.Truncated {
		t.Fatalf("empty %+v", empty)
	}
	if _, err := env.searchJSON(t.Context(), "grep", json.RawMessage(`{"glob":"vendor/*.txt","pattern":"["}`)); err == nil {
		t.Fatal("accepted invalid regexp")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, name := range []string{"grep", "find_files"} {
		if _, err := env.searchJSON(ctx, name, json.RawMessage(`{}`)); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s canceled: %v", name, err)
		}
	}
}
