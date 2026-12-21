package tools

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/agent"
	"github.com/klarkxy/margo/internal/ptc"
	"github.com/klarkxy/margo/internal/ptcworker"
	"github.com/klarkxy/margo/internal/readlimit"
)

func TestPTCBatchRealFiles(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a", "one\ntwo\n")
	writeFile(t, dir, "b", "three\n")
	h := agent.RunConfig{Tools: All(Env{RepoDir: dir, Worktree: true})}.PTCHost()
	var review ptcworker.Review
	ctx, cancel := context.WithTimeout(readlimit.WithLimit(t.Context(), 1), 10*time.Second)
	defer cancel()
	raw, _ := json.Marshal(ptc.Request{Code: `const a={path:'a'},b={path:'b'}; const x=batch([{tool:'read_file',args:a},{tool:'read_files',args:{files:[a,b]}},{tool:'read_files',args:{files:[b,a]}},{tool:'read_file',args:{path:'a',start_line:2}},{tool:'read_file',args:a}]);emit(x.map(r=>r.items[0].text.trim()))`})
	data, err := review.Run(ctx, raw, h)
	if errors.Is(err, ptcworker.ErrIsolation) {
		t.Skip(err)
	}
	var got ptc.Result
	if err != nil || json.Unmarshal(data, &got) != nil || got.Partial || len(got.Emits) != 1 || string(got.Emits[0]) != `["one\ntwo","one\ntwo","three","two","one\ntwo"]` {
		t.Fatalf("%s %v %+v", data, err, review.Stats())
	}
	if s := review.Stats(); s.Calls != 5 || s.HostReads != 4 || s.Coalesced != 1 || s.FileReads != 2 || s.CacheHits != 4 {
		t.Fatal(s)
	}
}

func TestPTCDirectReadRecovery(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "a", "valid\n")
	h := agent.RunConfig{Tools: All(Env{RepoDir: dir, Worktree: true})}.PTCHost()
	for _, expr := range []string{`read_file({})`, `batch([{tool:'read_file',args:{}}])[0]`} {
		t.Run(expr, func(t *testing.T) {
			var review ptcworker.Review
			req, _ := json.Marshal(ptc.Request{Code: `const bad=` + expr + `;const good=read_file({path:'a'});emit([bad,good.items[0].text.trim()])`})
			data, err := review.Run(t.Context(), req, h)
			if errors.Is(err, ptcworker.ErrIsolation) {
				t.Skip(err)
			}
			var got ptc.Result
			if err != nil || json.Unmarshal(data, &got) != nil || !got.Partial || len(got.Failed) != 1 || got.Failed[0] != "read_file" || len(got.Emits) != 1 || string(got.Emits[0]) != `[{"ok":false,"items":[]},"valid"]` || review.Stats().Calls != 2 {
				t.Fatalf("%s %v %+v", data, err, review.Stats())
			}
		})
	}
}
