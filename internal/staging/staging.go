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

// Package staging writes a SmoothAction's plan and execution result to an
// S3-compatible bucket (SeaweedFS), one immutable version per execution. It is
// the "manobra" area: nothing is overwritten, and the repository/Helm/PR steps
// read from here only once a version is known to work.
package staging

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Store is the minimal object-store surface the reconciler needs. It is an
// interface so tests can inject an in-memory fake instead of reaching S3.
type Store interface {
	// Put writes data at key (relative to the bucket root). It overwrites the
	// key if it exists; callers pick version-scoped keys so that never happens
	// in normal operation.
	Put(ctx context.Context, key string, data []byte) error
	// Get reads key. It returns ErrNotFound when the key does not exist.
	Get(ctx context.Context, key string) ([]byte, error)
	// ChildPrefixes lists the immediate "subdirectory" names directly under
	// prefix (S3 common prefixes with "/" as delimiter), without the trailing
	// slash. prefix should end in "/".
	ChildPrefixes(ctx context.Context, prefix string) ([]string, error)
}

// ErrNotFound is returned by Get when the key does not exist.
var ErrNotFound = errors.New("object not found")

// maxObjectBytes bounds what Get reads into memory. A chart is a compressed copy
// of patches that fit in one Kubernetes object, so it stays well below this.
const maxObjectBytes = 4 << 20

var versionRe = regexp.MustCompile(`^v(\d+)$`)

// NextVersion returns the next "vN" name directly under actionPrefix (which
// should end in "/"): v1 when empty, otherwise one past the highest existing N.
func NextVersion(ctx context.Context, s Store, actionPrefix string) (string, error) {
	children, err := s.ChildPrefixes(ctx, actionPrefix)
	if err != nil {
		return "", err
	}
	max := 0
	for _, c := range children {
		c = strings.TrimSuffix(strings.TrimPrefix(c, actionPrefix), "/")
		if m := versionRe.FindStringSubmatch(c); m != nil {
			if n, _ := strconv.Atoi(m[1]); n > max {
				max = n
			}
		}
	}
	return fmt.Sprintf("v%d", max+1), nil
}

// S3Store is a tiny, dependency-free S3 client that speaks just enough of the
// API (PutObject, ListObjectsV2) for staging, signed with AWS SigV4.
type S3Store struct {
	Client   *http.Client
	Endpoint string // host, e.g. "s3.sm4.tech"
	Scheme   string // "https" (default) or "http"
	Region   string // e.g. "us-east-1"
	Bucket   string // e.g. "main"
	access   string
	secret   string
}

// NewFromEnv builds an S3Store from the environment, or returns (nil, nil) when
// staging is not configured so the caller can run without it. It reads
// S3_ENDPOINT, S3_BUCKET, AWS_REGION, AWS_ACCESS_KEY_ID and
// AWS_SECRET_ACCESS_KEY.
func NewFromEnv() (*S3Store, error) {
	bucket := os.Getenv("S3_BUCKET")
	access := os.Getenv("AWS_ACCESS_KEY_ID")
	secret := os.Getenv("AWS_SECRET_ACCESS_KEY")
	if bucket == "" || access == "" || secret == "" {
		return nil, nil
	}
	endpoint := os.Getenv("S3_ENDPOINT")
	if endpoint == "" {
		return nil, fmt.Errorf("S3_BUCKET set but S3_ENDPOINT is empty")
	}
	scheme := "https"
	if strings.HasPrefix(endpoint, "http://") {
		scheme = "http"
	}
	endpoint = strings.TrimPrefix(strings.TrimPrefix(endpoint, "https://"), "http://")
	endpoint = strings.TrimSuffix(endpoint, "/")
	region := os.Getenv("AWS_REGION")
	if region == "" {
		region = "us-east-1"
	}
	return &S3Store{
		Client:   &http.Client{Timeout: 30 * time.Second},
		Endpoint: endpoint,
		Scheme:   scheme,
		Region:   region,
		Bucket:   bucket,
		access:   access,
		secret:   secret,
	}, nil
}

func (s *S3Store) scheme() string {
	if s.Scheme == "" {
		return "https"
	}
	return s.Scheme
}

