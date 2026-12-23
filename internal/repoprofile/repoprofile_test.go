/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package repoprofile

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/client"

	"github.com/mbergo/smooth-operator/internal/staging"
)

func TestNormalizeURL(t *testing.T) {
	const want = "https://github.com/acme/shop"
	for _, in := range []string{
		"https://github.com/acme/shop", "https://github.com/acme/shop.git",
		"https://GitHub.com/acme/shop/", "git@github.com:acme/shop.git",
		"ssh://git@github.com:22/acme/shop.git", "https://user:pw@github.com/acme/shop",
		"https://github.com:443/acme/shop",
	} {
		if got, err := NormalizeURL(in); err != nil || got != want {
			t.Errorf("NormalizeURL(%q) = %q, %v", in, got, err)
		}
	}
	for _, in := range []string{"/etc", "file:///etc", "http://github.com/a/b", "https://github.com", "", "https://u:secret@h:bad/x"} {
		got, err := NormalizeURL(in)
		if err == nil {
			t.Errorf("NormalizeURL(%q) = %q, want an error", in, got)
		} else if strings.Contains(err.Error(), "secret") {
			t.Errorf("error leaks the password: %v", err)
		}
	}
}

func TestTokenOnlyGoesToListedRepos(t *testing.T) {
	g := &GitSource{GitHubToken: "t", Private: []string{"github.com/acme", "gitlab.com/a", "github.com/other/one"}}
	for _, u := range []string{"https://github.com/acme/shop", "https://github.com/Other/One"} {
		if g.auth(u) == nil {
			t.Errorf("token not used for %s", u)
		}
	}
	for _, u := range []string{"https://github.com.evil.io/acme/b", "https://gitlab.com/a/b",
		"https://github.com/acme-evil/b", "https://github.com/other/two"} {
		if g.auth(u) != nil {
			t.Errorf("token sent to %s", u)
		}
	}
	if (&GitSource{GitHubToken: "t"}).auth("https://github.com/acme/shop") != nil {
		t.Error("token used without a list")
	}
}

func TestOnlyAllowedReposAreRead(t *testing.T) {
	src := &fakeSource{head: "h1"}
	p := &Profiler{Source: src, Summarizer: fakeSummarizer{}}
	for _, u := range []string{"https://10.0.0.1/a/b", "https://kubernetes.default.svc/a/b", "https://github.com:8443/a/b"} {
		if _, err := p.Profile(context.Background(), u, ""); err == nil {
			t.Errorf("%s was read", u)
		}
	}
	p.Allowed = []string{"git.acme.io"}
	if _, err := p.Profile(context.Background(), "https://github.com/a/b", ""); err == nil || src.reads != 0 {
		t.Errorf("repository outside the list was read: %v", err)
	}
	if _, err := p.Profile(context.Background(), "https://git.acme.io/a/b.git", ""); err != nil {
		t.Error(err)
	}
}

func TestDownloadsShareOneLimitAndStayOnTheHost(t *testing.T) {
	other := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("redirect to another host was followed")
	}))
	defer other.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/away" {
			http.Redirect(w, r, other.URL, http.StatusFound)
			return
		}
		_, _ = w.Write(make([]byte, 60))
	}))
	defer srv.Close()
	c := &http.Client{Transport: cappedTransport{base: srv.Client().Transport}, CheckRedirect: sameHost}
	get := func(ctx context.Context, path string) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := c.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		_, err = io.ReadAll(resp.Body)
		return err
	}
	ctx := withBudget(context.Background(), 100)
	if err := get(ctx, "/"); err != nil {
		t.Fatal(err)
	}
	if get(ctx, "/") == nil {
		t.Error("second download went over the shared limit")
	}
	if get(withBudget(context.Background(), 100), "/away") == nil {
		t.Error("redirect was accepted")
	}
	if _, ours := client.Protocols["https"].(profileTransport); ours {
		t.Error("limits apply to every Git operation")
	}
}

