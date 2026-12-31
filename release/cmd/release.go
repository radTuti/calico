// Copyright (c) 2024-2026 Tigera, Inc. All rights reserved.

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

package main

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/sirupsen/logrus"
	cli "github.com/urfave/cli/v3"

	"github.com/projectcalico/calico/release/internal/branch"
	"github.com/projectcalico/calico/release/internal/charts"
	"github.com/projectcalico/calico/release/internal/command"
	"github.com/projectcalico/calico/release/internal/github"
	"github.com/projectcalico/calico/release/internal/operator"
	"github.com/projectcalico/calico/release/internal/outputs"
	"github.com/projectcalico/calico/release/internal/pinnedversion"
	"github.com/projectcalico/calico/release/internal/registry"
	"github.com/projectcalico/calico/release/pkg/manager/calico"
)

const release = "release"

func releaseOutputDir(repoRootDir, version string) string {
	baseOutputDir := filepath.Join(append([]string{repoRootDir}, releaseOutputPath...)...)
	return filepath.Join(baseOutputDir, release, version)
}

// The release command suite is used to build and publish official releases.
func releaseCommand(cfg *Config) *cli.Command {
	return &cli.Command{
		Name:     release,
		Aliases:  []string{"rel"},
		Usage:    "Build and publish official releases.",
		Commands: releaseSubCommands(cfg),
	}
}

var releaseSubCommands = func(cfg *Config) []*cli.Command {
	return []*cli.Command{
		releasePrepCommand(cfg),
		releaseNotesCommand(cfg),

		// Build a release.
		{
			Name:  "build",
			Usage: "Build an official release",
			Flags: releaseBuildFlags(),
			Action: func(_ context.Context, c *cli.Command) error {
				configureLogging("release-build.log")

				// Determine the versions to use for the release.
				o, err := releaseOperator(cfg, c)
				if err != nil {
					return fmt.Errorf("operator: %w", err)
				}

				// The operator carries the versions of the images it deploys in its binary, so a
				// release rebuilds it rather than retagging the one a hashrelease published.
				r, err := calico.NewManager(buildOptions(cfg, c, releaseRun(cfg, *o))...)
				if err != nil {
					return fmt.Errorf("calico manager: %w", err)
				}
				return r.Build()
			},
		},

		// Publish a release.
		{
			Name:  "publish",
			Usage: "Publish a pre-built release",
			Flags: releasePublishFlags(),
			Action: func(_ context.Context, c *cli.Command) error {
				configureLogging("release-publish.log")

				o, err := releaseOperator(cfg, c)
				if err != nil {
					return fmt.Errorf("operator: %w", err)
				}
				pin, err := pinForRelease(cfg, c)
				if err != nil {
					return err
				}
				opts := append(publishOptions(cfg, c, releaseRun(cfg, *o)), calico.WithComponents(pin.Released()))
				r, err := calico.NewManager(opts...)
				if err != nil {
					return fmt.Errorf("calico manager: %w", err)
				}
				return r.PublishRelease()
			},
		},

		// Post-release validation.
		releaseValidationSubCommand(cfg),
	}
}

func releasePrepCommand(cfg *Config) *cli.Command {
	return &cli.Command{
		Name:  "prep",
		Usage: "Prepare for a release",
		Flags: append(slices.Clone(productFlags), branchCheckFlag, validationFlag, localFlag, planFlag, skipFlag(calico.PrepSteps())),
		Action: func(_ context.Context, c *cli.Command) error {
			configureLogging("release-prep.log")

			ver, _, err := charts.Versions(cfg.RepoRootDir)
			if err != nil {
				return err
			}
			r, err := calico.NewManager(append(managerOptions(cfg, c), calico.WithVersion(ver.String()))...)
			if err != nil {
				return fmt.Errorf("calico manager: %w", err)
			}
			return r.PrepareRelease()
		},
	}
}

func releaseNotesCommand(cfg *Config) *cli.Command {
	return &cli.Command{
		Name:  "generate-release-notes",
		Usage: "Write the next release's notes to the working tree",
		Flags: []cli.Flag{orgFlag},
		Action: func(_ context.Context, c *cli.Command) error {
			configureLogging("release-notes.log")

			ver, _, err := charts.Versions(cfg.RepoRootDir)
			if err != nil {
				return err
			}
			path, err := outputs.ReleaseNotes(github.Client(commandRunner), c.String(orgFlag.Name), cfg.RepoRootDir, "", ver)
			if err != nil {
				return fmt.Errorf("generate release notes: %w", err)
			}
			logrus.WithField("file", path).Info("Generated release notes")
			return nil
		},
	}
}

func releaseRun(cfg *Config, o operator.Operator) actionRun {
	return actionRun{
		Version:   o.ProductVersion,
		Operator:  o,
		OutputDir: releaseOutputDir(cfg.RepoRootDir, o.ProductVersion),
		RecordsID: o.ProductVersion,
	}
}

