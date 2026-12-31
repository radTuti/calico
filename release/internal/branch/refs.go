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
	"regexp"
	"strings"

	"github.com/sirupsen/logrus"

	"github.com/projectcalico/calico/release/internal/command"
	"github.com/projectcalico/calico/release/internal/defaults"
	"github.com/projectcalico/calico/release/internal/version"
)

var streamRe = regexp.MustCompile(`^v\d+\.\d+([.-].*)?$`)

func ReleaseBranch(prefix string, v version.Version) string {
	return prefix + "-" + v.Stream()
}

// BuildBranch names the branch that holds ver's release notes. ver can be
// released from it, so nothing else merged meanwhile gets into the release.
func BuildBranch(ver version.Version) string {
	return "build-" + ver.String()
}

// ParseReleaseBranch returns the stream of a "<prefix>-vX.Y..." branch, and
// false for the default branch and any other branch.
func ParseReleaseBranch(prefix, branch string) (string, bool) {
	stream, ok := strings.CutPrefix(branch, prefix+"-")
	if !ok || !streamRe.MatchString(stream) {
		return "", false
	}
	return stream, true
}

type CheckoutKind int

const (
	OnOther CheckoutKind = iota
	OnMain
	OnRelease
	// OnBuild is the build branch of the version asked about, and no other.
	OnBuild
	// OnOwnStream is a branch that publishes to a stream of its own.
	OnOwnStream
)

// Checkout is what the checked-out branch means to a release. Whether a command
// may run from it is the command's rule.
type Checkout struct {
	Name string
	Kind CheckoutKind

	// ReleaseBranch is the release branch this one is or merges into, if any.
	ReleaseBranch string
}

// ReadCheckout classifies the current branch for a release of ver. A detached
// HEAD is an error.
func ReadCheckout(g command.GitRunner, prefix string, ver version.Version) (Checkout, error) {
	if prefix == "" {
		return Checkout{}, fmt.Errorf("release branch prefix is not set")
	}
	name, err := g.Branch()
	if err != nil {
		return Checkout{}, fmt.Errorf("determine branch: %w", err)
	}
	c := Checkout{Name: strings.TrimSpace(name)}
	if c.Name == "HEAD" {
		return Checkout{}, fmt.Errorf("this is a detached HEAD; check out a branch instead")
	}
	_, onRelease := ParseReleaseBranch(prefix, c.Name)
	switch {
	case c.Name == defaults.Branch:
		c.Kind = OnMain
	case onRelease:
		c.Kind, c.ReleaseBranch = OnRelease, c.Name
	case c.Name == BuildBranch(ver):
		c.Kind, c.ReleaseBranch = OnBuild, ReleaseBranch(prefix, ver)
	case HasOwnStream(c.Name):
		c.Kind = OnOwnStream
	}
	return c, nil
}

// branchStream returns the stream a branch publishes to when the branch, not
// the version, decides it.
var branchStream = ownBranchStream

// ownBranchStream gives every branch but master and the release branches its own
// stream, so a PR or hotfix hashrelease never moves a release stream's latest.
func ownBranchStream(branch string) (string, bool) {
	if branch == defaults.Branch {
		return "", false
	}
	// Any "<prefix>-vX.Y..." branch is a release branch, as PublishStream reads it.
	if i := strings.LastIndex(branch, "-v"); i > 0 {
		if _, ok := ParseReleaseBranch(branch[:i], branch); ok {
			return "", false
		}
	}
	// A name that would read as master's or a release stream gets no stream of its own.
	stream := branchStreamName(branch)
	if stream == "" || stream == defaults.Branch || streamRe.MatchString(stream) {
		return "", false
	}
	return stream, true
}

// HasOwnStream reports whether branch publishes to a stream of its own rather
// than to a release stream it could move the latest of.
func HasOwnStream(branch string) bool {
	_, ok := branchStream(branch)
	return ok
}

// IsLongLivedStream reports whether stream is master's or a release stream.
func IsLongLivedStream(stream string) bool {
	return stream == defaults.Branch || streamRe.MatchString(stream)
}

var streamUnsafeRe = regexp.MustCompile(`[^a-z0-9.-]+`)

// branchStreamName makes branch safe to use in file paths and URLs.
func branchStreamName(branch string) string {
	return strings.Trim(streamUnsafeRe.ReplaceAllString(strings.ToLower(branch), "-"), "-.")
}

// PublishStream returns the stream a build of v on branch publishes to.
func PublishStream(branch string, v version.Version) string {
	if branch == defaults.Branch {
		return branch
	}
	if stream, ok := branchStream(branch); ok {
		return stream
	}
	return v.Stream()
}

func localBranchExists(g command.GitRunner, name string) (bool, error) {
	_, err := g.Resolve("refs/heads/" + name)
	if err != nil {
		return false, ignoreMissingRef(err)
	}
	return true, nil
}

func requireLocalBranch(g command.GitRunner, name string) error {
	exists, err := localBranchExists(g, name)
	if err == nil && !exists {
		err = fmt.Errorf("no local branch %s", name)
	}
	return err
}

