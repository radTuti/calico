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
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/sirupsen/logrus"

	"github.com/projectcalico/calico/release/internal/command"
	"github.com/projectcalico/calico/release/internal/plan"
	"github.com/projectcalico/calico/release/internal/version"
)

const (
	bumpVersionStep = "bump-version"
	tagBumpStep     = "tag-bump"
	pushBumpStep    = "push-bump"
	openBumpPRStep  = "open-bump-pr"
)

var bumpSteps = changeSteps{bumpVersionStep, pushBumpStep, openBumpPRStep}

// BumpSteps are the steps that move a release branch on, which makes no dev tag.
var BumpSteps = bumpSteps.names()

type PullRequest interface {
	// Open succeeds when the PR is already open.
	Open() error
	// Opened fails unless the PR is open.
	Opened() error
}

// Change is one commit put to a branch through a PR.
type Change struct {
	Base string

	// From is the commit Head starts at. Empty means the local Base.
	From string

	// Head is the PR's branch.
	Head string

	Message string

	// Edit changes the tree, returning the paths to commit.
	Edit func() ([]string, error)

	// remake replaces a Head on the remote that only has this change.
	remake bool
}

func (c Change) validate(d *Driver) error {
	var errs []error
	if c.Base == "" || c.Head == "" {
		errs = append(errs, fmt.Errorf("no branches to propose a change between"))
	}
	if c.Message == "" {
		errs = append(errs, fmt.Errorf("no message for the change to %s", c.Base))
	}
	if c.Edit == nil {
		errs = append(errs, fmt.Errorf("no edit for %s", c.Base))
	}
	if d.PR == nil {
		errs = append(errs, fmt.Errorf("no way to open a PR for %s", c.Base))
	}
	return errors.Join(errs...)
}

// ChangeNodes returns the steps left to do for c, named step, push-step and
// open-step-pr. Running them again remakes the change on the newest Base, until
// Head has a commit from someone else.
func (d *Driver) ChangeNodes(c Change, step string) ([]plan.Node, error) {
	if err := errors.Join(d.validate(), c.validate(d)); err != nil {
		return nil, err
	}
	c.remake = true
	return d.changeNodes(c, changeStepsOf(step), nil)
}

// ChangeSteps returns the names ChangeNodes gives its steps.
func ChangeSteps(step string) []string {
	return changeStepsOf(step).names()
}

type changeSteps struct{ commit, push, open string }

func changeStepsOf(step string) changeSteps {
	return changeSteps{commit: step, push: "push-" + step, open: "open-" + step + "-pr"}
}

func (s changeSteps) names() []string { return []string{s.commit, s.push, s.open} }

// changeNodes commits, pushes and opens the PR. refs are pushed with the
// branch, once pushNeeds are done.
func (d *Driver) changeNodes(c Change, steps changeSteps, pushNeeds []string, refs ...string) ([]plan.Node, error) {
	g := command.Git(command.Runner(d.Runner)).In(d.RepoRoot)
	pushed, err := remoteBranchExists(g, d.Remote, c.Head)
	if err != nil {
		return nil, err
	}
	var old string
	if pushed && c.remake {
		if old, err = d.replaceable(g, c); err != nil {
			return nil, err
		}
	}
	write := !pushed || old != ""
	if !write {
		// What a push waits for would make one already done look out of date.
		pushNeeds = nil
	}
	from := cmp.Or(c.From, c.Base)
	refs = append([]string{"refs/heads/" + c.Head}, refs...)
	return []plan.Node{
		{
			Name: steps.commit,
			When: when(write),
			Do: func() error {
				if err := resetBranch(g, c.Head, from); err != nil {
					return err
				}
				return commitEdits(g, c.Head, c.Message, c.Edit)
			},
			Verify: func() error { return requireAhead(g, c.Head, from) },
		},
		{
			Name:     steps.push,
			When:     when(write && d.Publish),
			Requires: append([]string{steps.commit}, pushNeeds...),
			Do:       func() error { return pushOver(g, d.Remote, d.Plan.Local, c.Head, old, refs...) },
			Verify:   func() error { return requireRemoteBranch(g, d.Remote, c.Head) },
		},
		{
			Name:     steps.open,
			When:     when(d.Publish),
			Requires: []string{steps.push},
			Do: func() error {
				if d.Plan.Local {
					logrus.WithFields(logrus.Fields{"base": c.Base, "head": c.Head}).Info("Dry run, not opening the PR")
					return nil
				}
				return d.PR(c.Base, c.Head).Open()
			},
			Verify: func() error { return d.PR(c.Base, c.Head).Opened() },
		},
	}, nil
}

