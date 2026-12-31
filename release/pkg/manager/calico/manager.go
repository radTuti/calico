// Copyright (c) 2021-2026 Tigera, Inc. All rights reserved.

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
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	gogithub "github.com/google/go-github/v53/github"
	"github.com/sirupsen/logrus"

	"github.com/projectcalico/calico/release/internal/archives"
	"github.com/projectcalico/calico/release/internal/binaries"
	"github.com/projectcalico/calico/release/internal/branch"
	"github.com/projectcalico/calico/release/internal/charts"
	"github.com/projectcalico/calico/release/internal/command"
	"github.com/projectcalico/calico/release/internal/defaults"
	"github.com/projectcalico/calico/release/internal/distribution"
	"github.com/projectcalico/calico/release/internal/fsutil"
	"github.com/projectcalico/calico/release/internal/github"
	"github.com/projectcalico/calico/release/internal/hashreleaseserver"
	"github.com/projectcalico/calico/release/internal/images"
	"github.com/projectcalico/calico/release/internal/imagescanner"
	"github.com/projectcalico/calico/release/internal/manifests"
	"github.com/projectcalico/calico/release/internal/operator"
	"github.com/projectcalico/calico/release/internal/outputs"
	"github.com/projectcalico/calico/release/internal/plan"
	"github.com/projectcalico/calico/release/internal/registry"
	"github.com/projectcalico/calico/release/internal/version"
)

// Global configuration for releases.
const (
	binDir = "bin"
)

const (
	prepBuildStep   = "prep-build"
	prepPublishStep = "prep-publish"
)

var (
	releaseBuildSteps     = []string{branch.CreateTagStep}
	hashreleaseBuildSteps = []string{outputs.ReleaseNotesStep}
	sharedBuildSteps      = []string{
		operator.Step, images.Step, binaries.Step, binaries.E2EStep, charts.Step, manifests.Step,
		archives.WindowsStep, archives.Step,
	}
	sharedPublishSteps      = []string{operator.Step, images.Step, charts.Step, outputs.MetadataStep, outputs.ChecksumStep}
	releasePublishSteps     = slices.Concat([]string{branch.PushTagStep, github.ReleaseStep, charts.IndexStep}, branch.BumpSteps)
	hashreleasePublishSteps = []string{hashreleaseserver.PublishStep}

	PrepSteps = func() []string { return branch.ChangeSteps(outputs.ReleaseNotesStep) }

	// BuildSteps are the steps a release build can skip, in the order they run.
	BuildSteps = func() []string { return slices.Concat(releaseBuildSteps, sharedBuildSteps) }

	// HashreleaseBuildSteps are the steps a hashrelease build can skip, in the
	// order they run.
	HashreleaseBuildSteps = func() []string {
		return slices.Concat(hashreleaseBuildSteps, sharedBuildSteps)
	}

	// PublishSteps are the steps a release publish can skip, in the order they run.
	PublishSteps = func() []string { return slices.Concat(sharedPublishSteps, releasePublishSteps) }

	// HashreleasePublishSteps are the steps a hashrelease publish can skip, in the
	// order they run.
	HashreleasePublishSteps = func() []string {
		return slices.Concat(sharedPublishSteps, hashreleasePublishSteps)
	}
)

var (
	// Default defaultRegistries to which all release images are pushed.
	defaultRegistries = registry.DefaultCalicoRegistries

	// defaultPPAsURL lists the PPAs that hold the OpenStack packages.
	defaultPPAsURL = "https://launchpad.net/~project-calico/+archive/ubuntu"

	calicoRepo = github.Repo{Owner: defaults.ProjectCalicoOrg, Name: defaults.CalicoRepoName}

	defaultBranch = defaults.Branch

	branchTagTarget = "retag-build-images-with-registries push-images-to-registries push-manifests"

	// Windows ships one manifest, so its branch tag is a registry-side copy.
	windowsBranchTagTarget = "retag-windows-image-with-registries"

	windowsBranchTagDirs = slices.Clone(images.WindowsReleaseDirs)
)

func NewManager(opts ...Option) (*CalicoManager, error) {
	// Configure defaults here.
	b := &CalicoManager{
		runner:           command.RealRunner,
		productCode:      defaults.ProductCode,
		ppasURL:          defaultPPAsURL,
		validate:         true,
		validateBranch:   true,
		manifests:        true,
		images:           true,
		archiveImages:    true,
		binaries:         true,
		ocpBundle:        true,
		tarball:          true,
		windowsArchive:   true,
		helmCharts:       true,
		helmIndex:        true,
		e2eBinaries:      true,
		releaseNotes:     false,
		gitRef:           true,
		githubRelease:    true,
		imageRegistries:  defaultRegistries,
		helmRepoURL:      charts.DefaultRepoURL,
		helmRegistries:   registry.DefaultHelmRegistries,
		operatorRegistry: registry.DefaultOperatorRegistry,
		operatorImage:    registry.OperatorImage,
	}

	for _, o := range opts {
		if err := o(b); err != nil {
			return nil, fmt.Errorf("applying option: %w", err)
		}
	}
	if b.repoRoot == "" {
		return nil, fmt.Errorf("no repo root specified")
	}
	logrus.WithField("repoRoot", b.repoRoot).Info("Using repo root")
	if b.logsDir != "" {
		logrus.WithField("logsDir", b.logsDir).Info("Per-step logs enabled")
	}

	// Skipping images means using the published ones, which the images step resolves.
	if b.planOptions.Skip[images.Step] {
		b.images = false
		b.planOptions.Skip = maps.Clone(b.planOptions.Skip)
		delete(b.planOptions.Skip, images.Step)
	}
	return b, nil
}

