// Copyright (c) 2024 Tigera, Inc. All rights reserved.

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

package outputs

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/google/go-github/v53/github"
	"github.com/sirupsen/logrus"

	"github.com/projectcalico/calico/release/internal/branch"
	"github.com/projectcalico/calico/release/internal/command"
	"github.com/projectcalico/calico/release/internal/defaults"
	"github.com/projectcalico/calico/release/internal/fsutil"
	"github.com/projectcalico/calico/release/internal/plan"
	"github.com/projectcalico/calico/release/internal/version"
)

const ReleaseNotesDir = "release-notes"

const (
	ReleaseNotesStep = "release-notes"
	prepNotesStep    = "prep-notes"
)

const (
	releaseNoteRequiredLabel = "release-note-required"
	closedState              = issueState("closed")
	allState                 = issueState("all")
)

var (
	//go:embed templates/release-note.md.gotmpl
	releaseNoteTemplate string
	repos               = []string{defaults.CalicoRepoName, defaults.BirdRepoName}
	newlinePattern      = regexp.MustCompile(`\r\n|[\r\n\v\f\x{0085}\x{2028}\x{2029}]`)
	releaseNotePattern  = regexp.MustCompile("(?s)```release-note\\s(.*?)\\s```")
)

type issueState string

// ReleaseNoteIssueData represents the data for an release note issue
type ReleaseNoteIssueData struct {
	ID     int
	Note   string
	Repo   string
	URL    string
	Author string
}

// ReleaseNoteData represents the data for release notes
type ReleaseNoteData struct {
	Date         string
	BugFixes     []*ReleaseNoteIssueData
	OtherChanges []*ReleaseNoteIssueData
}

