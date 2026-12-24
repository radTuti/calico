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

package branch

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sirupsen/logrus"

	"github.com/projectcalico/calico/release/internal/command"
	"github.com/projectcalico/calico/release/internal/plan"
)

const (
	checkSourceStep   = "check-source"
	createDerivedStep = "create-derived"
	updateDerivedStep = "update-derived"
	tagDerivedStep    = "tag-derived"
	PushDerivedStep   = "push-derived"
	bumpMainStep      = "bump-main"
	tagBumpStep       = "tag-bump"
	pushBumpStep      = "push-bump"
	openBumpPRStep    = "open-bump-pr"
)

var stepNames = []string{
	checkSourceStep,
	createDerivedStep,
	updateDerivedStep,
	tagDerivedStep,
	PushDerivedStep,
	bumpMainStep,
	tagBumpStep,
	pushBumpStep,
	openBumpPRStep,
}

// StepNames returns the ordered step names a cut has, for --skip validation.
func StepNames() []string {
	return slices.Clone(stepNames)
}

// Driver is where and how a branch cut runs.
type Driver struct {
	RepoRoot string

	// Runner defaults to running real commands.
	Runner command.CommandRunner

	Remote     string
	MainBranch string

	// Validate rejects a dirty tree.
	Validate bool

	// Publish pushes the branch changes to the remote.
	Publish bool

	// DryRun pushes with --dry-run, so the remote is checked but not changed.
	DryRun bool
}

func (d *Driver) validate() error {
	var errs []error
	if d.RepoRoot == "" {
		errs = append(errs, fmt.Errorf("no repository root specified"))
	}
	if d.Remote == "" {
		errs = append(errs, fmt.Errorf("no remote repository source specified"))
	}
	if d.MainBranch == "" {
		errs = append(errs, fmt.Errorf("no main branch specified"))
	}
	return errors.Join(errs...)
}

// Cut is one release branch to create.
type Cut struct {
	// Source is the branch, or the TagSource, that Derived starts from.
	Source  string
	Derived string

	// DerivedTag is the dev tag for the new branch. Empty leaves it on the
	// newest tag its source has.
	DerivedTag string

	// PrepareDerived edits the new branch, returning the paths to commit.
	PrepareDerived func(derived string) ([]string, error)

	// Main moves the main branch on; nil leaves it alone.
	Main *MainAdvance
}

// MainAdvance moves the main branch to its next version through a PR. The PR's
// commit carries DevTag, so merging the PR brings the tag to main.
type MainAdvance struct {
	Version string
	DevTag  string

	// Retag is set when Version is on main but its tagged commit is not, as
	// after a squash merge. The cut then only tags main's head.
	Retag bool

	// Prepare sets Version in the chart values, returning the paths to commit.
	Prepare func() ([]string, error)

	// OpenPR succeeds when the PR is already open.
	OpenPR func(base, head string) error

	// PROpened fails unless the PR is open.
	PROpened func(base, head string) error
}

func (c Cut) validate(d *Driver) error {
	var errs []error
	if c.Source == "" {
		errs = append(errs, fmt.Errorf("no source to cut from"))
	}
	if c.Derived == "" {
		errs = append(errs, fmt.Errorf("no branch to cut"))
	}
	if c.Source == c.Derived {
		errs = append(errs, fmt.Errorf("source %q cannot be the same as derived %q branch", c.Source, c.Derived))
	}
	if c.PrepareDerived == nil {
		errs = append(errs, fmt.Errorf("no edits for the %s branch", c.Derived))
	}
	m := c.Main
	if m == nil {
		return errors.Join(errs...)
	}
	// Nothing checks main against its remote when the source is a tag.
	if tagName, ok := strings.CutPrefix(c.Source, tagRefPrefix); ok {
		errs = append(errs, fmt.Errorf("a cut from %s cannot advance %s", tagName, d.MainBranch))
	}
	if m.Version == "" || m.DevTag == "" {
		errs = append(errs, fmt.Errorf("no next version and dev tag for %s", d.MainBranch))
	}
	if !m.Retag && (m.Prepare == nil || m.OpenPR == nil || m.PROpened == nil) {
		errs = append(errs, fmt.Errorf("no way to propose %s for %s", m.Version, d.MainBranch))
	}
	return errors.Join(errs...)
}