type CalicoManager struct {
	// Allow specification of command runner so it can be overridden in tests.
	runner command.CommandRunner

	// releaseImages defaults to sweeping the release dirs with make.
	releaseImages func() ([]string, error)

	// The product code for the release.
	productCode string

	// ppasURL is where the release's PPA must exist. Empty checks for none.
	ppasURL string

	// The abs path of the root of the repository.
	repoRoot string

	// isHashRelease is a flag to indicate that we should build a hashrelease.
	isHashRelease bool

	ci bool

	// archiveImages controls whether we should archive container images in release tarball.
	archiveImages bool

	// validate is a flag to indicate that we should skip pre-release validation.
	validate bool

	// validateBranch is a flag to indicate if branch validation should fail the run.
	validateBranch bool

	// calicoVersion is the version of calico to release.
	calicoVersion version.Version

	// chartVersion is the version of the helm chart to build.
	chartVersion string

	// operator variables
	operatorImage    string
	operatorRegistry string
	operatorVersion  string

	// imageReleaseDirs limits image building and publishing to these
	// directories. Empty means all of them.
	imageReleaseDirs []string

	resolveDigest registry.DigestResolver

	// outputDir is the directory to which we should write release artifacts, and from
	// which we should read them for publishing.
	outputDir string

	recordsDir string

	// tmpDir is the directory to which we should write temporary files.
	tmpDir string

	// logsDir is where per-step build/publish logs are written. Each long-running
	// make invocation gets its own file under <logsDir>/<phase>/<component>.log so
	// that timing and failures for an individual component are easy to dig into
	// after a run, and the directory can be uploaded as a CI artifact.
	logsDir string

	gitRef        bool
	githubRelease bool
	draftRelease  bool
	awsProfile    string
	s3Bucket      string

	// imageRegistries is the list of imageRegistries to which we should publish images.
	imageRegistries []string

	// helmRegistries is the list of OCI-based registries to which we should publish charts.
	helmRegistries []string

	// helmRepoURL is the URL of the helm chart repository.
	helmRepoURL string

	repo github.Repo

	// mainBranch is the default branch for the repo
	// It is also where a new release branch is cut from.
	mainBranch string

	// devTagIdentifier is the suffix used to mark a tag as a development tag.
	devTagIdentifier string

	// releaseBranchPrefix is the prefix for the release branch.
	releaseBranchPrefix string

	// architectures is the list of architectures for which we should build images.
	// If empty, we build for all.
	architectures []string

	// hashrelease configuration.
	publishHashrelease bool
	hashrelease        hashreleaseserver.Hashrelease
	hashreleaseConfig  hashreleaseserver.Config

	// image scanning configuration.
	imageScanning       bool
	imageScanningConfig imagescanner.Config
	components          map[string]registry.Component
	// Resolved before the product images; a product adds its own.
	imageDependencies []images.Dependency

	// Unified step flags.
	manifests      bool
	images         bool
	binaries       bool
	ocpBundle      bool
	windowsArchive bool
	tarball        bool
	helmCharts     bool
	helmIndex      bool
	e2eBinaries    bool
	releaseNotes   bool

	planOptions  plan.Options
	buildNodes   func() []plan.Node
	publishNodes func() []plan.Node
	operator     operator.Driver

	retagImages  bool
	fromRegistry string
	fromTag      string
}

func (r *CalicoManager) canBuildValidation() error {
	var errStack error
	if r.calicoVersion.String() == "" {
		errStack = errors.Join(errStack, fmt.Errorf("no calico version specified"))
	}
	if r.outputDir == "" {
		errStack = errors.Join(errStack, fmt.Errorf("no output directory specified"))
	}

	if r.operatorVersion == "" {
		errStack = errors.Join(errStack, fmt.Errorf("no operator version specified"))
	}
	if (r.images || r.archiveImages) && len(r.imageRegistries) == 0 {
		errStack = errors.Join(errStack, fmt.Errorf("no image registries specified"))
	}
	if errStack != nil {
		return errStack
	}
	logrus.WithField("version", r.calicoVersion.String()).Info("Using product version")
	logrus.WithField("operatorVersion", r.operatorVersion).Info("Using operator version")
	logrus.WithField("registries", r.imageRegistries).Info("Using image registries for release")
	if r.isHashRelease {
		return r.PreHashreleaseValidate()
	}
	return r.PreReleaseValidate()
}

func (r *CalicoManager) Build() error {
	nodes := r.buildPlan
	if r.buildNodes != nil {
		nodes = r.buildNodes
	}
	p, err := plan.New(r.planOptions, nodes()...)
	if err != nil {
		return err
	}
	return p.Run()
}

func (r *CalicoManager) createDirs() error {
	var errStack []error
	if err := os.MkdirAll(r.uploadDir(), fsutil.DirPerms); err != nil {
		errStack = append(errStack, fmt.Errorf("failed to create output dir: %s", err))
	}
	if r.tmpDir != "" {
		if err := os.MkdirAll(r.tmpDir, fsutil.DirPerms); err != nil {
			errStack = append(errStack, fmt.Errorf("failed to create temp dir: %s", err))
		}
	}
	return errors.Join(errStack...)
}

