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

package chart

import (
	"bytes"
	"strings"
	"testing"

	"helm.sh/helm/v3/pkg/chart/loader"
)

const configMap = `apiVersion: v1
kind: ConfigMap
metadata:
  name: rules
  namespace: shop
data:
  # Prometheus-style templating must survive Helm untouched.
  alert: 'high load on {{ $labels.instance }} {{"{{"}} }}'
`

const deployment = `apiVersion: apps/v1
kind: Deployment
metadata:
  name: web
  namespace: shop
spec:
  replicas: 3
`

func TestCompile(t *testing.T) {
	file, archive, err := Compile("fix-web", "v12", []string{configMap, deployment, deployment})
	if err != nil {
		t.Fatal(err)
	}
	if file != "fix-web-0.12.0.tgz" {
		t.Errorf("file name = %q", file)
	}
	c, err := loader.LoadArchive(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	// Two manifests of the same kind must not overwrite each other.
	if len(c.Templates) != 3 {
		t.Errorf("got %d templates, want 3", len(c.Templates))
	}
}

func TestCompilePackagesOnlyTheAppliedDocument(t *testing.T) {
	_, archive, err := Compile("fix-web", "v1", []string{deployment + "---\n" + configMap})
	if err != nil {
		t.Fatal(err)
	}
	c, err := loader.LoadArchive(bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(c.Templates[0].Data), "ConfigMap") {
		t.Error("chart contains a document the executor never applied")
	}
}

func TestCompileRejectsBadInput(t *testing.T) {
	for name, manifests := range map[string][]string{
		"no manifests": nil,
		"invalid YAML": {"kind: [unclosed"},
	} {
		if _, _, err := Compile("fix-web", "v1", manifests); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestVerifyCatchesAChartThatRendersSomethingElse(t *testing.T) {
	_, archive, err := Compile("fix-web", "v1", []string{deployment})
	if err != nil {
		t.Fatal(err)
	}
	other, err := decode(configMap)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]interface{}{"fix-web/templates/00-deployment.yaml": other.Object}
	if err := verify(archive, want); err == nil {
		t.Error("expected a mismatch to be reported")
	}
}

func TestHasSecret(t *testing.T) {
	const service = "apiVersion: v1\nkind: Service\nmetadata:\n  name: a\n"
	for name, tc := range map[string]struct {
		manifest string
		want     bool
	}{
		"service":    {service, false},
		"secret":     {"apiVersion: v1\nkind: Secret\nmetadata:\n  name: a\n", true},
		"list":       {"apiVersion: v1\nkind: List\nitems:\n- apiVersion: v1\n  kind: Secret\n", true},
		"nested":     {"apiVersion: v1\nkind: List\nitems:\n- kind: List\n  items:\n  - kind: Secret\n", true},
		"not a list": {"apiVersion: x/v1\nkind: Menu\nitems:\n- kind: Secret\n", false},
		"broken":     {"a: [", true},
	} {
		if got := HasSecret([]string{service, tc.manifest}); got != tc.want {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