func TestChangedFiles(t *testing.T) {
	dir := t.TempDir()
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	many := map[string]string{"a/keep.go": "1", "a/b/old.go": "1", "x": "file"}
	first := commitFiles(t, dir, 0, "first", many)
	if err := os.Remove(filepath.Join(dir, "x")); err != nil {
		t.Fatal(err)
	}
	wt, _ := repo.Worktree()
	for _, f := range []string{"x", "a/b/old.go"} {
		if _, err := wt.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	second := commitFiles(t, dir, 1, "second", map[string]string{"x/now-a-dir.go": "1", "a/new.go": "1"})
	c1, _ := repo.CommitObject(plumbing.NewHash(first))
	c2, _ := repo.CommitObject(plumbing.NewHash(second))
	got, complete, err := changedFiles(context.Background(), c1, c2)
	want := []string{"a/b/old.go", "a/new.go", "x", "x/now-a-dir.go"}
	if err != nil || !complete || !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, %v, %v, want %v", got, complete, err, want)
	}

	to, _ := c2.Tree()
	d := &treeDiff{left: 2}
	if err := d.walk(context.Background(), nil, to, ""); err != nil || len(d.files) > 2 || d.left != 0 {
		t.Errorf("limit ignored: %v, %v", d.files, err)
	}

	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := changedFiles(stopped, c1, c2); !errors.Is(err, context.Canceled) {
		t.Errorf("diff went on after the deadline: %v", err)
	}
}

// commitFiles writes files and commits them, returning the hash.
func commitFiles(t *testing.T, dir string, n int, msg string, files map[string]string) string {
	t.Helper()
	repo, err := git.PlainOpen(dir)
	if err != nil {
		t.Fatal(err)
	}
	wt, err := repo.Worktree()
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := wt.Add(name); err != nil {
			t.Fatal(err)
		}
	}
	sig := &object.Signature{Name: "Jane Doe", Email: "jane@example.com",
		When: time.Date(2026, 1, 1, 0, n, 0, 0, time.UTC)}
	h, err := wt.Commit(msg, &git.CommitOptions{Author: sig})
	if err != nil {
		t.Fatal(err)
	}
	return h.String()
}

func TestHistoryFromGit(t *testing.T) {
	dir := t.TempDir()
	if _, err := git.PlainInit(dir, false); err != nil {
		t.Fatal(err)
	}
	commitFiles(t, dir, 0, "first", map[string]string{"README.md": "# Shop", "deploy/Chart.yaml": "name: shop"})
	var last string
	for i := 1; i <= maxCommits+10; i++ { // longer than the clone, to cross its edge
		last = commitFiles(t, dir, i, "fix checkout", map[string]string{"checkout/pay.go": strings.Repeat("x", i)})
	}

	src := &GitSource{}
	head, err := src.Head(context.Background(), dir)
	if err != nil || head != last {
		t.Fatalf("Head = %s, %v, want %s", head, err, last)
	}
	h, read, err := src.History(context.Background(), dir, "./deploy/")
	if err != nil {
		t.Fatal(err)
	}
	if read != last || len(h.Commits) != maxCommits || h.Commits[0].Hash != last {
		t.Fatalf("read %d commits up to %s", len(h.Commits), read)
	}
	if got := h.Commits[0].Files; !reflect.DeepEqual(got, []string{"checkout/pay.go"}) {
		t.Errorf("files = %v", got)
	}
	if h.HotDirs[0].Path != "checkout" {
		t.Errorf("hot dirs = %v", h.HotDirs)
	}
	if len(h.Docs) != 2 || h.Docs[0].Path != "README.md" || h.Docs[1].Path != "deploy/Chart.yaml" {
		t.Errorf("docs = %v", h.Docs)
	}
	if s := h.Text(); strings.Contains(s, "Jane") || strings.Contains(s, "jane@") {
		t.Error("author reached the prompt text")
	}
}

type fakeSource struct {
	head  string
	reads int
}

func (f *fakeSource) Head(context.Context, string) (string, error) { return f.head, nil }
func (f *fakeSource) History(context.Context, string, string) (*History, string, error) {
	f.reads++
	return &History{
		Commits: []Commit{{Hash: "abcdef0123456789", Message: "fix checkout timeout"}},
		Docs:    []Doc{{Path: "README.md", Content: "# Shop"}},
	}, f.head, nil
}

