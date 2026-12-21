package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestMetadataJSON(t *testing.T) {
	dir := initRepo(t)
	writeFile(t, dir, "a.txt", "first\n中<&\n"+strings.Repeat("tail\n", 20))
	gitRun(t, dir, "add", "a.txt")
	gitRun(t, dir, "commit", "-m", "initial subject")
	env := Env{RepoDir: dir}
	type page struct {
		Items []struct {
			Path, Version, Kind, Summary string
			Text                         *string
			Line, Characters             int
		}
		Truncated bool
		Next      int `json:"next_start_line"`
	}
	read := func(name, args string) page {
		t.Helper()
		raw, err := env.metadataJSON(context.Background(), name, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		var p page
		if len(raw) > env.cap() || json.Unmarshal(raw, &p) != nil || p.Items == nil {
			t.Fatalf("invalid %s page %s", name, raw)
		}
		for _, item := range p.Items {
			if item.Path != "a.txt" || item.Version != "head" || item.Kind != name {
				t.Fatalf("unexpected metadata %s", raw)
			}
		}
		return p
	}
	const args = `{"path":"a.txt","start_line":2,"end_line":2}`
	stats := read("file_stats", args)
	if stats.Truncated || len(stats.Items) != 2 || stats.Items[1].Line != 2 || stats.Items[1].Characters != 3 {
		t.Fatalf("stats %+v", stats)
	}
	log := read("git_log", `{"path":"a.txt"}`)
	if len(log.Items) != 1 || !strings.Contains(log.Items[0].Summary, "initial subject") || log.Items[0].Text != nil {
		t.Fatalf("log %+v", log)
	}
	blame := read("blame", args)
	if len(blame.Items) != 1 || blame.Items[0].Line != 2 || blame.Items[0].Text == nil || *blame.Items[0].Text != "中<&" || strings.Contains(blame.Items[0].Summary, "中<&") || blame.Items[0].Summary == "" {
		t.Fatalf("blame %+v", blame)
	}
	env.OutputCap = 400
	stats = read("file_stats", `{"path":"a.txt","start_line":1}`)
	if !stats.Truncated || len(stats.Items) < 2 || stats.Next != stats.Items[len(stats.Items)-1].Line+1 {
		t.Fatalf("cursor %+v", stats)
	}
	for _, name := range []string{"file_stats", "git_log", "blame"} {
		if _, err := env.metadataJSON(context.Background(), name, json.RawMessage(`{"path":"../outside"}`)); err == nil {
			t.Errorf("%s accepted traversal", name)
		}
	}
}
