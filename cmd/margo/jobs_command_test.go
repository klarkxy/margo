package main

import (
	"strconv"
	"strings"
	"testing"

	"github.com/klarkxy/margo/internal/store"
)

func TestJobsShowsPublicationSeparatelyFromReview(t *testing.T) {
	t.Cleanup(store.SetConfigDirForTest(t.TempDir()))
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, err := db.EnqueueJob(store.JobKindWatch, "o/r", 1, "abc", "")
	if err != nil {
		t.Fatal(err)
	}
	err = db.FinishJobWithPublish(id, store.JobPublication{
		PublishStatus: store.JobPublishFailed, PublishError: "GitHub unavailable",
		PublishWarnings: []string{"Check GitHub before retrying"},
	})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		args []string
		want []string
	}{
		{nil, []string{"PUBLISH", "done", "failed"}},
		{[]string{strconv.FormatInt(id, 10)}, []string{"Status: done", "Publish status: failed", "Publish error: GitHub unavailable", "Publish warning: Check GitHub before retrying"}},
		{[]string{"wait", strconv.FormatInt(id, 10)}, []string{"done", "Publish status: failed", "Publish error: GitHub unavailable", "Publish warning: Check GitHub before retrying"}},
	} {
		var code int
		out := captureStdout(t, func() { code = runJobs(tc.args) })
		if code != 0 {
			t.Fatalf("jobs %v exited %d", tc.args, code)
		}
		for _, want := range tc.want {
			if !strings.Contains(out, want) {
				t.Errorf("jobs %v missing %q in %q", tc.args, want, out)
			}
		}
	}
}
