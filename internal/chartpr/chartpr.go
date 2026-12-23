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
// Package chartpr pushes compiled charts to a Git repository, one branch per
// version. A workflow in that repository opens the pull request, so the operator
// only needs an SSH key that can write to that single repository.
package chartpr

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"time"

	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-billy/v5/util"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/memory"
	"helm.sh/helm/v3/pkg/chart/loader"
)

const (
	defaultBase    = "main"
	publishTimeout = time.Minute
	remoteName     = "origin"
)

// ErrNoChange means the base branch already holds this exact chart.
var ErrNoChange = errors.New("the chart is already in the base branch")

// ErrConflict means the chart's branch holds something else. Trying again does
// not help.
var ErrConflict = errors.New("the branch already exists with other content")

// Change is one chart version to propose.
type Change struct {
	Namespace string
	Name      string
	Version   string // staged version, such as "v3"
	Archive   []byte // the chart as a .tgz
}

// Result says where a chart was pushed.
type Result struct {
	Branch string
	Commit string
}

// Publisher pushes charts to one repository.
type Publisher struct {
	URL  string
	Base string
	Auth transport.AuthMethod
}

// NewFromEnv reads CHARTS_REPO (an SSH URL), CHARTS_BASE_BRANCH (default main),
// CHARTS_SSH_KEY_FILE and CHARTS_KNOWN_HOSTS_FILE. It returns nil when
// CHARTS_REPO is not set, which disables chart pull requests.
func NewFromEnv() (*Publisher, error) {
	url := os.Getenv("CHARTS_REPO")
	if url == "" {
		return nil, nil
	}
	keyFile, hostsFile := os.Getenv("CHARTS_SSH_KEY_FILE"), os.Getenv("CHARTS_KNOWN_HOSTS_FILE")
	if keyFile == "" || hostsFile == "" {
		return nil, fmt.Errorf("CHARTS_REPO needs CHARTS_SSH_KEY_FILE and CHARTS_KNOWN_HOSTS_FILE")
	}
	endpoint, err := transport.NewEndpoint(url)
	if err != nil {
		return nil, fmt.Errorf("invalid CHARTS_REPO: %w", err)
	}
	if endpoint.Protocol != "ssh" {
		return nil, fmt.Errorf("CHARTS_REPO must be an SSH URL")
	}
	keys, err := ssh.NewPublicKeysFromFile("git", keyFile, "")
	if err != nil {
		return nil, fmt.Errorf("reading CHARTS_SSH_KEY_FILE: %w", err)
	}
	hosts, err := ssh.NewKnownHostsDb(hostsFile)
	if err != nil {
		return nil, fmt.Errorf("reading CHARTS_KNOWN_HOSTS_FILE: %w", err)
	}
	port := endpoint.Port
	if port == 0 {
		port = ssh.DefaultPort
	}
	keys.HostKeyCallback = hosts.HostKeyCallback()
	keys.HostKeyAlgorithms = hosts.HostKeyAlgorithms(fmt.Sprintf("%s:%d", endpoint.Host, port))
	return &Publisher{URL: url, Base: os.Getenv("CHARTS_BASE_BRANCH"), Auth: keys}, nil
}

// Publish pushes the chart to its own branch, replacing the action's previous
// chart in the tree. Publishing the same version again returns the existing
// commit, and a branch holding anything else is never overwritten.
func (p *Publisher) Publish(ctx context.Context, c Change) (*Result, error) {
	ctx, cancel := context.WithTimeout(ctx, publishTimeout)
	defer cancel()

	type outcome struct {
		result *Result
		err    error
	}
	// go-git ignores ctx during the SSH handshake, so a silent server would block
	// the caller. An abandoned attempt cannot push: its context is already done,
	// and its connection closes at the deadline (see proxyOptions).
	done := make(chan outcome, 1)
	go func() {
		result, err := p.publish(ctx, c)
		done <- outcome{result, err}
	}()
	select {
	case o := <-done:
		return o.result, o.err
	case <-ctx.Done():
		return nil, fmt.Errorf("publishing the chart: %w", ctx.Err())
	}
}

