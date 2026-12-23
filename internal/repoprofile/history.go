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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"sort"
	"strings"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/memory"
)

const (
	maxCommits        = 200
	maxFilesPerCommit = 20
	maxMessageBytes   = 300
	maxDocBytes       = 4096
	maxHotDirs        = 15
	maxCloneBytes     = 128 << 20
	// maxLogBytes keeps the history well inside the context of the LLM.
	maxLogBytes  = 48 << 10
	shortHashLen = 10
)

// docNames are the files that say what a system is, besides its history.
var docNames = []string{
	"readme.md", "readme", "readme.rst", "readme.txt",
	"go.mod", "package.json", "requirements.txt", "pyproject.toml", "cargo.toml",
	"pom.xml", "build.gradle", "composer.json", "gemfile", "dockerfile", "chart.yaml",
}

// Commit is one entry of the history. The author is left out on purpose: it says
// nothing about the system and would send personal data to the LLM.
type Commit struct {
	Hash    string
	Date    time.Time
	Message string
	Files   []string
}

// Doc is a file excerpt.
type Doc struct {
	Path    string
	Content string
}

// HotDir counts how many of the commits read touched a directory.
type HotDir struct {
	Path    string
	Commits int
}

// History is what the repository says about the system.
type History struct {
	Commits []Commit
	Docs    []Doc
	HotDirs []HotDir
}

// GitSource reads repositories over HTTPS.
type GitSource struct {
	// GitHubToken is sent to github.com only. Empty means anonymous access.
	GitHubToken string
}

// cappedTransport stops a huge repository from filling the disk.
type cappedTransport struct{ base http.RoundTripper }

type cappedBody struct {
	io.ReadCloser
	left int64
}

func (b *cappedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		return 0, fmt.Errorf("repository is larger than %d MiB", maxCloneBytes>>20)
	}
	return n, err
}

func (t cappedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &cappedBody{ReadCloser: resp.Body, left: maxCloneBytes}
	return resp, nil
}

func init() {
	client.InstallProtocol("https", githttp.NewClient(&http.Client{
		Transport: cappedTransport{base: http.DefaultTransport},
	}))
}

var scpURL = regexp.MustCompile(`^[\w.-]+@([\w.-]+):(.+)$`)

// NormalizeURL turns the HTTPS and SSH spellings of a repository into one HTTPS
// URL without credentials. Anything else, such as a local path, is refused.
func NormalizeURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if m := scpURL.FindStringSubmatch(raw); m != nil {
		raw = "https://" + m[1] + "/" + m[2]
	}
	u, err := url.Parse(raw)
	if err != nil {
		// The parse error quotes the URL, which may carry a password.
		return "", errors.New("gitRepo is not a valid URL")
	}
	switch u.Scheme {
	case "https":
	case "ssh":
		u.Host = u.Hostname()
	default:
		return "", errors.New("gitRepo must be an HTTPS or SSH URL")
	}
	p := strings.TrimSuffix(strings.Trim(path.Clean("/"+u.Path), "/"), ".git")
	if u.Host == "" || p == "" {
		return "", errors.New("gitRepo must include a host and a path")
	}
	return "https://" + strings.ToLower(u.Host) + "/" + p, nil
}

func (g *GitSource) auth(repoURL string) transport.AuthMethod {
	if g.GitHubToken == "" || !strings.HasPrefix(repoURL, "https://github.com/") {
		return nil
	}
	return &githttp.BasicAuth{Username: "x-access-token", Password: g.GitHubToken}
}

// Head returns the commit the default branch points to, without cloning.
func (g *GitSource) Head(ctx context.Context, repoURL string) (string, error) {
	remote := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "origin", URLs: []string{repoURL}})
	refs, err := remote.ListContext(ctx, &git.ListOptions{Auth: g.auth(repoURL)})
	if err != nil {
		return "", fmt.Errorf("list refs: %w", err)
	}
	byName := map[plumbing.ReferenceName]*plumbing.Reference{}
	for _, ref := range refs {
		byName[ref.Name()] = ref
	}
	head := byName[plumbing.HEAD]
	if head != nil && head.Type() == plumbing.SymbolicReference {
		head = byName[head.Target()]
	}
	if head == nil {
		return "", errors.New("repository has no default branch")
	}
	return head.Hash().String(), nil
}

// History clones the most recent part of the default branch to a temporary
// directory, reads it and removes the clone. It also returns the commit it read.
func (g *GitSource) History(ctx context.Context, repoURL, gitPath string) (*History, string, error) {
	dir, err := os.MkdirTemp("", "repo-profile-")
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()

	repo, err := git.PlainCloneContext(ctx, dir, true, &git.CloneOptions{
		URL: repoURL, Auth: g.auth(repoURL), Depth: maxCommits, SingleBranch: true, Tags: git.NoTags,
	})
	if err != nil {
		return nil, "", fmt.Errorf("clone: %w", err)
	}
	ref, err := repo.Head()
	if err != nil {
		return nil, "", fmt.Errorf("resolve HEAD: %w", err)
	}
	head, err := repo.CommitObject(ref.Hash())
	if err != nil {
		return nil, "", fmt.Errorf("read HEAD: %w", err)
	}
	tree, err := head.Tree()
	if err != nil {
		return nil, "", fmt.Errorf("read tree: %w", err)
	}

	h := &History{Docs: readDocs(tree, gitPath)}
	if err := h.walk(ctx, repo, head); err != nil {
		return nil, "", err
	}
	return h, head.Hash.String(), nil
}

