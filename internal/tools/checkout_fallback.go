package tools

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/klarkxy/margo/internal/codefs"
	"github.com/klarkxy/margo/internal/gitx"
	"github.com/klarkxy/margo/internal/perf"
)

// The source package owns the lease for the entire review. Use a checkout
// only for a failed Git operation and only for the same regular tracked path.
// Verify raw bytes against the expected object before admitting a disk read:
// checkout filters, CRLF conversion and symlinks can change the representation.
type CheckoutProvider func(context.Context) (string, error)

func WithCheckoutFallback(fs codefs.Backend, get CheckoutProvider) codefs.Backend {
	b := fs.(*gitTreeBackend)
	b.checkout = get
	return b
}

func (b *gitTreeBackend) recoverBlob(ctx context.Context, rel, oid string, err error) (string, error) {
	var ge *gitError
	if b.checkout == nil || ctx.Err() != nil || !errors.As(err, &ge) || !pinnedTreeRevision(oid) {
		return "", err
	}
	path, e := b.checkout(ctx)
	if e != nil {
		return "", err
	}
	env := Env{RepoDir: path, MainDir: b.env.MainDir, SensitivePaths: b.env.SensitivePaths}.withSensitivePaths()
	if _, e = env.cleanRel(rel); e != nil {
		return "", err
	}
	root, e := fileRoot(path)
	if e != nil {
		return "", err
	}
	file, e := env.secureJoin(root, rel)
	if e != nil {
		return "", err
	}
	resolved, e := filepath.Rel(root, file)
	if e != nil || resolved != filepath.FromSlash(rel) {
		return "", err
	}
	st, e := os.Lstat(file)
	if e != nil || !st.Mode().IsRegular() {
		return "", err
	}
	data, e := os.ReadFile(file)
	if e != nil {
		return "", err
	}
	cmd, e := gitx.Command(ctx, path, "hash-object", "--stdin", "--no-filters")
	if e != nil {
		return "", err
	}
	cmd.Stdin = bytes.NewReader(data)
	got, e := perf.Output(ctx, cmd)
	if e != nil || strings.TrimSpace(string(got)) != oid {
		return "", err
	}
	if stats := perf.FSFrom(ctx); stats != nil {
		stats.LocalFallbacks.Add(1)
	}
	return string(data), nil
}
