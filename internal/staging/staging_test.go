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

package staging

import (
	"context"
	"strings"
	"testing"
)

// memStore is an in-memory Store used to exercise versioning without S3.
type memStore struct {
	objects map[string][]byte
}

func newMemStore() *memStore { return &memStore{objects: map[string][]byte{}} }

func (m *memStore) Put(_ context.Context, key string, data []byte) error {
	m.objects[key] = data
	return nil
}

func (m *memStore) ChildPrefixes(_ context.Context, prefix string) ([]string, error) {
	set := map[string]struct{}{}
	for k := range m.objects {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		rest := k[len(prefix):]
		if i := strings.Index(rest, "/"); i >= 0 {
			set[prefix+rest[:i+1]] = struct{}{}
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	return out, nil
}

func TestNextVersion(t *testing.T) {
	ctx := context.Background()
	s := newMemStore()
	base := "default/act-1/"

	// Empty bucket -> v1.
	v, err := NextVersion(ctx, s, base)
	if err != nil {
		t.Fatalf("NextVersion: %v", err)
	}
	if v != "v1" {
		t.Fatalf("expected v1, got %s", v)
	}

	// With v1 present -> v2.
	_ = s.Put(ctx, base+"v1/plan.json", []byte("{}"))
	v, err = NextVersion(ctx, s, base)
	if err != nil {
		t.Fatalf("NextVersion: %v", err)
	}
	if v != "v2" {
		t.Fatalf("expected v2, got %s", v)
	}

	// Highest wins even if lower ones also exist and are out of order.
	_ = s.Put(ctx, base+"v2/plan.json", []byte("{}"))
	_ = s.Put(ctx, base+"v5/plan.json", []byte("{}"))
	v, err = NextVersion(ctx, s, base)
	if err != nil {
		t.Fatalf("NextVersion: %v", err)
	}
	if v != "v6" {
		t.Fatalf("expected v6, got %s", v)
	}

	// A different action is versioned independently.
	v, err = NextVersion(ctx, s, "default/act-2/")
	if err != nil {
		t.Fatalf("NextVersion: %v", err)
	}
	if v != "v1" {
		t.Fatalf("expected v1 for a fresh action, got %s", v)
	}
}
