//go:build integration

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

package integration

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/networking-incubator/coraza-kubernetes-operator/test/framework"
)

// -----------------------------------------------------------------------------
// Vars
// -----------------------------------------------------------------------------

var (
	// fw is the test framework instance, available to all tests in this package.
	fw *framework.Framework
)

// -----------------------------------------------------------------------------
// TestMain
// -----------------------------------------------------------------------------

func TestMain(m *testing.M) {
	var err error
	fw, err = framework.New()
	if err != nil {
		panic(fmt.Sprintf("failed to initialize test framework: %v", err))
	}

	ctx, cancel := context.WithTimeout(context.Background(), framework.DefaultTimeout)
	err = fw.UseOperatorForEngineWrites(ctx)
	cancel()
	if err != nil {
		fw.CleanupMetricsRBAC()
		panic(fmt.Sprintf("failed to configure Engine writes: %v", err))
	}

	// Run tests
	code := m.Run()

	// Cleanup metrics RBAC
	fw.CleanupMetricsRBAC()

	os.Exit(code)
}