// mainPRBranch is the branch that proposes the next version for main.
func (d *Driver) mainPRBranch(m *MainAdvance) string {
	return "bump-" + d.MainBranch + "-" + m.Version
}

// CutNodes returns the steps left to do for c. What the remote already has is
// off, so a rerun picks up where the last one stopped.
func (d *Driver) CutNodes(c Cut) ([]plan.Node, error) {
	if err := errors.Join(d.validate(), c.validate(d)); err != nil {
		return nil, err
	}
	g := command.Git(command.Runner(d.Runner)).In(d.RepoRoot)

	retag := c.Main != nil && c.Main.Retag
	derivedPushed, err := remoteBranchExists(g, d.Remote, c.Derived)
	if err != nil {
		return nil, err
	}
	newBranch := !derivedPushed && !retag

	main := MainAdvance{}
	if c.Main != nil {
		main = *c.Main
	}
	advance := c.Main != nil && !retag
	prBranch := d.mainPRBranch(&main)
	newPRBranch := false
	if advance {
		pushed, err := remoteBranchExists(g, d.Remote, prBranch)
		if err != nil {
			return nil, err
		}
		newPRBranch = !pushed
	}

	when := func(on bool) func() bool { return func() bool { return on } }
	derivedRefs, pushDerivedNeeds := []string{"refs/heads/" + c.Derived}, []string{updateDerivedStep}
	if c.DerivedTag != "" {
		derivedRefs = append(derivedRefs, tagRefPrefix+c.DerivedTag)
		pushDerivedNeeds = append(pushDerivedNeeds, tagDerivedStep)
	}

	// The tag travels with the PR branch, so an open PR always has its tag.
	tagged, bumpRefs := prBranch, []string{"refs/heads/" + prBranch, tagRefPrefix + main.DevTag}
	bumpPushed := func() error { return requireRemoteBranch(g, d.Remote, prBranch) }
	tagBumpNeeds := []string{bumpMainStep}
	var untag func() error
	if retag {
		tagBumpNeeds = nil
		tagged, bumpRefs = d.MainBranch, bumpRefs[1:]
		bumpPushed = func() error { return CheckTagPushed(g, main.DevTag, d.Remote) }
		// Main's newest dev tag decides what the next cut does, so none may stay
		// behind unpushed.
		untag = func() error { return DeleteTag(g, main.DevTag) }
	}

	return []plan.Node{
		{
			Name:      checkSourceStep,
			Preflight: func() error { return d.checkFresh(g, c.Source) },
		},
		{
			Name:   createDerivedStep,
			When:   when(newBranch),
			Do:     func() error { return resetBranch(g, c.Derived, c.Source) },
			Verify: func() error { return requireLocalBranch(g, c.Derived) },
		},
		{
			Name:     updateDerivedStep,
			When:     when(newBranch),
			Requires: []string{createDerivedStep},
			Do: func() error {
				return commitEdits(g, c.Derived, fmt.Sprintf("Updates for %s release branch", c.Derived), func() ([]string, error) {
					return c.PrepareDerived(c.Derived)
				})
			},
			Verify: func() error { return requireAhead(g, c.Derived, c.Source) },
		},
		{
			Name:     tagDerivedStep,
			When:     when(newBranch && c.DerivedTag != ""),
			Requires: []string{updateDerivedStep},
			// The branch is not on the remote, so a tag met here never left this clone.
			Do:     func() error { return CreateTag(g, c.DerivedTag, TagCommit(c.Derived), moveTag()) },
			Verify: func() error { return requireTagAt(g, c.DerivedTag, c.Derived) },
		},
		{
			Name:     PushDerivedStep,
			When:     when(newBranch && d.Publish),
			Requires: pushDerivedNeeds,
			Do:       func() error { return pushRefs(g, d.Remote, d.DryRun, derivedRefs...) },
			Verify:   func() error { return requireRemoteBranch(g, d.Remote, c.Derived) },
		},
		{
			Name: bumpMainStep,
			When: when(newPRBranch),
			Do: func() error {
				if err := resetBranch(g, prBranch, d.MainBranch); err != nil {
					return err
				}
				return commitEdits(g, prBranch, "Begin development for "+main.Version, main.Prepare)
			},
			Verify: func() error { return requireAhead(g, prBranch, d.MainBranch) },
		},
		{
			Name:     tagBumpStep,
			When:     when(newPRBranch || retag),
			Requires: tagBumpNeeds,
			// The remote does not have this tag, so one met here never left this clone.
			Do:       func() error { return CreateTag(g, main.DevTag, TagCommit(tagged), moveTag()) },
			Verify:   func() error { return requireTagAt(g, main.DevTag, tagged) },
			Rollback: untag,
		},
		{
			Name:     pushBumpStep,
			When:     when((newPRBranch || retag) && d.Publish),
			Requires: []string{PushDerivedStep, tagBumpStep},
			Do:       func() error { return pushRefs(g, d.Remote, d.DryRun, bumpRefs...) },
			Verify:   bumpPushed,
		},
		{
			Name:     openBumpPRStep,
			When:     when(advance && d.Publish),
			Requires: []string{pushBumpStep},
			Do: func() error {
				if d.DryRun {
					logrus.WithFields(logrus.Fields{"base": d.MainBranch, "head": prBranch}).Info("Dry run, not opening the PR")
					return nil
				}
				if err := main.OpenPR(d.MainBranch, prBranch); err != nil {
					return err
				}
				logrus.Infof("Merge the PR for %s with a merge commit. If it is merged any other way, run `git checkout %s && git pull`, then cut again to tag %s", main.Version, d.MainBranch, d.MainBranch)
				return nil
			},
			Verify: func() error { return main.PROpened(d.MainBranch, prBranch) },
		},
	}, nil
}