// walk reads commits newest first. go-git's own log fails at the edge of a
// shallow clone, where parents are named but were not downloaded.
func (h *History) walk(ctx context.Context, repo *git.Repository, head *object.Commit) error {
	seen := map[plumbing.Hash]bool{head.Hash: true}
	queue := []*object.Commit{head}
	dirs := map[string]int{}
	size := 0

	for len(queue) > 0 && len(h.Commits) < maxCommits && size < maxLogBytes {
		if err := ctx.Err(); err != nil {
			return err
		}
		sort.SliceStable(queue, func(i, j int) bool {
			return queue[i].Committer.When.After(queue[j].Committer.When)
		})
		c := queue[0]
		queue = queue[1:]

		var firstParent *object.Commit
		for i, ph := range c.ParentHashes {
			parent, err := repo.CommitObject(ph)
			if errors.Is(err, plumbing.ErrObjectNotFound) {
				continue
			}
			if err != nil {
				return fmt.Errorf("read commit %s: %w", ph, err)
			}
			if i == 0 {
				firstParent = parent
			}
			if !seen[ph] {
				seen[ph] = true
				queue = append(queue, parent)
			}
		}

		entry := Commit{
			Hash:    c.Hash.String(),
			Date:    c.Committer.When.UTC(),
			Message: truncate(strings.Join(strings.Fields(c.Message), " "), maxMessageBytes),
		}
		// Merges repeat what their branch already shows, and at the shallow edge
		// the diff is unknown.
		if len(c.ParentHashes) == 0 || (len(c.ParentHashes) == 1 && firstParent != nil) {
			files, err := changedFiles(ctx, firstParent, c)
			if err != nil {
				return fmt.Errorf("diff %s: %w", c.Hash, err)
			}
			touched := map[string]bool{}
			for _, f := range files {
				touched[path.Dir(f)] = true
			}
			for d := range touched {
				dirs[d]++
			}
			if len(files) > maxFilesPerCommit {
				files = append(files[:maxFilesPerCommit:maxFilesPerCommit],
					fmt.Sprintf("(+%d more)", len(files)-maxFilesPerCommit))
			}
			entry.Files = files
		}
		h.Commits = append(h.Commits, entry)
		size += len(entry.Message) + len(strings.Join(entry.Files, ", "))
	}

	for d, n := range dirs {
		h.HotDirs = append(h.HotDirs, HotDir{Path: d, Commits: n})
	}
	sort.Slice(h.HotDirs, func(i, j int) bool {
		if h.HotDirs[i].Commits != h.HotDirs[j].Commits {
			return h.HotDirs[i].Commits > h.HotDirs[j].Commits
		}
		return h.HotDirs[i].Path < h.HotDirs[j].Path
	})
	if len(h.HotDirs) > maxHotDirs {
		h.HotDirs = h.HotDirs[:maxHotDirs]
	}
	return nil
}

func changedFiles(ctx context.Context, parent, c *object.Commit) ([]string, error) {
	to, err := c.Tree()
	if err != nil {
		return nil, err
	}
	var from *object.Tree
	if parent != nil {
		if from, err = parent.Tree(); err != nil {
			return nil, err
		}
	}
	changes, err := object.DiffTreeContext(ctx, from, to)
	if err != nil {
		return nil, err
	}
	files := make([]string, 0, len(changes))
	for _, ch := range changes {
		name := ch.To.Name
		if name == "" {
			name = ch.From.Name
		}
		files = append(files, name)
	}
	sort.Strings(files)
	return files, nil
}

// readDocs reads the known files at the root and in the app's own directory.
func readDocs(root *object.Tree, gitPath string) []Doc {
	dirs := []string{""}
	if p := cleanPath(gitPath); p != "" {
		dirs = append(dirs, p)
	}
	var docs []Doc
	for _, dir := range dirs {
		tree := root
		if dir != "" {
			sub, err := root.Tree(dir)
			if err != nil {
				continue // gitPath may not exist yet
			}
			tree = sub
		}
		for _, want := range docNames {
			for _, e := range tree.Entries {
				if !e.Mode.IsRegular() || !strings.EqualFold(e.Name, want) {
					continue
				}
				if content, ok := readBlob(tree, e.Name); ok {
					docs = append(docs, Doc{Path: path.Join(dir, e.Name), Content: content})
				}
			}
		}
	}
	return docs
}

func readBlob(tree *object.Tree, name string) (string, bool) {
	f, err := tree.File(name)
	if err != nil {
		return "", false
	}
	r, err := f.Reader()
	if err != nil {
		return "", false
	}
	defer func() { _ = r.Close() }()
	b, err := io.ReadAll(io.LimitReader(r, maxDocBytes+1))
	if err != nil {
		return "", false
	}
	return truncate(string(b), maxDocBytes), true
}

func cleanPath(p string) string {
	return strings.Trim(path.Clean("/"+p), "/")
}

func truncate(s string, limit int) string {
	if len(s) > limit {
		s = s[:limit] + "..."
	}
	return strings.ToValidUTF8(s, "")
}
