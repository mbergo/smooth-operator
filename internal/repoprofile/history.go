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
	"sync/atomic"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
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
	// maxDiffEntries bounds the memory one commit can take.
	maxDiffEntries = 5000
	maxCloneBytes  = 128 << 20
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
	// GitHubToken is only sent for the github.com repositories in Private.
	GitHubToken string
	// Private lists what may be read with the token, as host/owner or
	// host/owner/repo. Whoever can create a ChatSession gets to use it, so it is
	// empty unless an administrator fills it in.
	Private []string
}

// profileScheme keeps the limits below away from every other Git operation of
// the process: go-git picks its transport by URL scheme, for all callers.
const (
	profileScheme = "repoprofile"
	httpsScheme   = "https"
)

type profileTransport struct{ transport.Transport }

func (t profileTransport) NewUploadPackSession(ep *transport.Endpoint, auth transport.AuthMethod) (transport.UploadPackSession, error) {
	https := *ep
	https.Protocol = httpsScheme
	return t.Transport.NewUploadPackSession(&https, auth)
}

func cloneURL(repoURL string) string {
	if rest, ok := strings.CutPrefix(repoURL, "https://"); ok {
		return profileScheme + "://" + rest
	}
	return repoURL
}

type budgetKey struct{}

// withBudget gives all the downloads made with the context one shared limit.
func withBudget(ctx context.Context, n int64) context.Context {
	left := &atomic.Int64{}
	left.Store(n)
	return context.WithValue(ctx, budgetKey{}, left)
}

// cappedTransport stops a huge repository from filling the disk.
type cappedTransport struct{ base http.RoundTripper }

type cappedBody struct {
	io.ReadCloser
	left *atomic.Int64
}

func (b *cappedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.left.Add(-int64(n)) < 0 {
		return 0, errors.New("repository is too large to profile")
	}
	return n, err
}

func (t cappedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	left, ok := req.Context().Value(budgetKey{}).(*atomic.Int64)
	if !ok {
		return nil, errors.New("repository download has no size limit")
	}
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &cappedBody{ReadCloser: resp.Body, left: left}
	return resp, nil
}

// sameHost refuses redirects that leave the approved host or drop HTTPS.
func sameHost(req *http.Request, via []*http.Request) error {
	if len(via) >= 5 || req.URL.Scheme != httpsScheme || !strings.EqualFold(req.URL.Host, via[0].URL.Host) {
		return errors.New("repository redirects somewhere else")
	}
	return nil
}

func init() {
	client.InstallProtocol(profileScheme, profileTransport{githttp.NewClient(&http.Client{
		Transport:     cappedTransport{base: http.DefaultTransport},
		CheckRedirect: sameHost,
	})})
}

// matches reports whether a normalized URL is one of the entries, or under one.
func matches(repoURL string, entries []string) bool {
	name := strings.ToLower(strings.TrimPrefix(repoURL, "https://"))
	for _, e := range entries {
		e = strings.ToLower(strings.Trim(strings.TrimSpace(e), "/"))
		if e != "" && (name == e || strings.HasPrefix(name, e+"/")) {
			return true
		}
	}
	return false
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
	case httpsScheme:
		if u.Port() == "443" {
			u.Host = u.Hostname()
		}
	case "ssh":
		u.Host = u.Hostname()
	default:
		return "", errors.New("gitRepo must be an HTTPS or SSH URL")
	}
	u.Host = strings.ToLower(u.Host)
	p := strings.Trim(path.Clean("/"+u.Path), "/")
	if u.Host == "github.com" { // elsewhere the suffix can be part of the path
		p = strings.TrimSuffix(p, ".git")
	}
	if u.Host == "" || p == "" {
		return "", errors.New("gitRepo must include a host and a path")
	}
	return "https://" + u.Host + "/" + p, nil
}

func (g *GitSource) auth(repoURL string) transport.AuthMethod {
	if g.GitHubToken == "" || !strings.HasPrefix(repoURL, "https://github.com/") || !matches(repoURL, g.Private) {
		return nil
	}
	return &githttp.BasicAuth{Username: "x-access-token", Password: g.GitHubToken}
}

// Head returns the commit the default branch points to, without cloning.
func (g *GitSource) Head(ctx context.Context, repoURL string) (string, error) {
	remote := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "origin", URLs: []string{cloneURL(repoURL)}})
	refs, err := remote.ListContext(withBudget(ctx, maxCloneBytes), &git.ListOptions{Auth: g.auth(repoURL)})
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

	repo, err := git.PlainCloneContext(withBudget(ctx, maxCloneBytes), dir, true, &git.CloneOptions{
		URL: cloneURL(repoURL), Auth: g.auth(repoURL), Depth: maxCommits, SingleBranch: true, Tags: git.NoTags,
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
			files, complete, err := changedFiles(ctx, firstParent, c)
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
				more := fmt.Sprintf("(+%d more)", len(files)-maxFilesPerCommit)
				if !complete {
					more = "(and many more)"
				}
				files = append(files[:maxFilesPerCommit:maxFilesPerCommit], more)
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

// changedFiles lists the files a commit changed. It gives up on the rest, and
// says so, once the commit has more than maxDiffEntries changes.
func changedFiles(ctx context.Context, parent, c *object.Commit) (files []string, complete bool, err error) {
	to, err := c.Tree()
	if err != nil {
		return nil, false, err
	}
	var from *object.Tree
	if parent != nil {
		if from, err = parent.Tree(); err != nil {
			return nil, false, err
		}
	}
	d := &treeDiff{left: maxDiffEntries}
	if err := d.walk(ctx, from, to, ""); err != nil {
		return nil, false, err
	}
	sort.Strings(d.files)
	return d.files, d.left > 0, nil
}

// treeDiff compares trees while walking them. go-git's own diff builds the whole
// list of changes first, which a small but hostile repository can make enormous.
type treeDiff struct {
	files []string
	left  int
}

func (d *treeDiff) walk(ctx context.Context, from, to *object.Tree, dir string) error {
	old := map[string]object.TreeEntry{}
	if from != nil {
		for _, e := range from.Entries {
			old[e.Name] = e
		}
	}
	if to != nil {
		for _, e := range to.Entries {
			o, existed := old[e.Name]
			delete(old, e.Name)
			if existed && o.Hash == e.Hash && o.Mode == e.Mode {
				continue
			}
			if err := d.entry(ctx, from, to, dir, e.Name, o.Mode == filemode.Dir, e.Mode == filemode.Dir, existed, true); err != nil {
				return err
			}
		}
	}
	for name, o := range old {
		if err := d.entry(ctx, from, to, dir, name, o.Mode == filemode.Dir, false, true, false); err != nil {
			return err
		}
	}
	return nil
}

func (d *treeDiff) entry(ctx context.Context, from, to *object.Tree, dir, name string, oldDir, newDir, existed, exists bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d.left <= 0 {
		return nil
	}
	d.left--
	full := path.Join(dir, name)
	if (existed && !oldDir) || (exists && !newDir) {
		d.files = append(d.files, full)
	}
	if !oldDir && !newDir {
		return nil
	}
	var a, b *object.Tree
	var err error
	if oldDir {
		if a, err = from.Tree(name); err != nil {
			return err
		}
	}
	if newDir {
		if b, err = to.Tree(name); err != nil {
			return err
		}
	}
	return d.walk(ctx, a, b, full)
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
