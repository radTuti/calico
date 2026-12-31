// Copyright (c) 2026 Tigera, Inc. All rights reserved.

// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package calico

import (
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/projectcalico/calico/release/internal/charts"
	"github.com/projectcalico/calico/release/internal/images"
	"github.com/projectcalico/calico/release/internal/operator"
	"github.com/projectcalico/calico/release/internal/plan"
)

// requiredOpts returns the bare-minimum opts needed for NewManager to pass
// its constructor-level required-field checks. Tests layer additional opts
// on top to exercise specific behaviour.
func requiredOpts() []Option {
	return []Option{
		WithRepoRoot("/tmp"),
		WithRepo("projectcalico", "calico", "origin"),
	}
}

func TestNewManager(t *testing.T) {
	// The defaults are a release's steps, so a flag left unset changes nothing.
	t.Run("steps default to a release's", func(t *testing.T) {
		m, err := NewManager(requiredOpts()...)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		checks := []struct {
			step string
			got  bool
			want bool
		}{
			{"validate", m.validate, true},
			{"validateBranch", m.validateBranch, true},
			{"images", m.images, true},
			{"archiveImages", m.archiveImages, true},
			{"manifests", m.manifests, true},
			{"binaries", m.binaries, true},
			{"ocpBundle", m.ocpBundle, true},
			{"tarball", m.tarball, true},
			{"windowsArchive", m.windowsArchive, true},
			{"helmCharts", m.helmCharts, true},
			{"helmIndex", m.helmIndex, true},
			{"e2eBinaries", m.e2eBinaries, true},
			{"gitRef", m.gitRef, true},
			{"githubRelease", m.githubRelease, true},
			{"releaseNotes", m.releaseNotes, false},
		}
		for _, c := range checks {
			if c.got != c.want {
				t.Errorf("%s defaults to %v, want %v", c.step, c.got, c.want)
			}
		}
	})

	t.Run("an operator with nothing to do is off", func(t *testing.T) {
		m, err := NewManager(append(requiredOpts(), WithOperator(operator.Driver{}))...)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		if m.operator.Do != nil {
			t.Error("operator is on")
		}
	})

	skip := []string{operator.Step, images.Step}
	m, err := NewManager(append(requiredOpts(),
		WithOperator(operator.Driver{Do: func() error { return nil }}),
		WithPlanOptions(plan.Options{Steps: plan.StepOptions{Skip: skip}}),
	)...)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Run("skipping the operator keeps it configured", func(t *testing.T) {
		if m.operator.Do == nil {
			t.Error("operator is no longer configured")
		}
	})
	t.Run("skipping images turns them off but keeps their step", func(t *testing.T) {
		if m.images {
			t.Error("images are still on")
		}
		if !m.planOptions.Steps.On(images.Step) {
			t.Error("images step is still skipped")
		}
	})
	t.Run("the caller's skip list is unchanged", func(t *testing.T) {
		if diff := cmp.Diff([]string{operator.Step, images.Step}, skip); diff != "" {
			t.Errorf("skip list (-want +got):\n%s", diff)
		}
	})
	t.Run("leaving images out of the steps turns them off but keeps their step", func(t *testing.T) {
		steps := []string{charts.Step}
		m, err := NewManager(append(requiredOpts(), WithPlanOptions(plan.Options{Steps: plan.StepOptions{Steps: steps}}))...)
		if err != nil {
			t.Fatalf("NewManager: %v", err)
		}
		if m.images {
			t.Error("images are still on")
		}
		if !m.planOptions.Steps.On(images.Step) || !m.planOptions.Steps.On(charts.Step) {
			t.Errorf("steps = %v, want charts and images on", m.planOptions.Steps)
		}
		if diff := cmp.Diff([]string{charts.Step}, steps); diff != "" {
			t.Errorf("caller's steps (-want +got):\n%s", diff)
		}
	})
}

func TestWithVersion(t *testing.T) {
	t.Run("rejects a non-semver version", func(t *testing.T) {
		if _, err := NewManager(append(requiredOpts(), WithVersion("release-v3.99"))...); err == nil {
			t.Error("want an error")
		}
	})
}

func TestWithDryRun(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []Option
		want bool
	}{
		{name: "off by default"},
		{name: "on", opts: []Option{WithDryRun(true)}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, err := NewManager(append(requiredOpts(), tc.opts...)...)
			if err != nil {
				t.Fatalf("NewManager: %v", err)
			}
			if m.dryRun != tc.want {
				t.Errorf("dryRun = %v, want %v", m.dryRun, tc.want)
			}
		})
	}
}