func (p *Publisher) publish(ctx context.Context, c Change) (*Result, error) {
	base := p.Base
	if base == "" {
		base = defaultBase
	}
	repo, err := git.CloneContext(ctx, memory.NewStorage(), memfs.New(), &git.CloneOptions{
		URL: p.URL, Auth: p.Auth, Depth: 1, SingleBranch: true, Tags: git.NoTags,
		ReferenceName: plumbing.NewBranchReferenceName(base), ProxyOptions: proxyOptions(ctx),
	})
	if err != nil {
		return nil, fmt.Errorf("cloning the charts repository: %w", err)
	}
	head, err := repo.Head()
	if err != nil {
		return nil, err
	}
	commit, err := commitChart(repo, c)
	if err != nil {
		return nil, err
	}
	dir := chartDir(c)
	same, err := sameChart(repo, head.Hash(), commit, dir)
	if err != nil {
		return nil, err
	}
	if same {
		return nil, ErrNoChange
	}

	branch := fmt.Sprintf("smooth/%s/%s/%s", c.Namespace, c.Name, c.Version)
	existing, err := p.fetchBranch(ctx, repo, branch)
	if err != nil {
		return nil, err
	}
	if !existing.IsZero() {
		same, err := sameChart(repo, existing, commit, dir)
		if err != nil {
			return nil, err
		}
		if !same {
			return nil, fmt.Errorf("%s: %w", branch, ErrConflict)
		}
		return &Result{Branch: branch, Commit: existing.String()}, nil
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	spec := config.RefSpec(fmt.Sprintf("%s:%s", head.Name(), plumbing.NewBranchReferenceName(branch)))
	err = repo.PushContext(ctx, &git.PushOptions{
		RemoteName: remoteName, Auth: p.Auth, RefSpecs: []config.RefSpec{spec}, ProxyOptions: proxyOptions(ctx),
	})
	if err != nil {
		return nil, fmt.Errorf("pushing %s: %w", branch, err)
	}
	return &Result{Branch: branch, Commit: commit.String()}, nil
}

func chartDir(c Change) string { return path.Join("charts", c.Namespace, c.Name) }

// commitChart writes the chart to charts/<namespace>/<name> and commits it.
func commitChart(repo *git.Repository, c Change) (plumbing.Hash, error) {
	files, err := loader.LoadArchiveFiles(bytes.NewReader(c.Archive))
	if err != nil {
		return plumbing.ZeroHash, fmt.Errorf("reading the chart: %w", err)
	}
	tree, err := repo.Worktree()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	dir := chartDir(c)
	if err := util.RemoveAll(tree.Filesystem, dir); err != nil {
		return plumbing.ZeroHash, err
	}
	for _, f := range files {
		if err := util.WriteFile(tree.Filesystem, path.Join(dir, f.Name), f.Data, 0o644); err != nil {
			return plumbing.ZeroHash, err
		}
	}
	if err := tree.AddWithOptions(&git.AddOptions{All: true}); err != nil {
		return plumbing.ZeroHash, err
	}
	message := fmt.Sprintf("Chart for %s/%s %s\n\n"+
		"SmoothAction `%s/%s` was applied to the cluster and worked. This is what it applied.\n\n"+
		"Plan and result in the bucket: `%s/%s/%s/`\n",
		c.Namespace, c.Name, c.Version, c.Namespace, c.Name, c.Namespace, c.Name, c.Version)
	return tree.Commit(message, &git.CommitOptions{
		AllowEmptyCommits: true, // Publish reports an unchanged tree itself
		Author:            &object.Signature{Name: "Smooth Operator", Email: "smooth-operator@localhost", When: time.Now()},
	})
}

// fetchBranch returns the commit of a remote branch, or the zero hash.
func (p *Publisher) fetchBranch(ctx context.Context, repo *git.Repository, branch string) (plumbing.Hash, error) {
	local := plumbing.NewRemoteReferenceName(remoteName, branch)
	spec := config.RefSpec(fmt.Sprintf("+%s:%s", plumbing.NewBranchReferenceName(branch), local))
	err := repo.FetchContext(ctx, &git.FetchOptions{
		RemoteName: remoteName, Auth: p.Auth, Depth: 1, Tags: git.NoTags, RefSpecs: []config.RefSpec{spec},
		ProxyOptions: proxyOptions(ctx),
	})
	if errors.Is(err, git.NoMatchingRefSpecError{}) {
		return plumbing.ZeroHash, nil
	}
	if err != nil && !errors.Is(err, git.NoErrAlreadyUpToDate) {
		return plumbing.ZeroHash, fmt.Errorf("looking for branch %s: %w", branch, err)
	}
	ref, err := repo.Reference(local, true)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return ref.Hash(), nil
}

// sameChart reports whether two commits hold the same files in dir. The rest of
// the tree is ignored, because the base branch moves on between attempts.
func sameChart(repo *git.Repository, a, b plumbing.Hash, dir string) (bool, error) {
	ha, err := treeHash(repo, a, dir)
	if err != nil {
		return false, err
	}
	hb, err := treeHash(repo, b, dir)
	return ha == hb, err
}

// treeHash returns the hash of dir in a commit, or the zero hash if it has none.
func treeHash(repo *git.Repository, commit plumbing.Hash, dir string) (plumbing.Hash, error) {
	c, err := repo.CommitObject(commit)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	root, err := c.Tree()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	tree, err := root.Tree(dir)
	if errors.Is(err, object.ErrDirectoryNotFound) {
		return plumbing.ZeroHash, nil
	}
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return tree.Hash, nil
}
