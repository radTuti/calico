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
	"fmt"
	"strings"

	"github.com/sirupsen/logrus"

	"github.com/projectcalico/calico/release/internal/command"
	"github.com/projectcalico/calico/release/internal/plan"
	"github.com/projectcalico/calico/release/internal/version"
)

// generatedPaths are the trees code generation rewrites on a new branch.
var generatedPaths = []string{"charts", "manifests", ".semaphore", "test-tools"}

// MainCut works out the cut from main's version and newest dev tag. The caller
// adds how Main is prepared and proposed. Main is nil when the last cut is
// finished and its branch has no release yet.
func (d *Driver) MainCut(branchPrefix, devTagSuffix string, mainVersion func() (version.Version, error)) (Cut, error) {
	g := command.Git(command.Runner(d.Runner)).In(d.RepoRoot)
	if err := d.requireOnMain(g); err != nil {
		return Cut{}, err
	}
	if _, err := g.Run("fetch", d.Remote); err != nil {
		return Cut{}, fmt.Errorf("fetching %s: %w", d.Remote, err)
	}
	ver, err := mainVersion()
	if err != nil {
		return Cut{}, err
	}
	tag, err := g.LatestTag(d.MainBranch)
	if err != nil {
		return Cut{}, fmt.Errorf("determining %s dev tag: %w", d.MainBranch, err)
	}
	tagged, err := version.DevTagVersion(tag, devTagSuffix)
	if err != nil {
		return Cut{}, fmt.Errorf("newest tag on %s: %w", d.MainBranch, err)
	}
	// An unpushed dev tag would start the next cut before this one is finished.
	if err := CheckTagPushed(g, tag, d.Remote); err != nil {
		return Cut{}, fmt.Errorf("%w; push it with `git push %s %s`, or drop it with `git tag -d %s`", err, d.Remote, tag, tag)
	}

	// The tag trails the version only when the last bump PR lost its tagged
	// commit in the merge.
	stream, next, retag := ver, ver.NextBranchVersion(), false
	if tagged.String() == ver.String() {
		prior, unreleased, err := d.unreleasedPrior(g, branchPrefix, tag, devTagSuffix)
		if err != nil {
			return Cut{}, err
		}
		if unreleased {
			cut := d.cutOf(branchPrefix, prior)
			logrus.Warnf("%s is already cut. The next cut can start once %s is released", cut.Derived, prior)
			return cut, nil
		}
	} else {
		if tagged.NextBranchVersion().String() != ver.String() {
			return Cut{}, fmt.Errorf("%s is at %s, but its newest dev tag is %s", d.MainBranch, ver, tag)
		}
		stream, next, retag = tagged, ver, true
	}
	devTag, err := nextDevTag(g, d.Remote, next, devTagSuffix)
	if err != nil {
		return Cut{}, err
	}
	cut := d.cutOf(branchPrefix, stream)
	cut.Main = &MainAdvance{Version: next.String(), DevTag: devTag, Retag: retag}
	return cut, nil
}

// cutOf is the cut of ver's release branch, with main left alone.
func (d *Driver) cutOf(branchPrefix string, ver version.Version) Cut {
	return Cut{
		Source:  d.MainBranch,
		Derived: ReleaseBranch(branchPrefix, ver),
		PrepareDerived: func(derived string) ([]string, error) {
			return d.PrepareReleaseBranch(derived, ReleaseBranchEdits(derived, ver.Stream()))
		},
	}
}

// unreleasedPrior returns the version main had before tag, and whether its
// branch is still waiting for its first release.
func (d *Driver) unreleasedPrior(g command.GitRunner, branchPrefix, tag, devTagSuffix string) (version.Version, bool, error) {
	priorTag, err := g.LatestTag(tag + "^")
	if err != nil {
		return version.Version{}, false, fmt.Errorf("determining the dev tag before %s: %w", tag, err)
	}
	prior, err := version.DevTagVersion(priorTag, devTagSuffix)
	if err != nil {
		return version.Version{}, false, fmt.Errorf("newest tag before %s: %w", tag, err)
	}
	cut, err := remoteBranchExists(g, d.Remote, ReleaseBranch(branchPrefix, prior))
	if err != nil || !cut {
		return prior, false, err
	}
	released, err := lsRemoteTag(g, prior.String(), d.Remote)
	return prior, err == nil && strings.TrimSpace(released) == "", err
}

// requireOnMain holds even with validation off: the version to cut comes from
// the checkout.
func (d *Driver) requireOnMain(g command.GitRunner) error {
	cur, err := g.Branch()
	if err != nil {
		return fmt.Errorf("determining current branch: %w", err)
	}
	if cur != d.MainBranch {
		return fmt.Errorf("branch cut must run on %s, but the current branch is %s", d.MainBranch, cur)
	}
	return nil
}

// PrepareReleaseBranch applies edits and regenerates code for the new branch,
// returning the changed paths.
func (d *Driver) PrepareReleaseBranch(derived string, edits []Edit) ([]string, error) {
	written, _, err := ApplyEdits(d.RepoRoot, edits)
	if err != nil {
		return nil, err
	}
	logrus.Debug("Running code generation")
	env := command.WithEnv("DEFAULT_BRANCH_OVERRIDE=" + derived)
	if _, err := command.Make(command.Runner(d.Runner), d.RepoRoot).Run([]string{"generate"}, env); err != nil {
		return nil, fmt.Errorf("failed to run code generation: %w", err)
	}
	return append(written, generatedPaths...), nil
}

// ReleaseBranchEdits point the files that name main's branch or stream at the
// new branch.
func ReleaseBranchEdits(derived, stream string) []Edit {
	return []Edit{
		{File: "test-tools/mocknode/mock-node.yaml", Pattern: `([a-zA-Z .]+)([a-zA-Z.]+/mock-node:)[^[:space:]]+`, Replacement: fmt.Sprintf(`${1}${2}%s`, derived)},
		{File: "process/testing/aso/export-env.sh", Pattern: `export RELEASE_STREAM="\$\{RELEASE_STREAM:=[a-zA-Z0-9.-]+\}"`, Replacement: fmt.Sprintf(`export RELEASE_STREAM="$${RELEASE_STREAM:=%s}"`, stream)},
		{File: "process/testing/aso/install-calico.sh", Pattern: `: \$\{RELEASE_STREAM:="[a-zA-Z0-9.-]+"\} # Default to [a-zA-Z0-9.-]+`, Replacement: fmt.Sprintf(`: $${RELEASE_STREAM:="%s"} # Default to %s`, stream, stream)},
	}
}

// RunCut runs a cut's nodes, then returns to the branch it started on.
func (d *Driver) RunCut(opts plan.Options, nodes ...plan.Node) error {
	p, err := plan.New(opts, nodes...)
	if err != nil {
		return err
	}
	g := command.Git(command.Runner(d.Runner)).In(d.RepoRoot)
	start, err := g.Branch()
	if err != nil {
		return fmt.Errorf("determining current branch: %w", err)
	}
	if err := p.Run(); err != nil {
		if cur, curErr := g.Branch(); curErr == nil && cur != start {
			logrus.Warnf("The cut stopped on %s. Fix the problem, then run `git switch -f %s` before cutting again", cur, start)
		}
		return err
	}
	if opts.Preview {
		return nil
	}
	if _, err := g.Run("switch", start); err != nil {
		logrus.WithError(err).Warnf("The cut is done, but %s could not be checked out", start)
	}
	return nil
}
