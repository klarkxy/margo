package serve

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
	"github.com/klarkxy/margo/internal/api"
	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/service"
	"github.com/klarkxy/margo/internal/store"
)

var ErrAlreadyRunning = errors.New("margo serve is already running")

func Run(ctx context.Context, logw io.Writer) error {
	cache, err := store.CacheDir()
	if err != nil {
		return err
	}
	state := filepath.Join(cache, "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	lock := flock.New(filepath.Join(state, "serve.lock"))
	locked, err := lock.TryLock()
	if err != nil {
		return err
	}
	if !locked {
		return ErrAlreadyRunning
	}
	defer lock.Unlock()
	db, err := store.Open()
	if err != nil {
		return err
	}
	defer db.Close()
	cfg, err := store.LoadConfig()
	if err != nil {
		fmt.Fprintf(logw, "could not load config.json, starting without identity constraints; the error is reported again each poll until fixed: %v\n", err)
		cfg = store.Config{}
	}
	gitx.SetGitHubUser(cfg.GitHub.User)
	github, err := gh.NewClientFor(ctx, cfg.GitHub.User)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.GitHub.User) != "" {
		login, err := github.VerifyIdentity(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintf(logw, "GitHub identity: %s\n", login)
		if cfg.Watch.Who == "" || cfg.Watch.Who == "mine" {
			fmt.Fprintf(logw, "warning: github.user is %q, so watch.who=mine compares PR authors against the bot account and matches nothing; set watch.who to \"all\" or \"requested\" in config.json\n", cfg.GitHub.User)
		}
	}
	svc := service.New(service.Options{DB: db, GitHub: github, LoadConfig: store.LoadConfig, Review: nil, Logf: func(format string, args ...any) {
		fmt.Fprintf(logw, time.Now().Format("2006-01-02 15:04:05")+" "+format+"\n", args...)
	}})
	handler := api.NewServer(db, github, store.LoadConfig)
	handler.SetWake(svc.Wake)
	addr, stopServer, err := api.Listen(ctx, handler, "")
	if err != nil {
		return err
	}
	defer stopServer()
	fmt.Fprintf(logw, "Margo service listening on %s\n", addr)
	return svc.Run(ctx)
}
