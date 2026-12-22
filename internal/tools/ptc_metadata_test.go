package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/agent"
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

func TestPTCBlameCursor(t *testing.T) {
	dir := initRepo(t)
	long := strings.Repeat("界\t\"\\<&>", 4000)
	writeFile(t, dir, "a.txt", "first\n"+long+"\nlast\n")
	gitRun(t, dir, "add", "a.txt")
	gitRun(t, dir, "commit", "-m", "blame fixture")
	sha := strings.TrimSpace(gitRun(t, dir, "rev-parse", "HEAD"))
	set := All(Env{RepoDir: dir})
	call := func(start, end, limit int) (json.RawMessage, error) {
		host := agent.RunConfig{Tools: set, ToolOutputCap: limit}.PTCHost()
		return host.Call(t.Context(), "blame", []byte(fmt.Sprintf(`{"path":"a.txt","start_line":%d,"end_line":%d}`, start, end)))
	}
	const limit = 360
	for _, end := range []int{3, 2} {
		for start := 1; start <= end; {
			raw, err := call(start, end, limit)
			var p struct {
				Items []struct {
					Line          int
					Summary, Text string
					Clipped       bool `json:"text_clipped"`
				}
				Next      int `json:"next_start_line"`
				Truncated bool
			}
			if err != nil || len(raw) > limit || json.Unmarshal(raw, &p) != nil || len(p.Items) != 1 {
				t.Fatalf("start=%d page=%s err=%v", start, raw, err)
			}
			row := p.Items[0]
			id := strings.TrimPrefix(strings.Fields(row.Summary)[0], "^")
			if len(id) < 6 || !strings.HasPrefix(sha, id) || row.Line != start || row.Clipped != (start == 2) || p.Truncated != (start < end || row.Clipped) {
				t.Fatalf("bad attribution or flags %s", raw)
			}
			if start == 2 {
				if row.Text == "" || len(row.Text) >= len(long) || !strings.HasPrefix(long, row.Text) {
					t.Fatalf("invalid prefix %s", raw)
				}
			} else if row.Text != map[int]string{1: "first", 3: "last"}[start] {
				t.Fatal(string(raw))
			}
			if start == end {
				if p.Next != 0 {
					t.Fatal(string(raw))
				}
				break
			}
			if p.Next != start+1 {
				t.Fatal(string(raw))
			}
			start = p.Next
		}
	}
	if data, err := call(2, 3, 64); data != nil || err == nil || !strings.Contains(err.Error(), "budget") {
		t.Fatalf("unusable budget: %s %v", data, err)
	}
}

func TestPTCStatsCursor(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a.txt", "a\nb\nc\n")
	set := All(Env{RepoDir: dir})
	for _, limit := range []int{64, 200, 251, 252, 300, 512} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			host := agent.RunConfig{Tools: set, ToolOutputCap: limit}.PTCHost()
			for start := 0; start <= 3; {
				args := `{"path":"a.txt"}`
				if start > 0 {
					args = fmt.Sprintf(`{"path":"a.txt","start_line":%d,"end_line":3}`, start)
				}
				raw, err := host.Call(t.Context(), "file_stats", []byte(args))
				if limit < 200 || start == 1 && limit < 252 {
					if err != agent.ErrReadBudget || raw != nil {
						t.Fatalf("start=%d expected budget error, got %s %v", start, raw, err)
					}
					if start == 0 {
						start++
						continue
					}
					return
				}
				var p metadataPage
				if err != nil || len(raw) > limit || json.Unmarshal(raw, &p) != nil || len(p.Items) == 0 {
					t.Fatalf("start=%d %s %v", start, raw, err)
				}
				for _, row := range p.Items {
					if row.Path != "a.txt" || row.Version != "head" || row.Kind != "file_stats" {
						t.Fatal(string(raw))
					}
				}
				stats := p.Items[0].Stats
				if stats == nil || stats.Lines != 3 || stats.Bytes != 6 {
					t.Fatal(string(raw))
				}
				if start == 0 {
					if len(p.Items) != 1 || p.Truncated || p.Next != 0 {
						t.Fatal(string(raw))
					}
					start++
					continue
				}
				if len(p.Items) < 2 {
					t.Fatal(string(raw))
				}
				for _, row := range p.Items[1:] {
					if row.Line != start || row.Characters == nil || *row.Characters != 1 {
						t.Fatal(string(raw))
					}
					start++
				}
				if start > 3 {
					if start != 4 || p.Truncated || p.Next != 0 {
						t.Fatal(string(raw))
					}
					return
				}
				if !p.Truncated || p.Next != start {
					t.Fatal(string(raw))
				}
			}
		})
	}
}