// remoteBranchExists asks the remote, since a tracking ref can be stale.
func remoteBranchExists(g command.GitRunner, remote, name string) (bool, error) {
	ref := "refs/heads/" + name
	out, err := g.Run("ls-remote", remote, ref)
	if err != nil {
		return false, fmt.Errorf("checking %s on %s: %w", ref, remote, err)
	}
	return strings.TrimSpace(out) != "", nil
}

func requireRemoteBranch(g command.GitRunner, remote, name string) error {
	exists, err := remoteBranchExists(g, remote, name)
	if err == nil && !exists {
		err = fmt.Errorf("branch %s is not on %s", name, remote)
	}
	return err
}

// fetchBranch returns the commit remote's branch name is at. A tracking ref can
// be stale, or belong to another remote.
func fetchBranch(g command.GitRunner, remote, name string) (string, error) {
	if remote == "" {
		return "", fmt.Errorf("no git remote to check %s against", name)
	}
	if _, err := g.Run("fetch", remote, "refs/heads/"+name); err != nil {
		return "", fmt.Errorf("fetching %s from %s: %w", name, remote, err)
	}
	return g.Resolve("FETCH_HEAD")
}

// CheckHEADOnRemote fails unless remote's branch name has HEAD, so nothing is
// released that only exists in this clone.
func CheckHEADOnRemote(g command.GitRunner, remote, name string) error {
	tip, err := fetchBranch(g, remote, name)
	if err != nil {
		return err
	}
	on, err := g.IsAncestor("HEAD", tip)
	if err == nil && !on {
		err = fmt.Errorf("HEAD is not on %s's %s, so push it first", remote, name)
	}
	return err
}

// CheckCurrent fails unless the local branch name is at remote's commit, and
// never moves it. recovery is the fix the error suggests.
func CheckCurrent(g command.GitRunner, name, remote, recovery string) error {
	tip, err := fetchBranch(g, remote, name)
	if err != nil {
		return err
	}
	local, err := g.Resolve("refs/heads/" + name)
	if err := ignoreMissingRef(err); err != nil {
		return err
	}
	if local != tip {
		return fmt.Errorf("%s is not in sync with %s/%s; %s", name, remote, name, recovery)
	}
	return nil
}

// resetBranch checks out name at base's head, creating it if absent.
func resetBranch(g command.GitRunner, name, base string) error {
	old, err := g.Resolve("refs/heads/" + name)
	if err := ignoreMissingRef(err); err != nil {
		return err
	}
	if old != "" {
		logrus.WithFields(logrus.Fields{"branch": name, "was": old, "base": base}).Warn("Replacing the local branch")
	}
	if _, err := g.Run("checkout", "--no-track", "-B", name, base); err != nil {
		return fmt.Errorf("reset branch %s to %s: %w", name, base, err)
	}
	return nil
}

// requireAhead fails unless branch has a commit that base does not.
func requireAhead(g command.GitRunner, branch, base string) error {
	behind, err := g.IsAncestor(branch, base)
	if err == nil && behind {
		err = fmt.Errorf("branch %s has no commit of its own over %s", branch, base)
	}
	return err
}

// checkoutBranch switches HEAD to name. It is idempotent: checking out the
// branch already at HEAD is a no-op.
func checkoutBranch(g command.GitRunner, name string) error {
	if _, err := g.Run("checkout", name); err != nil {
		return fmt.Errorf("checkout %s: %w", name, err)
	}
	return nil
}

// stageAndCommit commits paths with msg, returning whether it committed.
// Scoped to paths so a dirty-tree resume cannot sweep in unrelated staged changes.
func stageAndCommit(g command.GitRunner, msg string, paths []string) (bool, error) {
	if len(paths) == 0 {
		return false, nil
	}
	if _, err := g.Run(append([]string{"add"}, paths...)...); err != nil {
		return false, fmt.Errorf("git add: %w", err)
	}
	diff := append([]string{"diff", "--cached", "--quiet", "--"}, paths...)
	_, err := g.Run(diff...)
	if err == nil {
		// exit 0 = our paths are unchanged; skip the commit so re-runs don't fail.
		return false, nil
	}
	if cerr, ok := errors.AsType[*command.Error](err); !ok || cerr.ExitCode != 1 {
		return false, fmt.Errorf("git diff: %w", err)
	}
	commit := append([]string{"commit", "-m", msg, "--"}, paths...)
	if _, err := g.Run(commit...); err != nil {
		return false, fmt.Errorf("git commit: %w", err)
	}
	return true, nil
}

func ignoreMissingRef(err error) error {
	if errors.Is(err, command.ErrGitRefNotFound) {
		return nil
	}
	return err
}

// pushRefs pushes every ref or none, so a branch never lands without its tag.
func pushRefs(g command.GitRunner, remote string, dryRun bool, refs ...string) error {
	return pushOver(g, remote, dryRun, "", "", refs...)
}

// pushOver is pushRefs that also replaces remote's branch name, if it is still
// at old. An empty old replaces nothing.
func pushOver(g command.GitRunner, remote string, dryRun bool, name, old string, refs ...string) error {
	args := []string{"push", "--atomic", remote}
	if dryRun {
		args = append(args, "--dry-run")
	}
	if old != "" {
		args = append(args, "--force-with-lease=refs/heads/"+name+":"+old)
	}
	args = append(args, refs...)
	_, err := g.Run(args...)
	return err
}
