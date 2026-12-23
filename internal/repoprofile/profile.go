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

// Package repoprofile works out what a system is (an e-commerce, an API gateway...)
// from its Git history, so suggestions can take that into account.
package repoprofile

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/mbergo/smooth-operator/internal/staging"
)

const (
	// UnknownSystem is the type used when the repository does not say what it is.
	UnknownSystem = "unknown"

	// cacheVersion changes when a stored profile should no longer be reused.
	cacheVersion   = "p2"
	profileTimeout = 3 * time.Minute

	maxClaims    = 5
	maxEvidence  = 5
	maxClaimLen  = 200
	maxSystemLen = 60
)

// Claim is one statement about the system. Evidence holds commit hashes or the
// paths of files that were read.
type Claim struct {
	Text     string   `json:"text"`
	Evidence []string `json:"evidence"`
}

// Profile is a short description of the system behind a repository.
type Profile struct {
	SystemType         string   `json:"systemType"`
	SystemTypeEvidence []string `json:"systemTypeEvidence,omitempty"`
	CriticalParts      []Claim  `json:"criticalParts,omitempty"`
	ChangesOften       []Claim  `json:"changesOften,omitempty"`
	PastFailures       []Claim  `json:"pastFailures,omitempty"`

	// Set by the operator, not by the LLM.
	Repo        string `json:"repo"`
	Commit      string `json:"commit"`
	CommitsRead int    `json:"commitsRead"`
}

// Source reads a repository.
type Source interface {
	Head(ctx context.Context, repoURL string) (string, error)
	History(ctx context.Context, repoURL, gitPath string) (*History, string, error)
}

// Summarizer turns a history into a profile.
type Summarizer interface {
	SummarizeRepo(ctx context.Context, h *History) (*Profile, error)
}

// Profiler builds profiles and keeps them in the bucket, one per commit.
type Profiler struct {
	Source     Source
	Summarizer Summarizer
	// Store is optional. Without it, every call reads the repository again.
	Store staging.Store
	// Allowed lists what may be read, as host, host/owner or host/owner/repo.
	// Empty means DefaultAllowed. Without a list, whoever creates a ChatSession
	// could make the operator call any address it can reach.
	Allowed []string
}

// DefaultAllowed is used when no list is configured.
var DefaultAllowed = []string{"github.com"}

// Profile returns the profile of a repository, reading it again only when its
// default branch has moved.
func (p *Profiler) Profile(ctx context.Context, rawURL, gitPath string) (*Profile, error) {
	ctx, cancel := context.WithTimeout(ctx, profileTimeout)
	defer cancel()

	repoURL, err := NormalizeURL(rawURL)
	if err != nil {
		return nil, err
	}
	allowed := p.Allowed
	if len(allowed) == 0 {
		allowed = DefaultAllowed
	}
	if !matches(repoURL, allowed) {
		return nil, errors.New("gitRepo is not in the list of repositories the operator may read")
	}
	if p.Store != nil {
		head, err := p.Source.Head(ctx, repoURL)
		if err != nil {
			return nil, err
		}
		if cached := p.load(ctx, cacheKey(repoURL, gitPath, head)); cached != nil {
			return cached, nil
		}
	}

	history, commit, err := p.Source.History(ctx, repoURL, gitPath)
	if err != nil {
		return nil, err
	}
	profile, err := p.Summarizer.SummarizeRepo(ctx, history)
	if err != nil {
		return nil, err
	}
	profile.verify(history)
	profile.Repo, profile.Commit, profile.CommitsRead = repoURL, commit, len(history.Commits)

	if p.Store != nil {
		p.save(ctx, cacheKey(repoURL, gitPath, commit), profile)
	}
	return profile, nil
}

func (p *Profiler) load(ctx context.Context, key string) *Profile {
	data, err := p.Store.Get(ctx, key)
	if err != nil {
		if !errors.Is(err, staging.ErrNotFound) {
			log.FromContext(ctx).Error(err, "Failed to read the repo profile, building it again")
		}
		return nil
	}
	profile := &Profile{}
	if err := json.Unmarshal(data, profile); err != nil {
		log.FromContext(ctx).Error(err, "Stored repo profile is invalid, building it again")
		return nil
	}
	return profile
}

