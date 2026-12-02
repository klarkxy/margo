package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/klarkxy/margo/internal/gh"
	"github.com/klarkxy/margo/internal/store"
)

type apiFixture struct {
	db     *store.DB
	addr   string
	token  string
	state  string
	cancel context.CancelFunc
	stop   func()
}

func newAPIFixture(t *testing.T) *apiFixture {
	t.Helper()
	cleanup := store.SetCacheDirForTest(t.TempDir())
	t.Cleanup(cleanup)
	db, err := store.Open()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	var requests int
	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { requests++; http.NotFound(w, r) }))
	t.Cleanup(ghServer.Close)
	cfg := func() (store.Config, error) { return store.Config{Model: "m"}, nil }
	h := NewServer(db, &gh.Client{BaseURL: ghServer.URL, HTTP: ghServer.Client()}, cfg)
	state := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	addr, stop, err := ListenIn(ctx, h, "", state)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(state, "serve.json"))
	if err != nil {
		t.Fatal(err)
	}
	var info serveInfo
	if err := json.Unmarshal(data, &info); err != nil {
		t.Fatal(err)
	}
	f := &apiFixture{db: db, addr: addr, token: info.Token, state: state, cancel: cancel, stop: stop}
	t.Cleanup(func() { cancel(); time.Sleep(20 * time.Millisecond) })
	_ = requests
	return f
}

func (f *apiFixture) request(t *testing.T, method, path, token, host, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://"+f.addr+path, strings.NewReader(body))
	req.Host = host
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	h := NewServer(f.db, &gh.Client{}, func() (store.Config, error) { return store.Config{Model: "m"}, nil })
	h.token = f.token
	h.addr = f.addr
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}

func TestAuthAndHost(t *testing.T) {
	f := newAPIFixture(t)
	_, port, _ := strings.Cut(f.addr, ":")
	_ = port
	host := f.addr
	localhost := strings.Replace(f.addr, "127.0.0.1", "localhost", 1)
	for _, tc := range []struct {
		auth, host string
		want       int
	}{
		{"", host, 401},
		{"Bearer wrong", host, 401},
		{f.token, host, 401},
		{"Bearer " + f.token, "example.com", 403},
		{"Bearer " + f.token, host, 200},
		{"Bearer " + f.token, localhost, 200},
	} {
		if got := f.request(t, "GET", "/api/status", tc.auth, tc.host, "").Code; got != tc.want {
			t.Fatalf("%q %q got %d want %d", tc.auth, tc.host, got, tc.want)
		}
	}
}

func TestEnqueueAndClientError(t *testing.T) {
	f := newAPIFixture(t)
	w := f.request(t, "POST", "/api/jobs", "Bearer "+f.token, f.addr, `{"pr":"o/r#7","model":"m2","timeout":"10m"}`)
	if w.Code != 200 {
		t.Fatalf("enqueue %d %s", w.Code, w.Body.String())
	}
	jobs, _ := f.db.ListJobs(0)
	if len(jobs) != 1 || jobs[0].Kind != store.JobKindQueued || !strings.Contains(jobs[0].Request, "m2") && strings.Contains(jobs[0].Request, "10m") {
		t.Fatalf("jobs %#v", jobs)
	}
	w = f.request(t, "POST", "/api/jobs", "Bearer "+f.token, f.addr, `{"pr":"bad"}`)
	if w.Code != 400 {
		t.Fatalf("invalid ref %d", w.Code)
	}
	client, err := DiscoverIn(f.state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.EnqueueJob(context.Background(), "bad", "", "", "", "", false); err == nil {
		t.Fatal("client accepted invalid")
	} else {
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Status != 400 {
			t.Fatalf("error %#v", err)
		}
	}
}

func TestPostRequiresConfirmAndServeFileLifecycle(t *testing.T) {
	f := newAPIFixture(t)
	w := f.request(t, "POST", "/api/drafts/nope/post", "Bearer "+f.token, f.addr, `{"drop":[]}`)
	if w.Code != 400 {
		t.Fatalf("confirm %d", w.Code)
	}
	info := filepath.Join(f.state, "serve.json")
	st, err := os.Stat(info)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	f.stop()
	for i := 0; i < 100; i++ {
		if _, err := os.Stat(info); os.IsNotExist(err) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := os.Stat(info); !os.IsNotExist(err) {
		t.Fatalf("serve.json still exists: %v", err)
	}
	if _, err := DiscoverIn(t.TempDir()); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("missing discover %v", err)
	}
	if _, err := DiscoverIn(f.state); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("stale discover %v", err)
	}
}

func ExampleError_Error() {
	fmt.Println((&Error{Status: 409, Message: "busy"}).Error())
	// Output: busy
}
