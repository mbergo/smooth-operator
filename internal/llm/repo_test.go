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

package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mbergo/smooth-operator/internal/collector"
	"github.com/mbergo/smooth-operator/internal/repoprofile"
)

func fakeLLM(t *testing.T, answer string, sent *string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		*sent = string(body)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": answer}}},
		})
	}))
	t.Cleanup(srv.Close)
	c, err := NewClient(ClientOptions{APIKey: "test", BaseURL: srv.URL, Enabled: true, MaxRequestsPerMinute: 10})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSummarizeRepo(t *testing.T) {
	var sent string
	c := fakeLLM(t, `{"systemType":"API gateway","systemTypeEvidence":["README.md"]}`, &sent)
	p, err := c.SummarizeRepo(context.Background(), &repoprofile.History{
		Commits: []repoprofile.Commit{{Hash: "abcdef0123456789", Message: "add rate limit plugin"}},
	})
	if err != nil || p.SystemType != "API gateway" {
		t.Fatalf("got %+v, %v", p, err)
	}
	if !strings.Contains(sent, "add rate limit plugin") {
		t.Error("history was not sent")
	}
}

func TestPlanPromptCarriesTheProfile(t *testing.T) {
	var sent string
	c := fakeLLM(t, `{"confidence":0.5,"risk":"low"}`, &sent)
	agg := &collector.AggregatedContext{ClusterContext: &collector.ClusterContext{TargetNamespace: "shop"}}
	profile := &repoprofile.Profile{SystemType: "e-commerce",
		PastFailures: []repoprofile.Claim{{Text: "checkout timed out", Evidence: []string{"abcdef0123"}}}}

	if _, err := c.GeneratePlan(context.Background(), "scale", agg, profile); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"e-commerce", "checkout timed out", "abcdef0123"} {
		if !strings.Contains(sent, want) {
			t.Errorf("prompt is missing %q", want)
		}
	}
	if _, err := c.GeneratePlan(context.Background(), "scale", agg, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sent, "SYSTEM PROFILE") {
		t.Error("prompt mentions a profile that does not exist")
	}
}