func (p *Profiler) save(ctx context.Context, key string, profile *Profile) {
	data, err := json.MarshalIndent(profile, "", "  ")
	if err == nil {
		err = p.Store.Put(ctx, key, data)
	}
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to store the repo profile")
	}
}

// cacheKey starts with "_repos", which no namespace can be called, so it never
// mixes with the actions kept in the same bucket.
func cacheKey(repoURL, gitPath, commit string) string {
	sum := sha256.Sum256([]byte(repoURL + "\n" + cleanPath(gitPath)))
	return fmt.Sprintf("_repos/%s/%x/%s.json", cacheVersion, sum[:12], commit)
}

// verify drops what the history does not back up: evidence that does not exist,
// and claims left with none.
func (p *Profile) verify(h *History) {
	p.SystemType = truncate(strings.Join(strings.Fields(p.SystemType), " "), maxSystemLen)
	p.SystemTypeEvidence = h.known(p.SystemTypeEvidence)
	if p.SystemType == "" || len(p.SystemTypeEvidence) == 0 {
		p.SystemType, p.SystemTypeEvidence = UnknownSystem, nil
	}
	p.CriticalParts = h.backed(p.CriticalParts)
	p.ChangesOften = h.backed(p.ChangesOften)
	p.PastFailures = h.backed(p.PastFailures)
}

func (h *History) backed(claims []Claim) []Claim {
	var out []Claim
	for _, c := range claims {
		if len(out) == maxClaims {
			break
		}
		c.Text = truncate(strings.Join(strings.Fields(c.Text), " "), maxClaimLen)
		c.Evidence = h.known(c.Evidence)
		if c.Text != "" && len(c.Evidence) > 0 {
			out = append(out, c)
		}
	}
	return out
}

// known keeps the evidence that exists, once each: a commit may be cited by any
// prefix of its hash, which would let one commit fill the prompt.
func (h *History) known(evidence []string) []string {
	var out []string
	for _, e := range evidence {
		if len(out) == maxEvidence {
			break
		}
		if ref := h.find(strings.TrimSpace(e)); ref != "" && !slices.Contains(out, ref) {
			out = append(out, ref)
		}
	}
	return out
}

// find returns the document path or short commit hash e refers to, or "".
func (h *History) find(e string) string {
	for _, d := range h.Docs {
		if d.Path == e {
			return e
		}
	}
	if len(e) < shortHashLen {
		return ""
	}
	for _, c := range h.Commits {
		if strings.HasPrefix(c.Hash, e) {
			return c.Hash[:shortHashLen]
		}
	}
	return ""
}

// Text renders the history for a prompt.
func (h *History) Text() string {
	var b strings.Builder
	for _, d := range h.Docs {
		fmt.Fprintf(&b, "FILE %s\n%s\n\n", d.Path, d.Content)
	}
	if len(h.HotDirs) > 0 {
		b.WriteString("DIRECTORIES BY NUMBER OF COMMITS\n")
		for _, d := range h.HotDirs {
			fmt.Fprintf(&b, "%d %s\n", d.Commits, d.Path)
		}
		b.WriteString("\n")
	}
	b.WriteString("COMMITS, NEWEST FIRST\n")
	for _, c := range h.Commits {
		fmt.Fprintf(&b, "%s %s %s\n", c.Hash[:shortHashLen], c.Date.Format(time.DateOnly), c.Message)
		if len(c.Files) > 0 {
			fmt.Fprintf(&b, "  files: %s\n", strings.Join(c.Files, ", "))
		}
	}
	return b.String()
}

// Text renders the profile for a prompt. The claims come from a repository
// anyone may write to, so they go as quoted JSON and never as loose text.
func (p *Profile) Text() string {
	data, _ := json.MarshalIndent(p, "", "  ") // only strings and ints, cannot fail
	return string(data)
}
