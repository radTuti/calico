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

package version

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/Masterminds/semver/v3"

	"github.com/projectcalico/calico/release/internal/defaults"
)

var (
	releasePattern         = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
	operatorReleasePattern = regexp.MustCompile(`^v\d+\.\d+\.\d+$`)
)

// Version is a parsed semver version. Build one with New; the zero value is
// only good for String, which returns "".
type Version struct {
	sv *semver.Version
}

// New parses version, with or without a leading "v".
func New(version string) (Version, error) {
	sv, err := semver.NewVersion(strings.TrimPrefix(version, "v"))
	if err != nil {
		return Version{}, fmt.Errorf("parse version %q: %w", version, err)
	}
	return Version{sv: sv}, nil
}

func fromSemver(sv semver.Version) Version {
	return Version{sv: &sv}
}

// String returns the version with a leading "v", whether or not New got one.
func (v Version) String() string {
	if v.sv == nil {
		return ""
	}
	return "v" + v.sv.String()
}

// Milestone returns the GitHub milestone name which corresponds with this version.
func (v Version) Milestone(prefix string) string {
	if prefix == "" {
		prefix = defaults.ProductName
	}
	return fmt.Sprintf("%s v%d.%d.%d", prefix, v.sv.Major(), v.sv.Minor(), v.sv.Patch())
}

// Stream returns the "release stream" of the version.
// Typically it is the major and minor version without the patch version.
// For example, for version "v3.15.0", the stream is "v3.15".
//
// Early preview versions are handled differently.
// For example, for version "v3.15.0-1.0", the stream is "v3.15-1".
// For version "v3.15.0-2.0", the stream is "v3.15" (same as v3.15.1+).
func (v Version) Stream() string {
	ver := v.Semver()
	ep, epVer := IsEarlyPreviewVersion(ver)
	stream := fmt.Sprintf("v%d.%d", ver.Major(), ver.Minor())
	if ep && epVer == 1 {
		return fmt.Sprintf("%s-1", stream)
	}
	return stream
}

// PrimaryStream returns the stream without any EP suffix.
func (v Version) PrimaryStream() string {
	return strings.Split(v.Stream(), "-")[0]
}

func (v Version) Semver() *semver.Version {
	return v.sv
}

// NextBranchVersion returns version of the next branch.
// If the version is a EP1 version, then return EP2.
// Otherwise, increment the minor version.
func (v Version) NextBranchVersion() Version {
	ver := v.Semver()
	ep, epVer := IsEarlyPreviewVersion(ver)
	if ep {
		if epVer == 1 {
			return fromSemver(*semver.New(ver.Major(), ver.Minor(), 0, "2.0", ""))
		}
		return fromSemver(*semver.New(ver.Major(), ver.Minor()+1, 0, "1.0", ""))
	}
	return fromSemver(ver.IncMinor())
}

var epIsEarlyPreview = func(v *semver.Version) (bool, int) { return false, -1 }

// IsRelease reports whether a release may carry v, as opposed to a dev build.
func (v Version) IsRelease() bool {
	return releasePattern.MatchString(v.String())
}

// IsOperatorRelease reports whether a release may ship the operator at v.
func IsOperatorRelease(v string) bool {
	return operatorReleasePattern.MatchString(v)
}

// IsEarlyPreviewVersion reports whether v is an early-preview version and, if
// so, its EP line. GA and non-EP versions return (false, -1).
func IsEarlyPreviewVersion(v *semver.Version) (bool, int) {
	return epIsEarlyPreview(v)
}

// NextReleaseVersion returns the next version for a release in the current branch.
// If the version is a EP1 version, it will increment the EP version.
// If the version is a EP2 version, it will increment to GA version.
// If the version is a GA version, it will increment the patch version.
//
// For example, for version "v3.15.0-1.0", the next release version is "v3.15.0-1.1".
// For version "v3.15.0-2.0", the next release version is "v3.15.1".
// For version "v3.15.0", the next release version is "v3.15.1".
// For version "v3.15.0-1.0-1-g1a2b3c4d5e67", the next release version is "v3.15.0-1.1".
func (v Version) NextReleaseVersion() (Version, error) {
	ver := v.Semver()
	ep, epVer := IsEarlyPreviewVersion(ver)
	if ep {
		if epVer == 1 {
			// EP 1 = increment EP version i.e vX.Y.Z-1.0 to vX.Y.Z-1.1
			parts := strings.Split(ver.Prerelease(), ".")
			minorEPver, err := strconv.Atoi(strings.Split(parts[1], "-")[0])
			if err != nil {
				return Version{}, fmt.Errorf("parse minor EP version of %s: %w", v, err)
			}
			return fromSemver(*semver.New(ver.Major(), ver.Minor(), 0, fmt.Sprintf("1.%d", minorEPver+1), "")), nil
		}
		// EP 2 - increment to GA version i.e vX.Y.Z-2.0 to vX.Y.1
		return fromSemver(*semver.New(ver.Major(), ver.Minor(), 1, "", "")), nil
	}
	// GA versions - increment patch version i.e vX.Y.Z to vX.Y.Z+1
	return fromSemver(ver.IncPatch()), nil
}

var digitsRe = regexp.MustCompile(`\d+`)

// DevTagVersion returns the version a dev tag stands for. The suffix's own
// numbers are not compared, since a cut may have to move past a used one.
func DevTagVersion(tag, devTagSuffix string) (Version, error) {
	suffix := digitsRe.ReplaceAllString(regexp.QuoteMeta(strings.TrimPrefix(devTagSuffix, "-")), `\d+`)
	re, err := regexp.Compile(`^(.+)-` + suffix + `$`)
	if err != nil {
		return Version{}, fmt.Errorf("dev tag suffix %q: %w", devTagSuffix, err)
	}
	m := re.FindStringSubmatch(tag)
	if m == nil {
		return Version{}, fmt.Errorf("%s is not a %s dev tag", tag, devTagSuffix)
	}
	return New(m[1])
}
