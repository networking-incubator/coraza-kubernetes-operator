/*
Copyright Coraza Kubernetes Operator contributors.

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

// This file has no build tag on purpose: it runs with the unit tests, so the
// documented collector cannot drift from the one the e2e suite verifies.

package e2e

import (
	"bytes"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// collectorSpec returns the spec of the OpenTelemetryCollector in a multi-document manifest.
func collectorSpec(t *testing.T, path string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	for _, doc := range bytes.Split(raw, []byte("\n---\n")) {
		var obj map[string]any
		require.NoError(t, yaml.Unmarshal(doc, &obj), path)
		if obj["kind"] == "OpenTelemetryCollector" {
			return obj["spec"].(map[string]any)
		}
	}
	require.FailNow(t, "no OpenTelemetryCollector", path)
	return nil
}

func TestWAFCollectorDocSampleMatchesFixture(t *testing.T) {
	doc := collectorSpec(t, "../../docs/assets/samples/waf-collector.yaml")
	fixture := collectorSpec(t, "testdata/central-als/10-otel-collector.yaml")
	require.Equal(t, fixture["image"], doc["image"], "collector image")
	require.Equal(t, fixture["config"], doc["config"], "collector pipeline")
}