// milestoneNumber returns the milestone number for a given milestone
func milestoneNumber(client *github.Client, owner, repo, milestone string, opts *github.MilestoneListOptions) (int, error) {
	for {
		milestones, resp, err := client.Issues.ListMilestones(context.Background(), owner, repo, opts)
		if err != nil {
			return -1, err
		}
		for _, m := range milestones {
			if m.GetTitle() == milestone {
				return m.GetNumber(), nil
			}
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return -1, fmt.Errorf("milestone not found")
}

// prIssuesByRepo returns all the PR issues for a given repo
func prIssuesByRepo(client *github.Client, owner, repo string, opts *github.IssueListByRepoOptions) ([]*github.Issue, error) {
	prIssues := []*github.Issue{}
	for {
		issues, resp, err := client.Issues.ListByRepo(context.Background(), owner, repo, opts)
		if err != nil {
			return nil, err
		}
		for _, issue := range issues {
			if issue.IsPullRequest() {
				prIssues = append(prIssues, issue)
			}
		}
		if resp.NextPage == 0 {
			break
		}
		opts.Page = resp.NextPage
	}
	return prIssues, nil
}

// extractReleaseNoteFromIssue extracts release notes from an issue.
// It looks for the release note block in the issue body and returns the content
// between the start and end markers. To make RNs more readable, replace newlines
// with spaces rather than breaking it into multiple RNs (in case someone word-wraps
// their RNs).
func extractReleaseNoteFromIssue(issue *github.Issue) ([]string, error) {
	body := issue.GetBody()
	matches := releaseNotePattern.FindAllStringSubmatch(body, -1)
	if len(matches) == 0 {
		return []string{issue.GetTitle()}, fmt.Errorf("no release notes found")
	}
	var notes []string
	for _, match := range matches {
		if len(match) > 1 {
			releaseNoteText := strings.TrimSpace(match[1])
			releaseNoteText = newlinePattern.ReplaceAllString(releaseNoteText, " ")
			notes = append(notes, releaseNoteText)
		}
	}
	return notes, nil
}

// extractReleaseNote extracts release notes from a list of issues
func extractReleaseNote(repo string, issues []*github.Issue) ([]*ReleaseNoteIssueData, error) {
	issueDataList := []*ReleaseNoteIssueData{}
	for _, issue := range issues {
		logrus.WithField("issue", issue.GetNumber()).Debug("Extracting release notes")
		notes, err := extractReleaseNoteFromIssue(issue)
		if err != nil && len(notes) == 0 {
			logrus.WithError(err).Errorf("Failed to extract release notes for issue %d", issue.GetNumber())
			return nil, err
		}
		for _, note := range notes {
			note = strings.TrimSpace(note)
			if note == "TBD" {
				logrus.WithFields(logrus.Fields{
					"url":    issue.GetHTMLURL(),
					"author": issue.GetUser().GetLogin(),
				}).Warnf("Release note is TBD, please update the issue")
			}
			issueData := &ReleaseNoteIssueData{
				ID:     issue.GetNumber(),
				Note:   note,
				Repo:   repo,
				URL:    issue.GetHTMLURL(),
				Author: issue.GetUser().GetLogin(),
			}
			issueDataList = append(issueDataList, issueData)
		}
	}
	return issueDataList, nil
}

// outputReleaseNotes outputs the release notes to a file
func outputReleaseNotes(issueDataList []*ReleaseNoteIssueData, outputFilePath string) error {
	dir := filepath.Dir(outputFilePath)
	if err := os.MkdirAll(dir, fsutil.DirPerms); err != nil {
		logrus.WithError(err).Errorf("Failed to create release notes folder %s", dir)
		return err
	}
	logrus.WithField("template", releaseNoteTemplate).Debug("Parsing release note template")
	tmpl, err := template.New("release-note").Parse(releaseNoteTemplate)
	if err != nil {
		logrus.WithError(err).Error("Failed to parse release note template")
		return err
	}
	logrus.Debug("Generating release notes from template")
	date := time.Now().Format("02 Jan 2006")
	data := &ReleaseNoteData{
		Date:         date,
		OtherChanges: issueDataList,
	}
	releaseNotedFile, err := os.Create(outputFilePath)
	if err != nil {
		logrus.WithError(err).Error("Failed to create release notes file")
		return err
	}
	defer func() { _ = releaseNotedFile.Close() }()
	if err := tmpl.Execute(releaseNotedFile, data); err != nil {
		logrus.WithError(err).Error("Failed to execute release note template")
		return err
	}
	return nil
}

// ReleaseNotes generates release notes for a milestone
// and outputs it to a file in <outputDir>/release-notes/<milestone>-release-notes.md
func ReleaseNotes(githubClient *github.Client, owner, repoRootDir, outputDir string, ver version.Version) (string, error) {
	if outputDir == "" && repoRootDir == "" {
		return "", fmt.Errorf("either outputDir or repoRootDir must be set")
	}
	if outputDir == "" {
		outputDir = releaseNoteDirPath(repoRootDir)
	}
	if owner != defaults.ProjectCalicoOrg {
		logrus.WithField("org", owner).Warnf("generating release notes outside of %s GitHub organization is not supported, switching back to %s", defaults.ProjectCalicoOrg, defaults.ProjectCalicoOrg)
		owner = defaults.ProjectCalicoOrg
	}

	logrus.Infof("Generating release notes for %s", ver.String())
	milestone := ver.Milestone(defaults.ProductName)
	releaseNoteDataList := []*ReleaseNoteIssueData{}
	opts := &github.MilestoneListOptions{
		State: string(allState),
	}
	prIssues := []*github.Issue{}
	for _, repo := range repos {
		milestoneNumber, err := milestoneNumber(githubClient, owner, repo, milestone, opts)
		if err != nil {
			logrus.WithError(err).Warnf("Failed to retrieve milestone for %s", repo)
			continue
		}
		logrus.WithField("repo", repo).Debugf("Found milestone %s: %d", milestone, milestoneNumber)
		logrus.WithField("repo", repo).Debug("Getting issues")
		prIssuesByRepo, err := prIssuesByRepo(githubClient, owner, repo, &github.IssueListByRepoOptions{
			Milestone: strconv.Itoa(milestoneNumber),
			State:     string(allState),
		})
		if err != nil {
			logrus.WithError(err).Errorf("Failed to get issues for %s", repo)
			return "", err
		}
		logrus.WithField("repo", repo).Debugf("Found %d PRs", len(prIssuesByRepo))
		prIssues = append(prIssues, prIssuesByRepo...)
		closedReleaseNoteIssues := []*github.Issue{}
		for _, issue := range prIssuesByRepo {
			if issue.GetState() == string(closedState) {
				for _, label := range issue.Labels {
					if label.GetName() == releaseNoteRequiredLabel {
						closedReleaseNoteIssues = append(closedReleaseNoteIssues, issue)
					}
				}
			}
		}
		relNoteDataList, err := extractReleaseNote(repo, closedReleaseNoteIssues)
		if err != nil {
			logrus.WithError(err).Error("Failed to extract release notes")
			return "", err
		}
		releaseNoteDataList = append(releaseNoteDataList, relNoteDataList...)
	}
	if len(prIssues) == 0 {
		logrus.WithField("milestone", milestone).Error("No PRs found for milestone")
		return "", fmt.Errorf("no PRs found for milestone %s", milestone)
	}

	if len(releaseNoteDataList) == 0 {
		logrus.WithField("milestone", milestone).Warn("No closed issues requiring release notes found in milestone")
	}
	releaseNoteFilePath := releaseNoteFilePathFromDir(outputDir, ver.String())
	if err := outputReleaseNotes(releaseNoteDataList, releaseNoteFilePath); err != nil {
		logrus.WithError(err).Error("Failed to output release notes")
		return "", err
	}
	return releaseNoteFilePath, nil
}

func releaseNoteDirPath(rootDir string) string {
	return filepath.Join(rootDir, ReleaseNotesDir)
}

func releaseNoteFilePathFromDir(dir, version string) string {
	return filepath.Join(dir, fmt.Sprintf("%s-release-notes.md", version))
}

func ReleaseNoteFilePath(repoRootDir, version string) string {
	return releaseNoteFilePathFromDir(releaseNoteDirPath(repoRootDir), version)
}

// CheckReleaseNotes fails unless path is a non-empty file.
func CheckReleaseNotes(path string) error {
	info, err := os.Stat(path)
	switch {
	case err != nil:
		return fmt.Errorf("release notes file is invalid: %w", err)
	case info.IsDir():
		return fmt.Errorf("release notes file is invalid: %s is a directory", path)
	case info.Size() == 0:
		return fmt.Errorf("release notes file is invalid: %s is empty", path)
	}
	return nil
}

// CheckCommittedNotes fails unless HEAD holds ver's notes, which the GitHub
// release links to.
func CheckCommittedNotes(g command.GitRunner, ver version.Version) error {
	path := ReleaseNoteFilePath("", ver.String())
	size, err := g.Run("cat-file", "-s", "HEAD:"+path)
	if err != nil {
		return fmt.Errorf("no committed release notes at %s; `make release-prep` opens the PR that adds them: %w", path, err)
	}
	if strings.TrimSpace(size) == "0" {
		return fmt.Errorf("release notes at %s are empty", path)
	}
	return nil
}

// Notes writes one version's release notes.
type Notes struct {
	RepoRoot string
	Owner    string

	// Client and Version are functions so that a plan with notes off needs
	// neither a credential nor a version.
	Client  func() *github.Client
	Version func() (version.Version, error)
}

// BuildNode returns the step that writes the notes under outputDir.
func (n Notes) BuildNode(outputDir string, on bool) plan.Node {
	return plan.Node{
		Name: ReleaseNotesStep,
		When: func() bool { return on },
		Do:   func() error { return n.write(filepath.Join(outputDir, ReleaseNotesDir)) },
		Verify: func() error {
			ver, err := n.Version()
			if err != nil {
				return err
			}
			return CheckReleaseNotes(ReleaseNoteFilePath(outputDir, ver.String()))
		},
	}
}

func (n Notes) write(dir string) error {
	ver, err := n.Version()
	if err != nil {
		return err
	}
	_, err = ReleaseNotes(n.Client(), n.Owner, n.RepoRoot, dir, ver)
	return err
}

// NotesPR is the PR that adds the notes to a release branch.
type NotesPR struct {
	Base string

	// Ready reports whether Base can take the notes for this version. Base is at
	// the remote's commit by then.
	Ready func() error
}

// PrepNodes returns the steps that commit the notes to the version's build branch
// and open the PR.
func (n Notes) PrepNodes(d *branch.Driver, p NotesPR) ([]plan.Node, error) {
	ver, err := n.Version()
	if err != nil {
		return nil, err
	}
	nodes, err := d.ChangeNodes(branch.Change{
		Base:    p.Base,
		Head:    branch.BuildBranch(ver),
		Message: "Release notes for " + ver.String(),
		Edit:    func() ([]string, error) { return []string{ReleaseNoteFilePath("", ver.String())}, n.write("") },
	}, ReleaseNotesStep)
	if err != nil {
		return nil, err
	}
	if !nodes[0].When() {
		logrus.Warnf("%s has other commits or a tag, so its release notes are not written again. To update them, merge %s into it and run `make release-notes` there", branch.BuildBranch(ver), p.Base)
	}
	check := plan.Node{Name: prepNotesStep, Preflight: func() error { return p.check(d, ver) }}
	return append([]plan.Node{check}, nodes...), nil
}

func (p NotesPR) check(d *branch.Driver, ver version.Version) error {
	path := ReleaseNoteFilePath("", ver.String())
	g := command.Git(command.Runner(d.Runner)).In(d.RepoRoot)
	fix := fmt.Sprintf("run `git checkout %s && git pull %s %s` before writing release notes", p.Base, d.Remote, p.Base)
	if err := branch.CheckCurrent(g, p.Base, d.Remote, fix); err != nil {
		return err
	}
	// Writing them again would undo the edits people made to them.
	if _, err := g.Run("cat-file", "-e", p.Base+":"+path); err == nil {
		return fmt.Errorf("%s already has %s; open a PR to change it", p.Base, path)
	}
	// The dirty check does not see untracked files, and this one may hold edits.
	draft, err := g.Run("ls-files", "--others", "--", path)
	if err != nil {
		return fmt.Errorf("look for a draft of the release notes: %w", err)
	}
	if draft != "" {
		return fmt.Errorf("%s is not committed; move or delete it, since it would be overwritten", path)
	}
	errs := []error{p.Ready()}
	if !d.Validate {
		return errors.Join(errs...)
	}
	if dirty, err := g.Dirty(); err != nil {
		errs = append(errs, err)
	} else if dirty {
		errs = append(errs, fmt.Errorf("there are uncommitted changes in the repository, please commit or stash them before writing release notes"))
	}
	return errors.Join(errs...)
}
