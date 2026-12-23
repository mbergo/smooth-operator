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
package chartpr

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/transport/ssh"
	gossh "golang.org/x/crypto/ssh"

	"github.com/mbergo/smooth-operator/internal/chart"
)

func run(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func newRemote(t *testing.T) string {
	t.Helper()
	seed, bare := t.TempDir(), filepath.Join(t.TempDir(), "charts.git")
	run(t, seed, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("charts\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	run(t, seed, "add", ".")
	run(t, seed, "commit", "-q", "-m", "init")
	run(t, seed, "clone", "-q", "--bare", seed, bare)
	return bare
}

func change(t *testing.T, version string, names ...string) Change {
	t.Helper()
	manifests := make([]string, 0, len(names))
	for _, n := range names {
		manifests = append(manifests, "apiVersion: v1\nkind: Service\nmetadata:\n  name: "+n+"\n")
	}
	_, archive, err := chart.Compile("web", version, manifests)
	if err != nil {
		t.Fatal(err)
	}
	return Change{Namespace: "shop", Name: "web", Version: version, Archive: archive}
}

func TestPublish(t *testing.T) {
	remote := newRemote(t)
	p := &Publisher{URL: remote}
	ctx := context.Background()
	first := change(t, "v1", "a", "b")

	got, err := p.Publish(ctx, first)
	if err != nil {
		t.Fatal(err)
	}
	if got.Branch != "smooth/shop/web/v1" || got.Commit != run(t, remote, "rev-parse", got.Branch) {
		t.Fatalf("unexpected result %+v", got)
	}
	files := run(t, remote, "ls-tree", "-r", "--name-only", got.Branch)
	want := "README.md\ncharts/shop/web/Chart.yaml\ncharts/shop/web/templates/00-service.yaml\ncharts/shop/web/templates/01-service.yaml"
	if files != want {
		t.Fatalf("files:\n%s\nwant:\n%s", files, want)
	}

	again, err := p.Publish(ctx, first)
	if err != nil || again.Commit != got.Commit {
		t.Fatalf("publishing again: %+v, %v; want commit %s", again, err, got.Commit)
	}
	if _, err := p.Publish(ctx, change(t, "v1", "other")); !errors.Is(err, ErrConflict) {
		t.Fatalf("got %v, want a branch conflict", err)
	}
	if now := run(t, remote, "rev-parse", got.Branch); now != got.Commit {
		t.Fatalf("branch moved to %s", now)
	}

	run(t, remote, "update-ref", "refs/heads/main", got.Commit)
	if _, err := p.Publish(ctx, first); !errors.Is(err, ErrNoChange) {
		t.Fatalf("after the merge got %v, want ErrNoChange", err)
	}
	next, err := p.Publish(ctx, change(t, "v2", "a"))
	if err != nil {
		t.Fatal(err)
	}
	if files := run(t, remote, "ls-tree", "-r", "--name-only", next.Branch); strings.Contains(files, "01-service") {
		t.Fatalf("a removed template is still there:\n%s", files)
	}
}

// A retry must recognize its own branch even if main moved on in the meantime.
func TestPublishAgainAfterBaseMoved(t *testing.T) {
	remote := newRemote(t)
	p := &Publisher{URL: remote}
	first := change(t, "v1", "a")
	got, err := p.Publish(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	other := first
	other.Name = "other"
	moved, err := p.Publish(context.Background(), other)
	if err != nil {
		t.Fatal(err)
	}
	run(t, remote, "update-ref", "refs/heads/main", moved.Commit)
	again, err := p.Publish(context.Background(), first)
	if err != nil || again.Commit != got.Commit {
		t.Fatalf("got %+v, %v; want commit %s", again, err, got.Commit)
	}
}

// A server that accepts the connection and then says nothing must not hold the
// caller past the deadline, nor keep the connection open after it.
func TestPublishStopsWaitingForASilentServer(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	closed := make(chan struct{})
	go func() {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, conn) // returns when the client hangs up
		_ = conn.Close()
		close(closed)
	}()
	auth := &ssh.Password{User: "git", Password: "x"}
	auth.HostKeyCallback = gossh.InsecureIgnoreHostKey() //nolint:gosec // the server never answers
	p := &Publisher{URL: "ssh://git@" + l.Addr().String() + "/charts.git", Auth: auth}

	c := change(t, "v1", "a") // built before the clock starts
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := p.Publish(ctx, c)
		done <- err
	}()
	select {
	case err := <-done:
		// The context and the connection expire together, so either can win.
		if !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("got %v, want a deadline error", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Publish is still waiting after its deadline")
	}
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection is still open after the deadline")
	}
}

func TestNewFromEnv(t *testing.T) {
	t.Setenv("CHARTS_REPO", "")
	if p, err := NewFromEnv(); p != nil || err != nil {
		t.Fatalf("not configured: %v, %v", p, err)
	}
	t.Setenv("CHARTS_REPO", "git@github.com:o/r.git")
	t.Setenv("CHARTS_SSH_KEY_FILE", "")
	if _, err := NewFromEnv(); err == nil {
		t.Fatal("accepted a repository without a key")
	}
	t.Setenv("CHARTS_REPO", "https://github.com/o/r.git")
	t.Setenv("CHARTS_SSH_KEY_FILE", "/x")
	t.Setenv("CHARTS_KNOWN_HOSTS_FILE", "/x")
	if _, err := NewFromEnv(); err == nil || !strings.Contains(err.Error(), "SSH URL") {
		t.Fatalf("got %v, want an SSH URL error", err)
	}
}
