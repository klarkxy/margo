package main

import (
	"flag"
	"fmt"
	"os"
	"strconv"
	"text/tabwriter"
	"time"

	"github.com/klarkxy/margo/internal/store"
)

func runJobs(args []string) int {
	if len(args) > 0 && (args[0] == "wait" || args[0] == "retry" || args[0] == "discard") {
		return runJobsAction(args[0], args[1:])
	}
	fs := flag.NewFlagSet("jobs", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "write JSON")
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{})); err != nil {
		return 2
	}
	if fs.NArg() > 1 {
		fmt.Fprintln(os.Stderr, "usage: margo jobs [job ID] [--json]")
		return 2
	}
	db, err := store.Open()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	defer db.Close()
	if fs.NArg() == 1 {
		id, err := strconv.ParseInt(fs.Arg(0), 10, 64)
		if err != nil || id <= 0 {
			fmt.Fprintf(os.Stderr, "invalid job id %q\n", fs.Arg(0))
			return 2
		}
		job, err := db.GetJob(id)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return exitCode(err)
		}
		if *asJSON {
			if err := writeJSON(job); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		}
		printJobDetail(job)
		return 0
	}
	jobs, err := db.ListJobs(100)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if *asJSON {
		if jobs == nil {
			jobs = []store.Job{}
		}
		if err := writeJSON(jobs); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return 0
	}
	if len(jobs) == 0 {
		fmt.Println("No jobs.")
		return 0
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "ID\tKIND\tPR\tHEAD\tSTATUS\tPUBLISH\tSTAGE\tCREATED")
	for _, job := range jobs {
		head := shortDraftSHA(job.HeadSHA)
		if head == "" {
			head = "-"
		}
		stage := job.Stage
		if stage == "" {
			stage = "-"
		}
		fmt.Fprintf(w, "%d\t%s\t%s#%d\t%s\t%s\t%s\t%s\t%s\n", job.ID, job.Kind, job.Repo, job.Number, head, job.Status, job.PublishStatus, stage, job.CreatedAt.Format("2006-01-02 15:04"))
	}
	if err := w.Flush(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func printJobDetail(job store.Job) {
	fmt.Printf("ID: %d\nKind: %s\nPR: %s#%d\nHead: %s\nStatus: %s\nStage: %s\nAttempts: %d\nCancel requested: %v\nPID: %d\nModel: %s\nModel source: %s\nDraft: %s\nLog dir: %s\nError: %s\nCreated: %s\n",
		job.ID, job.Kind, job.Repo, job.Number, emptyDash(job.HeadSHA), emptyDash(job.Status), emptyDash(job.Stage), job.Attempts, job.CancelRequested, job.PID, emptyDash(job.Model), emptyDash(job.ModelSource), emptyDash(job.DraftID), emptyDash(job.LogDir), emptyDash(job.Error), job.CreatedAt.Format("2006-01-02 15:04"))
	if job.StartedAt != nil {
		fmt.Printf("Started: %s\n", job.StartedAt.Format("2006-01-02 15:04"))
	}
	if job.FinishedAt != nil {
		fmt.Printf("Finished: %s\n", job.FinishedAt.Format("2006-01-02 15:04"))
	}
	if job.HeartbeatAt != nil {
		fmt.Printf("Heartbeat: %s\n", job.HeartbeatAt.Format("2006-01-02 15:04"))
	}
	printJobPublication(job.JobPublication)
}

func printJobPublication(publication store.JobPublication) {
	fmt.Printf("Publish status: %s\n", publication.PublishStatus)
	if publication.PublishError != "" {
		fmt.Printf("Publish error: %s\n", publication.PublishError)
	}
	for _, warning := range publication.PublishWarnings {
		fmt.Printf("Publish warning: %s\n", warning)
	}
}

func emptyDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func jobTerminalExit(status string) (int, bool) {
	switch status {
	case store.JobStatusDone:
		return 0, true
	case store.JobStatusError:
		return 1, true
	case store.JobStatusCanceled, store.JobStatusDiscarded:
		return 3, true
	}
	return 0, false
}

func runJobsAction(action string, args []string) int {
	fs := flag.NewFlagSet("jobs "+action, flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	asJSON := fs.Bool("json", false, "write JSON")
	if err := fs.Parse(interspersedFlagArgs(args, map[string]bool{})); err != nil {
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprintf(os.Stderr, "usage: margo jobs %s <job ID> [--json]\n", action)
		return 2
	}
	id, err := strconv.ParseInt(fs.Arg(0), 10, 64)
	if err != nil || id <= 0 {
		fmt.Fprintf(os.Stderr, "invalid job id %q\n", fs.Arg(0))
		return 2
	}
	db, err := store.Open()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return exitCode(err)
	}
	defer db.Close()
	switch action {
	case "retry":
		if err := db.RetryJob(id); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return exitCode(err)
		}
		fmt.Printf("Retried job %d\n", id)
		return 0
	case "discard":
		if err := db.DiscardJob(id); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return exitCode(err)
		}
		fmt.Printf("Discarded job %d\n", id)
		return 0
	}
	for {
		job, err := db.GetJob(id)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return exitCode(err)
		}
		if code, terminal := jobTerminalExit(job.Status); terminal {
			if *asJSON {
				if err := writeJSON(job); err != nil {
					fmt.Fprintln(os.Stderr, err)
					return 1
				}
			} else {
				fmt.Printf("Job %d %s\n", id, job.Status)
				printJobPublication(job.JobPublication)
			}
			return code
		}
		time.Sleep(2 * time.Second)
	}
}