// replaceable returns the commit remote's Head is at when remaking it loses no
// one's work, or "" when it would.
func (d *Driver) replaceable(g command.GitRunner, c Change) (string, error) {
	base, err := fetchBranch(g, d.Remote, c.Base)
	if err != nil {
		return "", err
	}
	tip, err := fetchBranch(g, d.Remote, c.Head)
	if err != nil {
		return "", err
	}
	local, err := g.Resolve("refs/heads/" + c.Head)
	if err := ignoreMissingRef(err); err != nil {
		return "", err
	}
	for _, rev := range []string{tip, local} {
		if rev == "" {
			continue
		}
		subjects, err := g.Run("log", "--format=%s", base+".."+rev)
		if err != nil {
			return "", fmt.Errorf("commits on %s: %w", c.Head, err)
		}
		if strings.TrimSpace(subjects) != c.Message {
			return "", nil
		}
	}
	// A tagged commit may already be released.
	tags, err := g.Run("ls-remote", "--tags", d.Remote)
	if err != nil {
		return "", fmt.Errorf("tags on %s: %w", d.Remote, err)
	}
	if strings.Contains(tags, tip) {
		return "", nil
	}
	return tip, nil
}

// Bump moves a branch to its next version through a PR.
type Bump struct {
	Base    string
	Version string

	// From is as in Change.
	From string

	// DevTag goes on the PR's commit, so a merge commit brings it to Base.
	// Empty makes no tag.
	DevTag string

	// SetVersion writes Version to the tree, returning the paths to commit.
	SetVersion func(ver string) ([]string, error)
}

func (b Bump) validate(d *Driver) error {
	var errs []error
	if b.Base == "" {
		errs = append(errs, fmt.Errorf("no branch to bump"))
	}
	if b.Version == "" {
		errs = append(errs, fmt.Errorf("no next version for %s", b.Base))
	}
	if b.SetVersion == nil {
		errs = append(errs, fmt.Errorf("no way to set the version of %s", b.Base))
	}
	if d.PR == nil {
		errs = append(errs, fmt.Errorf("no way to open a PR for %s", b.Base))
	}
	return errors.Join(errs...)
}

func (b Bump) head() string {
	return "bump-" + b.Base + "-" + b.Version
}

// BumpNodes returns the steps left to do for b. Nothing is pushed before the
// nodes in requires are done.
func (d *Driver) BumpNodes(b Bump, requires ...string) ([]plan.Node, error) {
	if err := errors.Join(d.validate(), b.validate(d)); err != nil {
		return nil, err
	}
	g := command.Git(command.Runner(d.Runner)).In(d.RepoRoot)
	c := Change{
		Base: b.Base, From: b.From, Head: b.head(), Message: "Begin development for " + b.Version,
		Edit: func() ([]string, error) { return b.SetVersion(b.Version) },
	}
	if b.DevTag == "" {
		return d.changeNodes(c, bumpSteps, requires)
	}
	c.Message += fmt.Sprintf(`

Merge this with a merge commit, which brings the tag %[1]s to %[2]s.

If it was merged any other way, check out and pull %[2]s, then run the branch cut again to tag it.`, b.DevTag, b.Base)
	// The tag travels with the PR branch, so an open PR always has its tag.
	nodes, err := d.changeNodes(c, bumpSteps, append(slices.Clone(requires), tagBumpStep), tagRefPrefix+b.DevTag)
	if err != nil {
		return nil, err
	}
	return slices.Insert(nodes, 1, plan.Node{
		Name:     tagBumpStep,
		When:     nodes[0].When,
		Requires: []string{bumpVersionStep},
		// The remote does not have this tag, so one met here never left this clone.
		Do:     func() error { return CreateTag(g, b.DevTag, TagCommit(c.Head), moveTag()) },
		Verify: func() error { return requireTagAt(g, b.DevTag, c.Head) },
	}), nil
}