type fakeSummarizer struct{ profile Profile }

func (f fakeSummarizer) SummarizeRepo(context.Context, *History) (*Profile, error) {
	p := f.profile
	return &p, nil
}

type memStore struct {
	staging.Store
	objects map[string][]byte
	getErr  error
}

func (m *memStore) Put(_ context.Context, k string, d []byte) error { m.objects[k] = d; return nil }
func (m *memStore) Get(_ context.Context, k string) ([]byte, error) {
	if m.getErr != nil {
		return nil, m.getErr
	}
	if d, ok := m.objects[k]; ok {
		return d, nil
	}
	return nil, staging.ErrNotFound
}

func TestProfileKeepsOnlyBackedClaims(t *testing.T) {
	p := &Profiler{Source: &fakeSource{head: "h1"}, Summarizer: fakeSummarizer{Profile{
		SystemType: "e-commerce", SystemTypeEvidence: []string{"README.md"},
		PastFailures: []Claim{
			{Text: "checkout timed out", Evidence: []string{"abcdef0123", "ffffffffff"}},
			{Text: "invented outage", Evidence: []string{"ffffffffff"}},
			{Text: "no evidence"},
			{Text: "hash too short", Evidence: []string{"a"}},
		},
	}}}
	got, err := p.Profile(context.Background(), "https://github.com/acme/shop", ".")
	if err != nil {
		t.Fatal(err)
	}
	want := []Claim{{Text: "checkout timed out", Evidence: []string{"abcdef0123"}}}
	if got.SystemType != "e-commerce" || !reflect.DeepEqual(got.PastFailures, want) {
		t.Errorf("got %+v", got)
	}

	long := Claim{Text: strings.Repeat("x", 1000), Evidence: []string{"README.md"}}
	p.Summarizer = fakeSummarizer{Profile{CriticalParts: []Claim{long, long, long, long, long, long, long}}}
	if got, _ = p.Profile(context.Background(), "https://github.com/acme/shop", "."); len(got.CriticalParts) != maxClaims ||
		len(got.CriticalParts[0].Text) > maxClaimLen+3 {
		t.Errorf("claims not bounded: %d", len(got.CriticalParts))
	}

	p.Summarizer = fakeSummarizer{Profile{SystemType: "bank", SystemTypeEvidence: []string{"BANK.md"}}}
	if got, _ = p.Profile(context.Background(), "https://github.com/acme/shop", "."); got.SystemType != UnknownSystem {
		t.Errorf("unproven type kept: %q", got.SystemType)
	}
}

func TestProfileIsRebuiltOnlyWhenTheRepoMoves(t *testing.T) {
	src := &fakeSource{head: "h1"}
	store := &memStore{objects: map[string][]byte{}}
	p := &Profiler{Source: src, Store: store,
		Summarizer: fakeSummarizer{Profile{SystemType: "API gateway", SystemTypeEvidence: []string{"README.md"}}}}
	run := func(url string, wantReads int) {
		t.Helper()
		got, err := p.Profile(context.Background(), url, "deploy")
		if err != nil || got.SystemType != "API gateway" || src.reads != wantReads {
			t.Fatalf("got %+v, %v after %d reads, want %d", got, err, src.reads, wantReads)
		}
	}
	run("https://github.com/acme/gw", 1)
	run("git@github.com:acme/gw.git", 1)
	src.head = "h2"
	run("https://github.com/acme/gw", 2)
	store.getErr = errors.New("bucket down")
	run("https://github.com/acme/gw", 3)
}

func TestEvidenceIsShortAndNotRepeated(t *testing.T) {
	h := &History{Docs: []Doc{{Path: "README.md"}}}
	cited := []string{"README.md", " README.md "}
	want := []string{"README.md"}
	for i := range maxEvidence + 3 {
		hash := strings.Repeat(string(rune('a'+i)), 40)
		h.Commits = append(h.Commits, Commit{Hash: hash})
		cited = append(cited, hash, hash[:shortHashLen], hash[:20])
		if len(want) < maxEvidence {
			want = append(want, hash[:shortHashLen])
		}
	}
	if got := h.known(cited); !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