func (r *CalicoManager) mustBuildValidation() error {
	var errs []error
	if r.outputDir == "" {
		errs = append(errs, fmt.Errorf("no output directory specified"))
	}
	if r.recordsDir == "" {
		errs = append(errs, fmt.Errorf("no records directory specified"))
	}
	if !r.isHashRelease || r.releaseNotes {
		if err := r.repo.Validate(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (r *CalicoManager) buildPlan() []plan.Node {
	nodes := []plan.Node{
		{
			Name: prepBuildStep,
			Preflight: func() error {
				if err := r.mustBuildValidation(); err != nil {
					return err
				}
				if !r.validate {
					return nil
				}
				return r.canBuildValidation()
			},
			Do: r.createDirs,
			Verify: func() error {
				var errs []error
				for _, dir := range []string{r.uploadDir(), r.tmpDir} {
					if dir == "" {
						continue
					}
					if ok, err := fsutil.DirExists(dir); err != nil {
						errs = append(errs, err)
					} else if !ok {
						errs = append(errs, fmt.Errorf("%s is not a directory", dir))
					}
				}
				return errors.Join(errs...)
			},
		},
	}
	if r.isHashRelease {
		nodes = append(nodes, r.notes(r.treeVersion).BuildNode(r.outputDir, r.releaseNotes && r.hasReleaseNotes()))
	} else {
		nodes = append(nodes, branch.TagNode(command.Git(r.runner).In(r.repoRoot), r.calicoVersion.String(), r.validate))
	}
	nodes = append(
		nodes,
		r.operatorNode(),
		plan.Node{
			Name:      images.Step,
			When:      func() bool { return r.images },
			Preflight: r.checkReleaseRegistries,
			Do:        r.buildContainerImages,
			Verify: func() error {
				return images.Built(
					r.repoRoot, r.calicoVersion.String(),
					r.buildVariants(),
					images.WithRunner(r.runner),
					images.WithRegistries(r.imageRegistries...),
					images.WithArches(r.architectures...),
				)
			},
		},
		plan.Node{
			Name:   binaries.Step,
			When:   func() bool { return r.binaries },
			Do:     r.buildBinaries,
			Verify: r.binariesBuilt,
		},
		plan.Node{
			Name:   binaries.E2EStep,
			When:   r.shipE2EBinaries,
			Do:     r.buildE2EBinaries,
			Verify: r.e2eBinariesBuilt,
		},
		plan.Node{
			Name:   charts.Step,
			When:   func() bool { return r.helmCharts },
			Do:     r.BuildHelm,
			Verify: func() error { return charts.Built(r.chart()) },
		},
		plan.Node{
			Name: manifests.Step,
			When: func() bool {
				return (r.isHashRelease && r.manifests) || r.ocpBundle
			},
			Preflight: func() error {
				if r.validate && r.isHashRelease && r.ocpBundle && !r.manifests {
					return fmt.Errorf("cannot build OCP bundle without manifests")
				}
				return nil
			},
			Do:     r.buildManifests,
			Verify: func() error { return manifests.Built(r.manifestsRoot(), r.uploadDir(), r.ocpBundle) },
		},
		plan.Node{
			Name:   archives.WindowsStep,
			When:   func() bool { return r.windowsArchive },
			Do:     r.buildWindowsArchive,
			Verify: func() error { return archives.WindowsBuilt(r.archive()) },
		},
		plan.Node{
			Name:     archives.Step,
			When:     func() bool { return r.tarball },
			Requires: r.releaseArchiveRequires(),
			Preflight: func() error {
				_, err := r.archiveSources()
				return err
			},
			Do:     r.buildReleaseTar,
			Verify: func() error { return archives.Built(r.archive()) },
		},
	)
	return nodes
}

func (r *CalicoManager) hasReleaseNotes() bool {
	return r.repo.Is(calicoRepo)
}

func (r *CalicoManager) checkReleaseNotes() error {
	if !r.hasReleaseNotes() {
		return nil
	}
	return outputs.CheckCommittedNotes(command.Git(r.runner).In(r.repoRoot), r.calicoVersion)
}

func (r *CalicoManager) operatorNode() plan.Node {
	return plan.Node{
		Name:      operator.Step,
		Preflight: r.operator.Preflight,
		Do:        func() error { return r.operator.Do() },
		When:      func() bool { return r.operator.Do != nil },
		Verify:    r.operator.Verify,
	}
}

// Unbuilt images are pulled instead, and a release stages the checked-in
// manifests, so neither needs its step.
func (r *CalicoManager) releaseArchiveRequires() []string {
	var req []string
	if r.archiveImages && r.images {
		req = append(req, images.Step)
	}
	if r.binaries {
		req = append(req, binaries.Step)
	}
	if r.manifests && r.isHashRelease {
		req = append(req, manifests.Step)
	}
	return req
}

func (r *CalicoManager) BuildMetadata(dir string) error {
	d := r.metadataDigests()
	released := r.releasedComponents()
	op, hasOperator := released[r.operatorImage]
	delete(released, r.operatorImage)
	components, err := images.Metadata(r.recordsDir, released, d)
	if err != nil {
		return fmt.Errorf("images metadata: %w", err)
	}
	if hasOperator {
		if components[r.operatorImage], err = operator.Metadata(r.recordsDir, op, d); err != nil {
			return fmt.Errorf("operator metadata: %w", err)
		}
	}
	charts, err := r.chartsMetadata(d)
	if err != nil {
		return err
	}
	artifacts, err := r.artifacts(dir)
	if err != nil {
		return err
	}
	source, err := r.sourceMetadata()
	if err != nil {
		return err
	}
	return outputs.BuildMetadata(&outputs.Metadata{
		Version:         r.calicoVersion.String(),
		OperatorVersion: r.operatorVersion,
		ChartVersion:    r.chart().Version(),
		Source:          source,
		Charts:          charts,
		Artifacts:       artifacts,
		Components:      components,
	}, dir)
}

// A local run pushes no images, so their digests cannot be required.
func (r *CalicoManager) metadataDigests() outputs.Digests {
	return outputs.Digests{Resolve: r.digestResolver(), Require: !r.isHashRelease && !r.planOptions.Local}
}

func (r *CalicoManager) metadataRequires() []string {
	req := []string{images.Step}
	if r.operator.Do != nil {
		req = append(req, operator.Step)
	}
	if r.helmCharts {
		req = append(req, charts.Step)
	}
	return req
}

// A detached HEAD, as CI often checks out, has no branch to record.
func (r *CalicoManager) sourceMetadata() (outputs.Source, error) {
	commit, err := r.git("rev-parse", "HEAD")
	if err != nil {
		return outputs.Source{}, fmt.Errorf("resolve HEAD: %w", err)
	}
	branch, err := r.git("rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return outputs.Source{}, fmt.Errorf("determining branch: %w", err)
	}
	src := outputs.Source{
		Repository: r.repo.FullName(),
		Commit:     strings.TrimSpace(commit),
	}
	if b := strings.TrimSpace(branch); b != "HEAD" {
		src.Branch = b
	}
	if !r.isHashRelease && r.gitRef {
		src.Tag = r.calicoVersion.String()
	}
	return src, nil
}

// artifacts describes the files in dir that users download, at the URL the
// release serves them from.
func (r *CalicoManager) artifacts(dir string) ([]outputs.Artifact, error) {
	var base string
	switch {
	case r.isHashRelease && r.publishHashrelease:
		base = r.hashrelease.URL()
	case !r.isHashRelease && r.githubRelease:
		base = r.repo.DownloadURL(r.calicoVersion.String())
	default:
		return nil, nil
	}
	return outputs.Artifacts(dir, base, github.AssetsFilter...)
}

// Each chart is recorded at the first registry it was published to.
func (r *CalicoManager) chartsMetadata(d outputs.Digests) (*outputs.Charts, error) {
	if !r.helmCharts {
		return nil, nil
	}
	if len(r.helmRegistries) == 0 {
		return nil, fmt.Errorf("no helm chart registries specified")
	}
	chart := r.chart()
	downloadURL, err := r.chartsURL()
	if err != nil {
		return nil, err
	}
	at := charts.Published{Registry: r.helmRegistries[0], DownloadURL: downloadURL}
	switch {
	case !r.helmIndex:
	case r.isHashRelease:
		at.Index = r.hashrelease.URL(charts.DirName)
	default:
		at.Index = chart.Repo()
	}
	return charts.Metadata(r.recordsDir, chart, at, d)
}

// Fetch the registry from the calicoctl manifest file.
// For hashrelease, it looks in the hashrelease source directory.
func (r *CalicoManager) getRegistryFromManifests() (string, error) {
	root := r.repoRoot
	if r.isHashRelease {
		if _, err := os.Stat(filepath.Join(manifests.Dir(r.hashrelease.Source), manifests.RegistryFile)); err != nil {
			// if the file does not exist, fall back to the default image registry.
			return r.imageRegistries[0], nil
		}
		root = r.hashrelease.Source
	}
	return manifests.Registry(root)
}

func (r *CalicoManager) PreHashreleaseValidate() error {
	var errStack error
	if err := r.checkBranch(func() error {
		at, err := r.checkout()
		if err != nil {
			return err
		}
		switch at.Kind {
		case branch.OnRelease, branch.OnOwnStream:
			return nil
		case branch.OnMain:
			ver, err := r.treeVersion()
			if err != nil {
				return err
			}
			return branch.RequireDevTag(command.Git(r.runner).In(r.repoRoot), at.Name, ver, r.devTagIdentifier)
		}
		return fmt.Errorf("checkout is not on a release branch")
	}); err != nil {
		errStack = errors.Join(errStack, err)
	}
	dirty, err := command.Git(r.runner).In(r.repoRoot).Dirty()
	if err != nil {
		return fmt.Errorf("failed to check if git is dirty: %w", err)
	}
	if dirty {
		errStack = errors.Join(errStack, fmt.Errorf("there are uncommitted changes in the repository, please commit or stash them before building the hashrelease"))
	}
	return errStack
}

// treeVersion returns the product version the chart values name.
func (r *CalicoManager) treeVersion() (version.Version, error) {
	ver, _, err := charts.Versions(r.repoRoot)
	return ver, err
}

func (r *CalicoManager) checkBranch(check func() error) error {
	err := check()
	if err == nil || r.validateBranch {
		return err
	}
	logrus.WithError(err).Warn("Using the wrong branch")
	return nil
}

func (r *CalicoManager) PreReleaseValidate() error {
	errs := []error{r.prepPrereqs()}
	// Check that the repository is not a shallow clone. We need correct history.
	if out, err := r.git("rev-parse", "--is-shallow-repository"); err != nil {
		errs = append(errs, fmt.Errorf("rev-parse failed: %w", err))
	} else if strings.TrimSpace(out) == "true" {
		errs = append(errs, fmt.Errorf("attempt to release from a shallow clone is not possible"))
	}
	return errors.Join(append(errs, r.checkReleaseNotes(), r.checkPPA(), r.releasePrereqs())...)
}

// checkPPA fails when the release stream has no PPA, which only a person can
// create. Its packages upload after the release is out, too late to find that.
func (r *CalicoManager) checkPPA() error {
	if r.ppasURL == "" || r.planOptions.Local {
		return nil
	}
	sv := r.calicoVersion.Semver()
	name := fmt.Sprintf("calico-%d.%d", sv.Major(), sv.Minor())
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Get(r.ppasURL + "/" + name)
	if err != nil {
		logrus.WithError(err).Warnf("Could not check for the %s PPA", name)
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return fmt.Errorf("no %s PPA in Launchpad for the OpenStack packages; create it first", name)
	default:
		logrus.WithField("status", resp.Status).Warnf("Could not check for the %s PPA", name)
	}
	return nil
}

// prepPrereqs checks that the checkout is ready to release.
func (r *CalicoManager) prepPrereqs() error {
	var errs []error
	if dirty, err := command.Git(r.runner).In(r.repoRoot).Dirty(); err != nil {
		errs = append(errs, fmt.Errorf("failed to check if git repo is clean: %w", err))
	} else if dirty {
		errs = append(errs, fmt.Errorf("there are uncommitted changes in the repository, please commit or stash them before building the release"))
	}
	errs = append(errs, r.checkBranch(r.onReleaseBranch))
	if !version.IsOperatorRelease(r.operatorVersion) {
		errs = append(errs, fmt.Errorf("operator version (%s) is not a release version", r.operatorVersion))
	}
	if !r.calicoVersion.IsRelease() {
		errs = append(errs, fmt.Errorf("version (%s) is not a release version", r.calicoVersion.String()))
	}
	errs = append(
		errs,
		branch.CheckTagFree(command.Git(r.runner).In(r.repoRoot), r.calicoVersion.String(), r.repo.Remote),
		manifests.AssertVersions(r.manifestValues(), manifests.WithRunner(r.runner)),
	)
	return errors.Join(errs...)
}

// onReleaseBranch fails unless HEAD is on a release branch of the main repo, or
// on this version's build branch.
// Releases are always cut from there, never from a fork.
func (r *CalicoManager) onReleaseBranch() error {
	at, err := r.checkout()
	if err != nil {
		return err
	}
	if at.ReleaseBranch == "" {
		return fmt.Errorf("current branch is %s, expected to be a release branch with prefix %s, or %s. Please switch to the appropriate branch to cut the release", at.Name, r.releaseBranchPrefix, branch.BuildBranch(r.calicoVersion))
	}
	if r.repo.Remote == "" {
		return fmt.Errorf("no git remote to check %s against", at.Name)
	}
	owner, err := r.remoteOwner()
	if err != nil {
		return err
	}
	if owner != r.repo.Owner {
		return fmt.Errorf("current git remote is %s, expected to be from %s. Please switch to a branch from the main repo to cut the release", owner, r.repo.Owner)
	}
	g := command.Git(r.runner).In(r.repoRoot)
	err = branch.CheckHEADOnRemote(g, r.repo.Remote, at.Name)
	if err == nil || at.Kind != branch.OnBuild {
		return err
	}
	// A rerun can come after the build branch was merged and deleted.
	if baseErr := branch.CheckHEADOnRemote(g, r.repo.Remote, at.ReleaseBranch); baseErr != nil {
		return errors.Join(err, baseErr)
	}
	return nil
}

func (r *CalicoManager) BuildHelm() error {
	chart := r.chart()
	opts := []charts.BuildOption{charts.WithRunner(r.runner)}
	if r.helmIndex {
		u, err := r.chartsURL()
		if err != nil {
			return err
		}
		opts = append(opts, charts.WithIndex(u, charts.IndexDir(r.uploadDir()), r.tmpDir))
	}
	if r.isHashRelease {
		opts = append(opts, charts.WithModifiedValues(charts.ValueEditsFor(r.calicoVersion.String(), r.imageRegistries[0], r.operatorImage, r.operatorVersion, r.operatorRegistry)))
	}
	return charts.Build(chart, opts...)
}

func (r *CalicoManager) chartsURL() (string, error) {
	if r.isHashRelease {
		return charts.SiteURL(r.hashrelease.URL(), r.uploadDir())
	}
	return charts.ChartsURL(r.chart()), nil
}

// chart identifies this release's charts to the charts package.
func (r *CalicoManager) chart() charts.Chart {
	return charts.Chart{
		RepoRoot:       r.repoRoot,
		ProductVersion: r.calicoVersion.String(),
		ChartVersion:   r.chartVersion,
		Names:          charts.All(),
		BaseDir:        charts.OutputDir(r.uploadDir()),
		RepoURL:        r.helmRepoURL,
	}
}

func (r *CalicoManager) hashreleaseUpload(requires ...string) distribution.Upload {
	return hashreleaseserver.Upload(hashreleaseserver.UploadOptions{
		Source:      r.uploadDir(),
		Release:     &r.hashrelease,
		Config:      &r.hashreleaseConfig,
		ProductCode: r.productCode,
		Skip:        !r.publishHashrelease,
		DryRun:      r.planOptions.Local,
	}, requires...)
}

func (r *CalicoManager) releaseUploads() []distribution.Upload {
	ver := r.calicoVersion.String()
	vpp := github.Link{
		Text: "VPP data plane release information",
		URL:  github.Repo{Owner: "projectcalico", Name: "vpp-dataplane"}.BlobURL("master", "RELEASE_NOTES.md"),
	}
	notes := []string{vpp.String()}
	// notes = append(notes, "[Upgrade guide]("+docs.Site{Version: r.calicoVersion}.URL("operations", "upgrading")+")")
	if r.helmCharts && len(r.helmRegistries) > 0 {
		var refs []string
		for _, chart := range charts.All() {
			refs = append(refs, "`oci://"+r.helmRegistries[0]+"/"+chart+"`")
		}
		notes = append(notes, "All Helm charts are also in an OCI registry: "+strings.Join(refs, ", ")+".")
	}
	var notesFile string
	if r.hasReleaseNotes() {
		notesFile = outputs.ReleaseNoteFilePath(r.repoRoot, ver)
	}
	return []distribution.Upload{
		branch.TagUpload(branch.PushTagOptions{
			Tag:      ver,
			Remote:   r.repo.Remote,
			RepoRoot: r.repoRoot,
			Skip:     !r.gitRef,
			DryRun:   r.planOptions.Local,
			Runner:   r.runner,
		}),
		github.ReleaseUpload(github.ReleaseOptions{
			Repo:    r.repo,
			Version: r.calicoVersion,
			Source:  r.uploadDir(),
			Notes: github.ReleaseNotes{
				Link: github.Link{
					Text: "on GitHub",
					URL:  r.repo.BlobURL(ver, outputs.ReleaseNoteFilePath("", ver)),
				},
				File: notesFile,
				Artifacts: []github.ReleaseArtifact{
					{Name: archives.ArchiveFileName(r.archive()), Description: "container images, binaries, and kubernetes manifests."},
					{Name: archives.WindowsFileName(ver), Description: "Calico for Windows."},
					{Name: charts.FileName(charts.TigeraOperatorChart, ver), Description: "Calico Helm 3 chart."},
					{Name: charts.FileName(charts.ProjectCalicoV1CRDsChart, ver), Description: "Calico crd.projectcalico.org/v1 CRD chart."},
					{Name: charts.FileName(charts.ProjectCalicoV3CRDsChart, ver), Description: "Calico projectcalico.org/v3 CRD chart (tech-preview)."},
					{Name: manifests.OCPBundleFileName, Description: "Manifest bundle for OpenShift."},
				},
				Notes: notes,
			},
			// A release is cut from the tag, so no git refs means no release.
			Skip:   !r.githubRelease || !r.gitRef,
			Draft:  r.draftRelease,
			DryRun: r.planOptions.Local,
			Runner: r.runner,
		}, outputs.ChecksumStep),
	}
}

func (r *CalicoManager) PublishRelease() error {
	nodes := r.publishPlan
	if r.publishNodes != nil {
		nodes = r.publishNodes
	}
	bump, err := r.bumpNodes()
	if err != nil {
		return err
	}
	if len(bump) > 0 {
		return r.branchDriver(bumpPRLabels).Run(append(nodes(), bump...)...)
	}
	p, err := plan.New(r.planOptions, nodes()...)
	if err != nil {
		return err
	}
	return p.Run()
}

// bumpNodes returns the steps that move the release branch on to its next
// version. With no tag pushed, the version is not released yet.
func (r *CalicoManager) bumpNodes() ([]plan.Node, error) {
	if r.isHashRelease || !r.gitRef {
		return nil, nil
	}
	at, err := r.checkout()
	if err != nil {
		return nil, err
	}
	if at.ReleaseBranch == "" {
		logrus.Warn("Not on a release branch, so there is no version to move on")
		return nil, nil
	}
	return r.branchDriver(bumpPRLabels).NextVersionNodes(branch.NextVersionOptions{
		Branch:       at.ReleaseBranch,
		BranchPrefix: r.releaseBranchPrefix,
		Released:     r.calicoVersion,
		VersionAt:    versionAt,
		SetVersion:   r.setVersion,
	}, branch.PushTagStep)
}

func (r *CalicoManager) publishPlan() []plan.Node {
	nodes := []plan.Node{
		{Name: prepPublishStep, Preflight: r.publishPrereqs},
		r.operatorNode(),
	}
	checks := map[string]func() error{
		branch.PushTagStep: r.checkTagAtHEAD,
	}
	for _, u := range r.uploads() {
		n := distribution.Node(u, distribution.WithRunner(r.runner))
		if check, ok := checks[n.Name]; ok {
			own := n.Preflight
			n.Preflight = func() error { return errors.Join(own(), check()) }
		}
		nodes = append(nodes, n)
	}
	return nodes
}

func (r *CalicoManager) uploads() []distribution.Upload {
	// The registries go first: metadata records the digests they produce
	uploads := []distribution.Upload{
		// images are never off: a skip resolves the earlier run's digests from the registry instead.
		{
			Handler: distribution.Publisher{Kind: images.Step, Action: r.imagesAction(), Check: func() error {
				if len(r.imageRegistries) == 0 {
					return fmt.Errorf("no image registries specified")
				}
				if !r.validate {
					return nil
				}
				if err := r.checkReleaseRegistries(); err != nil {
					return err
				}
				if r.isHashRelease && !r.images {
					return nil
				}
				return r.checkImageVersions()
			}},
			Requires: r.beforeImagesPublish(),
			Verify: func() error {
				if r.images {
					return images.Published(r.repoRoot, r.calicoVersion.String(), r.publishVariants(), r.recordsDir, r.digestResolver(),
						images.WithRunner(r.runner), images.WithRegistries(r.imageRegistries...), images.WithArches(r.architectures...))
				}
				return images.Resolved(r.repoRoot, r.calicoVersion.String(), r.publishVariants(), r.recordsDir, r.digestResolver(),
					images.WithRunner(r.runner), images.WithRegistries(r.imageRegistries...), images.WithArches(r.architectures...))
			},
		},
		{
			Handler: distribution.Publisher{Kind: charts.Step, Action: r.publishHelmCharts, Check: func() error {
				if len(r.helmRegistries) == 0 {
					return fmt.Errorf("no helm chart registries specified")
				}
				return nil
			}},
			Skip: !r.helmCharts,
			Verify: func() error {
				return charts.Pushed(r.chart(), r.helmRegistries, r.recordsDir,
					charts.WithRunner(r.runner), charts.WithResolver(r.digestResolver()))
			},
		},
	}
	uploads = append(
		uploads,
		outputs.MetadataUpload(r.uploadDir(), r.buildMetadata, r.metadataRequires()...),
		// After metadata, so the sums cover it. Both destinations ship the
		// same directory, so neither can own this.
		outputs.ChecksumUpload(r.uploadDir(), github.AssetsFilter...),
	)
	if r.isHashRelease {
		return append(uploads, r.hashreleaseUpload(outputs.ChecksumStep))
	}
	uploads = append(uploads, r.releaseUploads()...)
	return append(uploads, charts.IndexUpload(charts.IndexOptions{
		OutputDir: r.uploadDir(),
		Handler:   distribution.S3Handler(r.awsProfile, r.s3Bucket, r.planOptions.Local),
		Skip:      !r.helmCharts || !r.helmIndex,
	}))
}

func (r *CalicoManager) checkReleaseRegistries() error {
	if !r.validate || r.isHashRelease || !r.repo.Is(calicoRepo) || reflect.DeepEqual(r.imageRegistries, defaultRegistries) {
		return nil
	}
	return fmt.Errorf("image registries cannot be different from default registries for a release")
}

// The images scan sends the operator to ISS, so it must be published first.
func (r *CalicoManager) beforeImagesPublish() []string {
	if r.operator.Do == nil {
		return nil
	}
	return []string{operator.Step}
}

func (r *CalicoManager) buildMetadata() error {
	return r.BuildMetadata(r.uploadDir())
}

// Check general prerequisites for cutting and publishing a release.
func (r *CalicoManager) releasePrereqs() error {
	// A release never runs from main, even with branch validation off.
	if at, err := r.checkout(); err != nil {
		return err
	} else if at.Kind == branch.OnMain {
		return fmt.Errorf("cannot cut release from branch: %s", at.Name)
	}
	if r.planOptions.Local {
		logrus.Info("Skipping the milestone check for a local release")
		return nil
	}
	if milestone, err := github.GetMilestone(context.Background(), github.Client(r.runner).Issues, r.repo, r.calicoVersion); err != nil {
		return fmt.Errorf("%s milestone: %w", r.calicoVersion, err)
	} else if milestone.State != github.MilestoneClosed {
		return fmt.Errorf("%s milestone must be closed", r.calicoVersion)
	}
	return nil
}

func (r *CalicoManager) checkTagAtHEAD() error {
	if !r.validate {
		return nil
	}
	_, err := branch.TagAtHEAD(command.Git(r.runner).In(r.repoRoot), r.calicoVersion.String())
	return err
}

func (r *CalicoManager) componentImages() map[string]string {
	images := map[string]string{}
	for name, component := range r.releasedComponents() {
		if component.Image != "" {
			images[name] = component.String()
		}
	}
	return images
}

func (r *CalicoManager) releasedComponents() map[string]registry.Component {
	released := make(map[string]registry.Component, len(r.components))
	for name, component := range r.components {
		if name == r.operatorImage {
			// A registry flag can move the run's operator off the pin.
			component = r.operatorComponent()
		}
		if component.Image != "" && component.Registry == "" {
			component.Registry = r.imageRegistries[0]
		}
		released[name] = component
	}
	return released
}

func (r *CalicoManager) checkImageVersions() error {
	list := r.releaseImages
	if list == nil {
		list = func() ([]string, error) { return images.ReleaseImages(r.runner, r.repoRoot) }
	}
	names, err := list()
	if err != nil {
		return fmt.Errorf("release images list: %w", err)
	}
	return images.CheckVersions(r.runner, r.imageRegistries, names, r.calicoVersion.String())
}

// Prerequisites specific to publishing a release.
func (r *CalicoManager) publishPrereqs() error {
	if err := r.mustPublishValidation(); err != nil {
		return err
	}
	if !r.validate {
		logrus.Warn("Skipping pre-publish validation")
		return nil
	}
	var errStack error
	if r.calicoVersion.String() == "" {
		errStack = errors.Join(errStack, fmt.Errorf("no calico version specified"))
	}
	if dirty, err := command.Git(r.runner).In(r.repoRoot).Dirty(); dirty || err != nil {
		errStack = errors.Join(errStack, fmt.Errorf("there are uncommitted changes in the repository, please commit or stash them before publishing the release"))
	}
	if errStack != nil {
		return errStack
	}
	logrus.WithField("version", r.calicoVersion.String()).Info("Using product version")
	logrus.WithField("registries", r.imageRegistries).Info("Using image registries for publishing")
	if r.isHashRelease {
		return nil
	}
	// TODO: Verify all required artifacts are present.
	return r.releasePrereqs()
}

func (r *CalicoManager) mustPublishValidation() error {
	var errs error
	if r.outputDir == "" {
		errs = errors.Join(errs, fmt.Errorf("no output directory specified"))
	}
	if r.recordsDir == "" {
		errs = errors.Join(errs, fmt.Errorf("no records directory specified"))
	}
	if err := r.repo.Validate(); err != nil {
		errs = errors.Join(errs, err)
	}
	return errs
}

func (r *CalicoManager) archive() archives.Archive {
	return archives.Archive{
		RepoRoot:        r.repoRoot,
		Version:         r.calicoVersion.String(),
		OperatorVersion: r.operatorVersion,
		OutputDir:       r.uploadDir(),
	}
}

func (r *CalicoManager) buildWindowsArchive() error {
	return archives.BuildWindows(
		r.archive(),
		archives.WithRunner(r.runner),
		archives.WithLogsDir(r.logsDir),
	)
}

// buildManifests regenerates manifests for pinned calico/operator versions and
// builds the manifest-derived OCP bundle.
func (r *CalicoManager) buildManifests() error {
	// Only a hashrelease regenerates: a release ships the checked-in manifests.
	generate := r.isHashRelease && r.manifests
	opts := []manifests.BuildOption{manifests.WithRunner(r.runner), manifests.WithLogsDir(r.logsDir)}
	if r.isHashRelease {
		// A release ships the manifests in the archive instead.
		opts = append(opts, manifests.WithCollect())
	}
	return manifests.Build(r.manifestValues(), generate, r.ocpBundle, opts...)
}

func (r *CalicoManager) manifestValues() manifests.Manifests {
	return manifests.Manifests{
		RepoRoot:  r.repoRoot,
		Version:   r.calicoVersion.String(),
		Operator:  r.operatorComponent(),
		Registry:  r.imageRegistries[0],
		OutputDir: r.uploadDir(),
	}
}

func (r *CalicoManager) operatorComponent() registry.Component {
	return registry.Component{
		Version:  r.operatorVersion,
		Image:    r.operatorImage,
		Registry: r.operatorRegistry,
	}
}

// Compared against the manifests, not the default registries: those can
// disagree, and the checked-in one may be a registry a release must not use.
// Validated before any step runs; see publishPrereqs.
func (r *CalicoManager) uploadDir() string {
	return r.outputDir
}

// TODO: We should produce a tar per architecture that we ship.
// TODO: We should produce windows tars
func (r *CalicoManager) buildReleaseTar() error {
	a := r.archive()
	sources, err := r.archiveSources()
	if err != nil {
		return err
	}
	a.Sources = sources
	return archives.Build(
		a,
		archives.WithRunner(r.runner),
		archives.WithLogsDir(r.logsDir),
	)
}

func (r *CalicoManager) archiveSources() ([]archives.Contributor, error) {
	var sources []archives.Contributor
	if r.archiveImages {
		imgs, err := images.Archive(r.repoRoot, r.calicoVersion.String(), r.imageReleaseDirs,
			images.WithRunner(r.runner),
			images.WithRegistries(r.imageRegistries...),
			images.WithArches(r.architectures...),
			images.WithPull(r.isHashRelease && !r.images))
		if err != nil {
			return nil, fmt.Errorf("archive images: %w", err)
		}
		sources = append(sources, imgs...)
	}
	if r.binaries {
		sources = append(sources, binaries.Archive(r.repoRoot)...)
	}
	if r.manifests {
		sources = append(sources, manifests.Archive(r.manifestsRoot()))
	}
	return sources, nil
}

func (r *CalicoManager) manifestsRoot() string {
	if r.isHashRelease {
		return r.hashrelease.Source
	}
	return r.repoRoot
}

func (r *CalicoManager) binariesBuilt() error {
	return binaries.Built(r.repoRoot, r.architectures)
}

func (r *CalicoManager) buildBinaries() error {
	if err := binaries.Build(
		r.repoRoot, r.calicoVersion.String(),
		binaries.Release(r.uploadDir(), r.architectures...),
		binaries.WithRunner(r.runner),
		binaries.WithLogsDir(r.logsDir),
	); err != nil {
		return fmt.Errorf("build binaries: %w", err)
	}
	return nil
}

func (r *CalicoManager) shipE2EBinaries() bool { return r.e2eBinaries && r.isHashRelease }

func (r *CalicoManager) buildE2EBinaries() error {
	if err := binaries.BuildE2E(
		r.repoRoot, r.calicoVersion.String(), r.architectures, r.uploadDir(),
		binaries.WithRunner(r.runner),
		binaries.WithLogsDir(r.logsDir),
	); err != nil {
		return fmt.Errorf("build e2e binaries: %w", err)
	}
	return nil
}

func (r *CalicoManager) e2eBinariesBuilt() error {
	return binaries.E2EShipped(r.architectures, r.uploadDir())
}

func (r *CalicoManager) buildVariants() []images.Variant {
	return images.NarrowVariants(images.BuildVariants, r.imageReleaseDirs)
}

func (r *CalicoManager) buildContainerImages() error {
	err := images.Build(
		r.repoRoot, r.calicoVersion.String(),
		r.buildVariants(),
		images.WithRunner(r.runner),
		images.WithRegistries(r.imageRegistries...),
		images.WithArches(r.architectures...),
		images.WithLogsDir(r.logsDir),
		images.WithPruneCache(r.ci),
	)
	if err != nil {
		return fmt.Errorf("build images: %w", err)
	}
	return nil
}

func (r *CalicoManager) publishVariants() []images.Variant {
	return images.NarrowVariants(images.PublishVariants, r.imageReleaseDirs)
}

func (r *CalicoManager) publishContainerImages() error {
	opts := []images.PublishOption{
		images.WithRunner(r.runner),
		images.WithRegistries(r.imageRegistries...),
		images.WithArches(r.architectures...),
		images.WithLogsDir(r.logsDir),
		images.WithDependencies(r.dependencies()...),
	}
	if scan := r.scanRequest(); scan != nil {
		opts = append(opts, images.WithScan(scan))
	}
	if r.retagImages {
		opts = append(
			opts,
			images.WithRetag(r.fromRegistry, r.fromTag, !r.gitRef),
			images.FromHashrelease(r.hashrelease.Name),
		)
	}
	if err := images.Publish(
		r.repoRoot, r.calicoVersion.String(),
		r.publishVariants(),
		r.recordsDir, !r.planOptions.Local, r.digestResolver(), opts...,
	); err != nil {
		return fmt.Errorf("publish images: %w", err)
	}
	return r.publishBranchTag()
}

func (r *CalicoManager) imagesAction() func() error {
	if r.images {
		return r.publishContainerImages
	}
	return r.resolveContainerImages
}

func (r *CalicoManager) dependencies() []images.Dependency {
	return append([]images.Dependency{r.resolveOperator}, r.imageDependencies...)
}

// A hashrelease hands out the pinned operator even when this run did not
// publish it, as an earlier run may have.
func (r *CalicoManager) resolveOperator() ([]string, error) {
	if !r.isHashRelease || r.includesOperator() {
		return nil, nil
	}
	err := operator.Resolve(
		r.operatorConfig(),
		operator.Variants(),
		r.recordsDir,
		operator.WithRunner(r.runner),
		operator.WithArches(r.architectures...),
		operator.WithLogsDir(r.logsDir),
		operator.WithResolver(r.digestResolver()),
	)
	return r.checkResolved(r.operatorImage, false, err)
}

func (r *CalicoManager) includesOperator() bool {
	return r.operator.Do != nil && !r.planOptions.Skip[operator.Step]
}

// checkResolved lets an excluded component's missing images pass, and leaves
// the missing ones out of the scan.
func (r *CalicoManager) checkResolved(component string, included bool, err error) ([]string, error) {
	missing, onlyMissing := images.OnlyMissing(err)
	if !onlyMissing || included {
		return nil, err
	}
	logrus.WithField("images", missing).Warn("Images this run does not publish are missing")
	if ref := r.componentImages()[component]; slices.Contains(missing, ref) {
		return []string{ref}, nil
	}
	return nil, nil
}

func (r *CalicoManager) resolveContainerImages() error {
	opts := []images.ResolveOption{
		images.WithRunner(r.runner),
		images.WithRegistries(r.imageRegistries...),
		images.WithArches(r.architectures...),
		images.WithLogsDir(r.logsDir),
		images.WithDependencies(r.dependencies()...),
	}
	if scan := r.scanRequest(); scan != nil {
		opts = append(opts, images.WithScan(scan))
	}
	err := images.Resolve(
		r.repoRoot, r.calicoVersion.String(),
		r.publishVariants(),
		r.recordsDir, r.digestResolver(),
		opts...,
	)
	// A dry run pushes nothing, so images it built are never in the registry.
	if missing, onlyMissing := images.OnlyMissing(err); onlyMissing && r.planOptions.Local {
		logrus.WithField("images", missing).Warn("Dry run, not resolving unpublished images")
		return nil
	}
	if err != nil {
		return fmt.Errorf("resolve images: %w", err)
	}
	return nil
}

// digestResolver reports a published tag's digest, defaulting to the registry.
// Tests substitute one so they never reach the network.
func (r *CalicoManager) digestResolver() registry.DigestResolver {
	if r.resolveDigest != nil {
		return r.resolveDigest
	}
	return registry.ResolveDigest
}

// The images come from the pinned components, so a hashrelease scans what it
// pinned.
func (r *CalicoManager) scanRequest() *images.ScanRequest {
	if !r.imageScanning {
		return nil
	}
	return &images.ScanRequest{
		Config:      r.imageScanningConfig,
		ProductCode: r.productCode,
		Images:      slices.Collect(maps.Values(r.componentImages())),
		Stream:      r.calicoVersion.PrimaryStream(),
		Release:     !r.isHashRelease,
		OutputDir:   r.tmpDir,
		DryRun:      r.planOptions.Local,
	}
}

// publishBranchTag moves the branch-named tag (e.g. release-v3.33) onto the
// images just published, so the branch always has a pullable tag between
// official releases.
func (r *CalicoManager) publishBranchTag() error {
	reg := r.imageRegistries[0]
	at, err := r.checkout()
	if err != nil {
		return fmt.Errorf("release branch: %w", err)
	}
	branch := at.ReleaseBranch
	if at.Name == defaultBranch {
		branch = at.Name
	}
	if branch == "" {
		logrus.WithField("branch", at.Name).Info("Not on a release branch")
		return nil
	}
	if registry.DefaultProductRegistry != reg {
		logrus.WithFields(logrus.Fields{
			"registry": reg,
			"branch":   branch,
		}).Warning("Skip moving the branch tag outside the default registry")
		return r.publishOperatorBranchTag(branch)
	}
	registry, err := r.getRegistryFromManifests()
	if err != nil {
		return fmt.Errorf("get registry from manifests: %w", err)
	}
	variants := []images.Variant{{
		Name:        images.StandardVariant,
		Target:      branchTagTarget,
		ReleaseDirs: images.VariantDirs(images.StandardVariants(images.PublishVariants)),
	}}
	if len(windowsBranchTagDirs) > 0 {
		variants = append(variants, images.Variant{
			Name:        images.WindowsVariant,
			Target:      windowsBranchTagTarget,
			ReleaseDirs: slices.Clone(windowsBranchTagDirs),
		})
	}
	// The arch images must carry the branch tag before the manifest can list
	// them as its children.
	if err := images.Publish(
		r.repoRoot, branch,
		images.NarrowVariants(variants, r.imageReleaseDirs),
		"", !r.planOptions.Local, r.digestResolver(),
		images.WithRunner(r.runner),
		images.WithRegistries(registry),
		images.WithArches(r.architectures...),
		images.WithLogsDir(r.logsDir),
		images.WithStepName("images-publish-branch"),
		images.WithRetag(reg, r.calicoVersion.String(), true),
	); err != nil {
		return fmt.Errorf("publish branch %s tag images: %w", branch, err)
	}
	return r.publishOperatorBranchTag(branch)
}

func (r *CalicoManager) publishOperatorBranchTag(branch string) error {
	if !r.includesOperator() {
		logrus.WithField("branch", branch).Info("Skip moving the operator branch tag: the operator is off")
		return nil
	}
	if registry.DefaultOperatorRegistry != r.operatorRegistry {
		logrus.WithFields(logrus.Fields{
			"registry": r.operatorRegistry,
			"branch":   branch,
		}).Info("Skip moving the operator branch tag outside the default registry")
		return nil
	}

	// The operator publishes to its own registries, so it takes a pass of its own.
	if err := operator.PublishBranchTag(
		r.operatorConfig(),
		operator.Variants(), branch,
		operator.WithRunner(r.runner),
		operator.WithArches(r.architectures...),
		operator.WithLogsDir(r.logsDir),
		operator.WithDryRun(r.planOptions.Local),
	); err != nil {
		return fmt.Errorf("publish branch %s tag operator image: %w", branch, err)
	}
	return nil
}

func (r *CalicoManager) operatorConfig() operator.Operator {
	return operator.Operator{
		RepoRoot:   r.repoRoot,
		Version:    r.operatorVersion,
		Image:      r.operatorImage,
		Registries: []string{r.operatorRegistry},
	}
}

func (r *CalicoManager) publishHelmCharts() error {
	return charts.Publish(
		r.chart(), r.helmRegistries, r.recordsDir, !r.planOptions.Local,
		charts.WithRunner(r.runner),
		charts.WithLogsDir(r.logsDir),
		charts.WithResolver(r.digestResolver()),
	)
}

func (r *CalicoManager) notes(ver func() (version.Version, error)) outputs.Notes {
	return outputs.Notes{
		RepoRoot: r.repoRoot,
		Owner:    r.repo.Owner,
		Client:   func() *gogithub.Client { return github.Client(r.runner) },
		Version:  ver,
	}
}

// PrepareRelease writes the notes for the version the release branch releases
// next, and opens the PR that adds them to it.
func (r *CalicoManager) PrepareRelease() error {
	if err := r.validateGitHub(); err != nil {
		return err
	}
	at, err := r.checkout()
	if err != nil {
		return err
	}
	// With branch validation off, the checkout may belong to no release branch.
	base := cmp.Or(at.ReleaseBranch, branch.ReleaseBranch(r.releaseBranchPrefix, r.calicoVersion))
	d := r.branchDriver(notesPRLabels)
	ver := func() (version.Version, error) { return r.calicoVersion, nil }
	nodes, err := r.notes(ver).PrepNodes(d, outputs.NotesPR{
		Base:  base,
		Ready: func() error { return errors.Join(r.checkBranch(r.onReleaseBranch), r.releasesNext(base)) },
	})
	if err != nil {
		return err
	}
	return d.Run(nodes...)
}

// releasesNext fails unless name's files name the version being released.
func (r *CalicoManager) releasesNext(name string) error {
	at, err := versionAt(command.Git(r.runner).In(r.repoRoot), name)
	if err != nil {
		return err
	}
	if at.String() != r.calicoVersion.String() {
		return fmt.Errorf("%s releases %s next, not %s", name, at, r.calicoVersion)
	}
	return nil
}

func versionAt(g command.GitRunner, ref string) (version.Version, error) {
	ver, _, err := charts.VersionsAt(g, ref)
	return ver, err
}

func (r *CalicoManager) checkout() (branch.Checkout, error) {
	return branch.ReadCheckout(command.Git(r.runner).In(r.repoRoot), r.releaseBranchPrefix, r.calicoVersion)
}

func (r *CalicoManager) git(args ...string) (string, error) {
	return command.Git(r.runner).In(r.repoRoot).Run(args...)
}

func (r *CalicoManager) validateGitHub() error {
	var errs error
	if r.repo.Remote == "" {
		errs = errors.Join(errs, fmt.Errorf("no git remote specified"))
	}
	if err := r.repo.Validate(); err != nil {
		errs = errors.Join(errs, err)
	}
	if errs != nil {
		return errs
	}
	logrus.WithFields(logrus.Fields{
		"remote": r.repo.Remote,
		"repo":   r.repo,
	}).Info("Using GitHub configuration")
	return nil
}

// CutBranch cuts the release branch off main and proposes main's next version.
func (r *CalicoManager) CutBranch() error {
	if err := r.validateGitHub(); err != nil {
		return err
	}
	d := r.branchDriver(bumpPRLabels)
	nodes, err := d.MainNodes(branch.MainOptions{
		BranchPrefix: r.releaseBranchPrefix,
		DevTagSuffix: r.devTagIdentifier,
		Version:      r.treeVersion,
		SetVersion:   r.setVersion,
	})
	if err != nil {
		return err
	}
	return d.Run(nodes...)
}

var (
	bumpPRLabels = slices.Concat(github.InternalPRLabels, github.MergePRLabels, []string{github.SkipMergeBotLabel})

	// Merging the notes PR on approval would delete the branch before it is
	// released from.
	notesPRLabels = slices.Concat(github.InternalPRLabels, []string{github.SkipMergeBotLabel})
)

// branchDriver runs steps whose PRs get labels.
func (r *CalicoManager) branchDriver(labels []string) *branch.Driver {
	return &branch.Driver{
		RepoRoot:       r.repoRoot,
		Runner:         r.runner,
		Remote:         r.repo.Remote,
		MainBranch:     cmp.Or(r.mainBranch, defaultBranch),
		Validate:       r.validate,
		ValidateBranch: r.validateBranch,
		Publish:        r.gitRef,
		PR: func(base, head string) branch.PullRequest {
			return github.PullRequest{Repo: r.repo, Base: base, Head: head, Labels: labels, RepoRoot: r.repoRoot, Runner: r.runner}
		},
		Plan: r.planOptions,
	}
}

// setVersion sets the version the tree releases next, returning the paths it
// changes.
func (r *CalicoManager) setVersion(ver string) ([]string, error) {
	if err := charts.SetVersion(r.repoRoot, ver, charts.WithRunner(r.runner)); err != nil {
		return nil, err
	}
	if err := manifests.Generate(r.repoRoot, manifests.WithRunner(r.runner)); err != nil {
		return nil, err
	}
	return []string{charts.DirName, manifests.DirName}, nil
}

// remoteOwner extracts the GitHub owner (org or user) from the configured git remote URL.
func (r *CalicoManager) remoteOwner() (string, error) {
	out, err := r.git("config", "--get", fmt.Sprintf("remote.%s.url", r.repo.Remote))
	if err != nil {
		return "", fmt.Errorf("failed to get remote %s url: %w", r.repo.Remote, err)
	}
	return ownerFromRemoteURL(strings.TrimSpace(out))
}

// ownerFromRemoteURL extracts the GitHub owner (org or user) from a git remote URL.
// Supports SSH (git@github.com:owner/repo.git),
// HTTPS (https://github.com/owner/repo.git), and variants without .git suffix.
func ownerFromRemoteURL(raw string) (string, error) {
	raw = strings.TrimSuffix(raw, ".git")

	// SSH: git@github.com:owner/repo
	if i := strings.Index(raw, ":"); i >= 0 && !strings.Contains(raw[:i], "/") {
		parts := strings.Split(raw[i+1:], "/")
		if len(parts) >= 2 {
			return parts[len(parts)-2], nil
		}
		return "", fmt.Errorf("unable to determine owner from remote URL %q", raw)
	}

	// HTTPS: https://github.com/owner/repo — require scheme prefix.
	if strings.Contains(raw, "://") {
		parts := strings.Split(raw, "/")
		if len(parts) >= 2 {
			return parts[len(parts)-2], nil
		}
	}

	return "", fmt.Errorf("unable to determine owner from remote URL %q", raw)
}
