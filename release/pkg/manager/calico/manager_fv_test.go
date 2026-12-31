//go:build fv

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
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/projectcalico/calico/release/internal/branch"
	"github.com/projectcalico/calico/release/internal/command"
	"github.com/projectcalico/calico/release/internal/plan"
)

func TestPublishReleaseFlow(t *testing.T) {
	for _, from := range []string{"release-v3.30", "build-v3.30.0"} {
		t.Run("moves the release branch on from "+from, func(t *testing.T) { testPublishMovesBranchOn(t, from) })
	}
}

func testPublishMovesBranchOn(t *testing.T, from string) {
	t.Helper()
	const ver, next, base = "v3.30.0", "v3.30.1", "release-v3.30"
	root, remote := releaseTree(t, ver), t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := command.Git(command.RealRunner).In(dir).Run(args...)
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return strings.TrimSpace(out)
	}
	git(remote, "init", "-q", "--bare")
	git(root, "init", "-q", "-b", base)
	git(root, "config", "user.email", "test@example.com")
	git(root, "config", "user.name", "test")
	git(root, "config", "commit.gpgsign", "false")
	git(root, "config", "tag.gpgsign", "false")
	git(root, "remote", "add", "origin", remote)
	git(root, "add", ".")
	git(root, "commit", "-q", "-m", "initial")
	git(root, "push", "-q", "origin", base)
	if from != base {
		// CI checks out only the branch it releases.
		git(root, "checkout", "-q", "-b", from)
		git(root, "commit", "-q", "--allow-empty", "-m", "Release notes")
		git(root, "branch", "-q", "-D", base)
	}
	git(root, "tag", "-a", ver, "-m", "Release "+ver)
	git(root, "push", "-q", "origin", ver)

	r := &CalicoManager{
		// Generating the manifests needs the whole repo, so only git is real.
		runner: &command.Recorder{Reply: func(c command.Call) (string, error) {
			if c.Name != "git" {
				return "", nil
			}
			return command.RealRunner.Run(c.Name, c.Args, command.WithDir(c.Dir))
		}},
		repoRoot: root, outputDir: t.TempDir(), repo: calicoRepoWithRemote(), calicoVersion: testVersion(t, ver),
		releaseBranchPrefix: "release", gitRef: true,
		planOptions: plan.Options{Local: true},
		publishNodes: func() []plan.Node {
			return []plan.Node{{Name: branch.PushTagStep, Do: func() error { return nil }}}
		},
	}
	before := git(remote, "for-each-ref")
	if err := r.PublishRelease(); err != nil {
		t.Fatal(err)
	}

	bump := "bump-" + base + "-" + next
	if got := git(root, "branch", "--show-current"); got != from {
		t.Errorf("publish ended on %s, want %s", got, from)
	}
	if diff := cmp.Diff(before, git(remote, "for-each-ref")); diff != "" {
		t.Errorf("a local run moved refs on the remote (-want +got):\n%s", diff)
	}
	if got := git(root, "show", bump+":charts/tigera-operator/values.yaml"); !strings.Contains(got, "tag: "+next) {
		t.Errorf("the bump branch does not name %s:\n%s", next, got)
	}
	if got, want := git(root, "rev-parse", bump+"~1"), git(remote, "rev-parse", base); got != want {
		t.Errorf("the bump branch starts at %s, want the remote's %s, %s", got, base, want)
	}
	git(root, "push", "-q", "origin", bump)
	if err := r.PublishRelease(); err != nil {
		t.Errorf("a rerun with the bump PR still open: %v", err)
	}

	git(root, "push", "-q", "origin", bump+":"+base)
	git(root, "branch", "-q", "-D", bump)
	if err := r.PublishRelease(); err != nil {
		t.Fatal(err)
	}
	if got := git(root, "branch", "--list", bump); got != "" {
		t.Error("a rerun after the bump merged proposed it again")
	}
}