// NextReleaseVersion is the version a stream's branch releases after ver.
var NextReleaseVersion = func(ver version.Version, stream string) (version.Version, error) {
	return ver.NextReleaseVersion()
}

// NextVersionOptions is what moving a release branch on takes from the product.
type NextVersionOptions struct {
	Branch       string
	BranchPrefix string
	Released     version.Version

	// VersionAt returns the version the files name at ref.
	VersionAt func(g command.GitRunner, ref string) (version.Version, error)

	// SetVersion is as in Bump.
	SetVersion func(ver string) ([]string, error)
}

// NextVersionNodes returns the steps that move a release branch on from the
// version just released, or none when it already moved.
func (d *Driver) NextVersionNodes(o NextVersionOptions, requires ...string) ([]plan.Node, error) {
	if err := d.validate(); err != nil {
		return nil, err
	}
	stream, ok := ParseReleaseBranch(o.BranchPrefix, o.Branch)
	if !ok {
		return nil, fmt.Errorf("%s is not a release branch", o.Branch)
	}
	g := command.Git(command.Runner(d.Runner)).In(d.RepoRoot)
	// The release may run from a branch other than Branch, with no local copy of it.
	from, err := fetchBranch(g, d.Remote, o.Branch)
	if err != nil {
		return nil, err
	}
	at, err := o.VersionAt(g, from)
	if err != nil {
		return nil, fmt.Errorf("%s on %s: %w", o.Branch, d.Remote, err)
	}
	if at.String() != o.Released.String() {
		logrus.WithFields(logrus.Fields{"branch": o.Branch, "version": at}).Info("The release branch has already moved on")
		return nil, nil
	}
	next, err := NextReleaseVersion(o.Released, stream)
	if err != nil {
		return nil, fmt.Errorf("version after %s: %w", o.Released, err)
	}
	return d.BumpNodes(Bump{
		Base: o.Branch, From: from, Version: next.String(), SetVersion: o.SetVersion,
	}, requires...)
}

// tagNodes returns the steps that tag base when its version arrived without the
// tagged commit, as after a squash merge.
func (d *Driver) tagNodes(base, devTag string) ([]plan.Node, error) {
	if err := d.validate(); err != nil {
		return nil, err
	}
	g := command.Git(command.Runner(d.Runner)).In(d.RepoRoot)
	ref := tagRefPrefix + devTag
	var before string
	// The newest dev tag decides what the next cut does, so none may stay behind
	// unpushed.
	restore := func() error {
		if before == "" {
			return DeleteTag(g, devTag)
		}
		if _, err := g.Run("update-ref", ref, before); err != nil {
			return fmt.Errorf("restore tag %s: %w", devTag, err)
		}
		return nil
	}
	return []plan.Node{
		{
			Name:      checkSourceStep,
			Preflight: func() error { return d.checkFresh(g, base) },
		},
		{
			Name: tagBumpStep,
			Do: func() error {
				var err error
				if before, err = g.Resolve(ref); err != nil && !errors.Is(err, command.ErrGitRefNotFound) {
					return err
				}
				// The remote does not have this tag, so one met here never left this clone.
				return CreateTag(g, devTag, TagCommit(base), moveTag())
			},
			Verify:   func() error { return requireTagAt(g, devTag, base) },
			Rollback: restore,
		},
		{
			Name:     pushBumpStep,
			When:     when(d.Publish),
			Requires: []string{tagBumpStep},
			Do: func() error {
				if err := pushRefs(g, d.Remote, d.Plan.Local, ref); err != nil {
					return err
				}
				if d.Plan.Local {
					return restore()
				}
				return nil
			},
			Verify: func() error { return CheckTagPushed(g, devTag, d.Remote) },
		},
	}, nil
}

func when(on bool) func() bool { return func() bool { return on } }