// releaseBuildFlags returns the flags for release build command.
func releaseBuildFlags() []cli.Flag {
	f := append(slices.Clone(productFlags), buildStepFlags(false)...)
	f = append(f,
		registryFlag,
		archFlag,
		imageReleaseDirsFlag)
	f = append(f, operatorBuildCommandFlags...)
	f = append(f,
		branchCheckFlag,
		validationFlag,
		localFlag,
		planFlag,
		skipFlag(calico.BuildSteps()))
	return f
}

func operatorBuild(c *cli.Command, o operator.Operator, variants []operator.Variant, hashrelease bool, logsDir string) func() error {
	if !c.Bool(operatorFlagName) {
		return nil
	}
	return func() error {
		return operator.Build(o, variants, hashrelease, operatorBuildOptions(c, logsDir)...)
	}
}

func operatorVerifyBuild(c *cli.Command, o operator.Operator, variants []operator.Variant, logsDir string) func() error {
	if !c.Bool(operatorFlagName) {
		return nil
	}
	return func() error {
		return operator.Built(o, variants, operatorBuildOptions(c, logsDir)...)
	}
}

func operatorVerifyPublish(c *cli.Command, o operator.Operator, variants []operator.Variant, recordsDir string) func() error {
	if !c.Bool(operatorFlagName) {
		return nil
	}
	return func() error {
		return operator.Published(o, variants, recordsDir,
			operator.WithArches(c.StringSlice(archFlag.Name)...),
			operator.WithResolver(registryDigestResolver))
	}
}

func operatorCanPublish(c *cli.Command, o operator.Operator) func() error {
	if !c.Bool(operatorFlagName) || !c.Bool(validationFlag.Name) {
		return nil
	}
	return func() error { return operator.CanPublish(o) }
}

func operatorPublish(c *cli.Command, o operator.Operator, variants []operator.Variant, hashrelease bool, recordsDir, logsDir string) func() error {
	if !c.Bool(operatorFlagName) {
		return nil
	}
	return func() error {
		return operator.Publish(o, variants, recordsDir, hashrelease, operatorPublishOptions(c, logsDir)...)
	}
}

// releasePublishFlags returns the flags for release publish command.
func releasePublishFlags() []cli.Flag {
	f := append(slices.Clone(productFlags), publishStepFlags(false)...)
	f = append(f, operatorPublishCommandFlags...)
	f = append(
		f,
		registryFlag,
		imageReleaseDirsFlag,
		helmRegistryFlag,
		awsProfileFlag,
		s3BucketFlag,
		branchCheckFlag,
		validationFlag,
		localFlag,
		planFlag,
		skipFlag(calico.PublishSteps()),
	)
	return f
}

func releaseValidationSubCommand(cfg *Config) *cli.Command {
	return &cli.Command{
		Name:  "validate",
		Usage: "Post-release validation",
		Flags: releaseValidationFlags,
		Action: func(ctx context.Context, c *cli.Command) error {
			ver, _, err := charts.Versions(cfg.RepoRootDir)
			if err != nil {
				return err
			}
			// Once a release is out, its branch moves on to a version that is not.
			if err := branch.RequireTagAtHEAD(command.Git(commandRunner).In(cfg.RepoRootDir), ver.String()); err != nil {
				return fmt.Errorf("check out the release's tag first: %w", err)
			}
			return releaseValidationAction(cfg)(ctx, c)
		},
	}
}

var releaseValidationFlags = []cli.Flag{
	orgFlag,
	repoFlag,
	repoRemoteFlag,
	releaseBranchPrefixFlag,
	registryFlag,
	operatorRegistryFlag,
	helmRegistryFlag,
}

var releaseValidationAction = func(cfg *Config) func(ctx context.Context, c *cli.Command) error {
	return func(_ context.Context, c *cli.Command) error {
		configureLogging("postrelease-validation.log")

		ver, operatorVer, err := charts.Versions(cfg.RepoRootDir)
		if err != nil {
			return err
		}
		imgs, err := cfg.ReleaseImages()
		if err != nil {
			return err
		}
		regs := c.StringSlice(registryFlag.Name)
		if len(regs) == 0 {
			regs = registry.DefaultCalicoRegistries
		}
		helmRegs := c.StringSlice(helmRegistryFlag.Name)
		if len(helmRegs) == 0 {
			helmRegs = registry.DefaultHelmRegistries
		}
		return runPostreleaseChecks(cfg, postreleaseChecks{
			Action:           release,
			ReleaseVersion:   ver.String(),
			OperatorVersion:  operatorVer.String(),
			FlannelVersion:   pinnedversion.FlannelComponent.Version,
			Org:              c.String(orgFlag.Name),
			Repo:             c.String(repoFlag.Name),
			Remote:           c.String(repoRemoteFlag.Name),
			Images:           imgs,
			Registries:       regs,
			OperatorRegistry: operatorRegistries(c)[0],
			HelmRegistries:   helmRegs,
			ChartIndexURL:    charts.DefaultRepoURL,
		})
	}
}
