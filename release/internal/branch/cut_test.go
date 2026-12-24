// Copyright (c) 2026 Tigera, Inc. All rights reserved.
//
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

package branch

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/projectcalico/calico/release/internal/command"
	"github.com/projectcalico/calico/release/internal/version"
)

func TestMainCut(t *testing.T) {
	const (
		onBranch    = "git rev-parse --abbrev-ref HEAD"
		priorBranch = "git ls-remote origin refs/heads/release-v3.32"
	)
	lsRemote := func(tag string) string {
		return "git ls-remote origin refs/tags/" + tag + " refs/tags/" + tag + "^{}"
	}
	// onMain is a checked-out main whose newest dev tag is tag, pushed, with no
	// later dev tag on the remote. The branch before it is cut and released.
	onMain := func(tag string) map[string]string {
		return map[string]string{
			"git describe --tags --match v[0-9]*.[0-9]*.[0-9]* --abbrev=0 " + tag + "^": "v3.32.0-0.dev",
			priorBranch:         remoteSHA + "\trefs/heads/release-v3.32",
			lsRemote("v3.32.0"): remoteSHA + "\trefs/tags/v3.32.0",
			onBranch:            "master",
			"git fetch origin":  "",
			"git describe --tags --match v[0-9]*.[0-9]*.[0-9]* --abbrev=0 master": tag,
			"git rev-parse --verify --quiet refs/tags/" + tag + "^{commit}":       localSHA,
			lsRemote("v3.34.0-0.dev"): "",
			lsRemote("v3.34.0-1.dev"): "",
			lsRemote(tag):             localSHA + "\trefs/tags/" + tag,
		}
	}

	for _, tc := range []struct {
		name        string
		version     string
		tag         string
		replies     map[string]string
		wantDerived string
		want        *MainAdvance
		wantErr     string
	}{
		{
			name:    "main tagged for its version starts a cut",
			version: "v3.33.0", tag: "v3.33.0-0.dev",
			wantDerived: "release-v3.33",
			want:        &MainAdvance{Version: "v3.34.0", DevTag: "v3.34.0-0.dev"},
		},
		{
			name:    "a cut whose branch is unreleased is finished",
			version: "v3.33.0", tag: "v3.33.0-0.dev",
			replies:     map[string]string{lsRemote("v3.32.0"): ""},
			wantDerived: "release-v3.32",
		},
		{
			name:    "a stream that never got a branch does not hold up a cut",
			version: "v3.33.0", tag: "v3.33.0-0.dev",
			replies:     map[string]string{priorBranch: "", lsRemote("v3.32.0"): ""},
			wantDerived: "release-v3.33",
			want:        &MainAdvance{Version: "v3.34.0", DevTag: "v3.34.0-0.dev"},
		},
		{
			name:    "a version ahead of the tag only needs its tag",
			version: "v3.34.0", tag: "v3.33.0-0.dev",
			replies:     map[string]string{lsRemote("v3.34.0-0.dev"): remoteSHA + "\trefs/tags/v3.34.0-0.dev"},
			wantDerived: "release-v3.33",
			want:        &MainAdvance{Version: "v3.34.0", DevTag: "v3.34.0-1.dev", Retag: true},
		},
		{
			name:    "a version two ahead of the tag is an error",
			version: "v3.35.0", tag: "v3.33.0-0.dev",
			wantErr: "master is at v3.35.0, but its newest dev tag is v3.33.0-0.dev",
		},
		{
			name:    "a release tag on main is an error",
			version: "v3.33.0", tag: "v3.33.0",
			wantErr: "is not a 0.dev dev tag",
		},
		{
			name:    "an unpushed dev tag is an error",
			version: "v3.33.0", tag: "v3.33.0-0.dev",
			replies: map[string]string{lsRemote("v3.33.0-0.dev"): ""},
			wantErr: "git push origin v3.33.0-0.dev",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replies := onMain(tc.tag)
			maps.Copy(replies, tc.replies)
			d := &Driver{RepoRoot: t.TempDir(), Runner: replyRunner(replies), Remote: "origin", MainBranch: "master"}
			got, err := d.MainCut(testPrefix, testSuffix, func() (version.Version, error) {
				return mustVersion(t, tc.version), nil
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("MainCut() = %v, want an error containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.Source != "master" || got.Derived != tc.wantDerived || got.DerivedTag != "" {
				t.Errorf("cuts %s from %s with tag %q, want %s from master and no tag", got.Derived, got.Source, got.DerivedTag, tc.wantDerived)
			}
			if diff := cmp.Diff(tc.want, got.Main); diff != "" {
				t.Errorf("main advance (-want +got):\n%s", diff)
			}
		})
	}

	t.Run("another branch is rejected before its version is read", func(t *testing.T) {
		rec := replyRunner(map[string]string{onBranch: "release-v3.33"})
		d := &Driver{RepoRoot: t.TempDir(), Runner: rec, Remote: "origin", MainBranch: "master"}
		_, err := d.MainCut(testPrefix, testSuffix, func() (version.Version, error) {
			t.Error("read the version")
			return mustVersion(t, "v3.33.0"), nil
		})
		if err == nil || !strings.Contains(err.Error(), "must run on master") {
			t.Errorf("MainCut() = %v, want an error about the branch", err)
		}
	})
}

func TestPrepareReleaseBranch(t *testing.T) {
	const (
		mockNode   = "test-tools/mocknode/mock-node.yaml"
		exportEnv  = "process/testing/aso/export-env.sh"
		installASO = "process/testing/aso/install-calico.sh"
	)
	root := t.TempDir()
	writeFile(t, root, mockNode, "        image: example.com/org/mock-node:master\n")
	writeFile(t, root, exportEnv, "export RELEASE_STREAM=\"${RELEASE_STREAM:=master}\"\n")
	writeFile(t, root, installASO, ": ${RELEASE_STREAM:=\"master\"} # Default to master\n")
	rec := &command.Recorder{}
	d := &Driver{RepoRoot: root, Runner: rec}

	changed, err := d.PrepareReleaseBranch(testDerived, ReleaseBranchEdits(testDerived, "v3.33"))
	if err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff([]string{mockNode, exportEnv, installASO, "charts", "manifests", ".semaphore", "test-tools"}, changed); diff != "" {
		t.Errorf("changed paths (-want +got):\n%s", diff)
	}
	for file, want := range map[string]string{
		mockNode:   "        image: example.com/org/mock-node:release-v3.33\n",
		exportEnv:  "export RELEASE_STREAM=\"${RELEASE_STREAM:=v3.33}\"\n",
		installASO: ": ${RELEASE_STREAM:=\"v3.33\"} # Default to v3.33\n",
	} {
		if diff := cmp.Diff(want, readFile(t, root, file)); diff != "" {
			t.Errorf("%s (-want +got):\n%s", file, diff)
		}
	}
	calls := rec.Calls()
	if len(calls) != 1 || !slices.Contains(calls[0].Args, "generate") || !slices.Contains(calls[0].Env, "DEFAULT_BRANCH_OVERRIDE="+testDerived) {
		t.Errorf("calls = %+v, want one `make generate` for %s", calls, testDerived)
	}
}