// Put implements Store.
func (s *S3Store) Put(ctx context.Context, key string, data []byte) error {
	u := &url.URL{Scheme: s.scheme(), Host: s.Endpoint, Path: "/" + s.Bucket + "/" + key}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), strings.NewReader(string(data)))
	if err != nil {
		return err
	}
	s.sign(req, data)
	resp, err := s.Client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return fmt.Errorf("put %q: HTTP %d: %s", key, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return nil
}

// Get implements Store.
func (s *S3Store) Get(ctx context.Context, key string) ([]byte, error) {
	u := &url.URL{Scheme: s.scheme(), Host: s.Endpoint, Path: "/" + s.Bucket + "/" + key}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	s.sign(req, nil)
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrNotFound
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxObjectBytes+1))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("get %q: HTTP %d", key, resp.StatusCode)
	}
	if len(body) > maxObjectBytes {
		return nil, fmt.Errorf("get %q: larger than %d bytes", key, maxObjectBytes)
	}
	return body, nil
}

var prefixTagRe = regexp.MustCompile(`<Prefix>([^<]*)</Prefix>`)

// ChildPrefixes implements Store using ListObjectsV2 with a "/" delimiter.
func (s *S3Store) ChildPrefixes(ctx context.Context, prefix string) ([]string, error) {
	q := url.Values{}
	q.Set("list-type", "2")
	q.Set("delimiter", "/")
	q.Set("prefix", prefix)
	u := &url.URL{Scheme: s.scheme(), Host: s.Endpoint, Path: "/" + s.Bucket, RawQuery: q.Encode()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	s.sign(req, nil)
	resp, err := s.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("list %q: HTTP %d: %s", prefix, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out []string
	// Only CommonPrefixes carry the "directory" names; the listing's own top
	// <Prefix> echoes the request, so skip anything equal to prefix.
	for _, m := range prefixTagRe.FindAllStringSubmatch(string(body), -1) {
		if m[1] != "" && m[1] != prefix {
			out = append(out, m[1])
		}
	}
	return out, nil
}

// sign adds the SigV4 Authorization header for a path-style S3 request.
func (s *S3Store) sign(req *http.Request, body []byte) {
	const service = "s3"
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadHash := hex.EncodeToString(sha256sum(body))

	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	canonicalQuery := canonicalizeQuery(req.URL.Query())

	headers := map[string]string{
		"host":                 req.URL.Host,
		"x-amz-content-sha256": payloadHash,
		"x-amz-date":           amzDate,
	}
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHeaders strings.Builder
	for _, n := range names {
		canonHeaders.WriteString(n)
		canonHeaders.WriteString(":")
		canonHeaders.WriteString(headers[n])
		canonHeaders.WriteString("\n")
	}
	signedHeaders := strings.Join(names, ";")

	canonicalRequest := strings.Join([]string{
		req.Method, canonicalURI, canonicalQuery, canonHeaders.String(), signedHeaders, payloadHash,
	}, "\n")

	scope := strings.Join([]string{dateStamp, s.Region, service, "aws4_request"}, "/")
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256", amzDate, scope, hex.EncodeToString(sha256sum([]byte(canonicalRequest))),
	}, "\n")

	kDate := hmacSHA256([]byte("AWS4"+s.secret), dateStamp)
	kRegion := hmacSHA256(kDate, s.Region)
	kService := hmacSHA256(kRegion, service)
	kSigning := hmacSHA256(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(kSigning, stringToSign))

	req.Header.Set("x-amz-date", amzDate)
	req.Header.Set("x-amz-content-sha256", payloadHash)
	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s.access, scope, signedHeaders, signature))
}

func canonicalizeQuery(v url.Values) string {
	keys := make([]string, 0, len(v))
	for k := range v {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vals := append([]string(nil), v[k]...)
		sort.Strings(vals)
		for _, val := range vals {
			parts = append(parts, url.QueryEscape(k)+"="+url.QueryEscape(val))
		}
	}
	return strings.Join(parts, "&")
}

func sha256sum(b []byte) []byte {
	h := sha256.New()
	h.Write(b)
	return h.Sum(nil)
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}