// checkFresh requires a clean tree, and every base at its remote's commit.
func (d *Driver) checkFresh(g command.GitRunner, source string) error {
	var errs []error
	if !d.Validate {
		logrus.Info("Skipping the uncommitted changes check (validation off)")
	} else if dirty, err := g.Dirty(); err != nil {
		errs = append(errs, err)
	} else if dirty {
		errs = append(errs, fmt.Errorf("there are uncommitted changes in the repository, please commit or stash them before creating a new release branch"))
	}
	return errors.Join(append(errs, d.checkBases(g, source))...)
}

func (d *Driver) checkBases(g command.GitRunner, source string) error {
	// A cut from a tag never touches main; the tag has to be the one the remote
	// released.
	if tagName, ok := strings.CutPrefix(source, tagRefPrefix); ok {
		return CheckTagPushed(g, tagName, d.Remote)
	}
	mainFix := fmt.Sprintf("run `git checkout %s && git pull` before cutting", d.MainBranch)
	if err := checkBranchCurrent(g, d.MainBranch, "", mainFix); err != nil {
		return fmt.Errorf("check %s is current: %w", d.MainBranch, err)
	}
	if source != d.MainBranch {
		if err := checkBranchCurrent(g, source, d.Remote, "sync it before cutting"); err != nil {
			return fmt.Errorf("check %s is current: %w", source, err)
		}
	}
	return nil
}

// commitEdits commits what prepare changes on branch. Changing nothing is an
// error: the edits have stopped matching the tree.
func commitEdits(g command.GitRunner, branch, msg string, prepare func() ([]string, error)) error {
	if err := checkoutBranch(g, branch); err != nil {
		return err
	}
	changed, err := prepare()
	if err != nil {
		return fmt.Errorf("prepare %s: %w", branch, err)
	}
	slices.Sort(changed)
	committed, err := stageAndCommit(g, msg, slices.Compact(changed))
	if err != nil {
		return fmt.Errorf("commit to %s: %w", branch, err)
	}
	if !committed {
		return fmt.Errorf("nothing changed on %s", branch)
	}
	return nil
}
