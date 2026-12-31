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

package metadata

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	approvals "github.com/approvals/go-approval-tests"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"go.yaml.in/yaml/v3"

	"github.com/projectcalico/calico/release/internal/fsutil"
	"github.com/projectcalico/calico/release/internal/outputs"
	"github.com/projectcalico/calico/release/internal/registry"
)

type record struct {
	body      []byte
	attestErr error
}

func (r *record) attest() ([]byte, error) {
	return r.body, r.attestErr
}

func (r *record) sections() ([]byte, error) {
	return r.body, r.attestErr
}

func TestWriteRecord(t *testing.T) {
	for name, marshal := range map[string]func(Record) ([]byte, error){
		"full":     Record.attest,
		"sections": Record.sections,
	} {
		write := func(r Record, w io.Writer) error { return writeRecord(r, w, marshal) }
		t.Run(name, func(t *testing.T) {
			t.Run("writes the bytes the record produced", func(t *testing.T) {
				var buf bytes.Buffer
				if err := write(&record{body: []byte("version: v3.30.0\n")}, &buf); err != nil {
					t.Fatal(err)
				}
				if got := buf.String(); got != "version: v3.30.0\n" {
					t.Errorf("metadata = %q, want %q", got, "version: v3.30.0\n")
				}
			})

			t.Run("writes nothing when the record fails", func(t *testing.T) {
				var buf bytes.Buffer
				wantErrContains(t, write(&record{body: []byte("x"), attestErr: errors.New("no version specified")}, &buf), "no version specified")
				if buf.Len() != 0 {
					t.Errorf("wrote %q, want nothing", buf.String())
				}
			})

			t.Run("needs a record", func(t *testing.T) {
				if err := write(nil, io.Discard); err == nil {
					t.Error("wrote metadata with no record")
				}
			})
		})
	}
}

func TestMetadataAttest(t *testing.T) {
	valid := func() Metadata {
		return Metadata{
			Version:         "v3.30.0",
			OperatorVersion: "v1.38.0",
			ChartVersion:    "v3.30.0",
			Source:          Source{Repository: "https://github.com/projectcalico/calico", Commit: "abc123", Branch: "release-v3.30", Tag: "v3.30.0"},
			Components: map[string]Component{
				"operator": {Version: "v1.38.0", Image: "quay.io/tigera/operator:v1.38.0", Digest: "sha256:aaa"},
				"node":     {Version: "v3.30.0", Image: "quay.io/calico/node:v3.30.0"},
			},
		}
	}
	sorted := cmpopts.SortSlices(func(a, b string) bool { return a < b })

	t.Run("renders images from components", func(t *testing.T) {
		m := valid()
		m.Images = []string{"stale/image:v0"}
		bs, err := m.attest()
		if err != nil {
			t.Fatal(err)
		}
		var got Metadata
		if err := yaml.Unmarshal(bs, &got); err != nil {
			t.Fatal(err)
		}
		var want []string
		for _, c := range got.Components {
			want = append(want, c.Image)
		}
		if diff := cmp.Diff(want, got.Images, sorted); diff != "" {
			t.Errorf("images (-want +got):\n%s", diff)
		}
		if diff := cmp.Diff(valid().Components, got.Components); diff != "" {
			t.Errorf("components (-want +got):\n%s", diff)
		}
	})

	t.Run("allows a component without a digest", func(t *testing.T) {
		if _, err := valid().attest(); err != nil {
			t.Error(err)
		}
	})

	t.Run("lists no image for a version-only component", func(t *testing.T) {
		m := valid()
		m.Components["calicoctl"] = Component{Version: "v3.30.0"}
		m, err := m.attested()
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"quay.io/tigera/operator:v1.38.0", "quay.io/calico/node:v3.30.0"}
		if diff := cmp.Diff(want, m.Images, sorted); diff != "" {
			t.Errorf("images (-want +got):\n%s", diff)
		}
	})

	t.Run("rejects an incomplete component", func(t *testing.T) {
		for desc, c := range map[string]Component{
			"no version":       {Image: "quay.io/calico/node:v3.30.0"},
			"digest, no image": {Version: "v3.30.0", Digest: "sha256:aaa"},
			"no image name":    {Version: "v3.30.0", Image: "quay.io/:v3.30.0"},
			"no tag":           {Version: "v3.30.0", Image: "quay.io/calico/node:"},
		} {
			t.Run(desc, func(t *testing.T) {
				m := valid()
				m.Components["node"] = c
				_, err := m.attest()
				wantErrContains(t, err, "component node")
			})
		}
	})

	t.Run("leaves out the tag of an untagged build", func(t *testing.T) {
		m := valid()
		m.Source.Tag = ""
		bs, err := m.attest()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(bs), "tag:") {
			t.Errorf("document holds a tag:\n%s", bs)
		}
	})

	t.Run("rejects a source without a repository or commit", func(t *testing.T) {
		for desc, src := range map[string]Source{
			"no repository": {Commit: "abc123"},
			"no commit":     {Repository: "https://github.com/projectcalico/calico"},
		} {
			t.Run(desc, func(t *testing.T) {
				m := valid()
				m.Source = src
				_, err := m.attest()
				wantErrContains(t, err, "source")
			})
		}
	})

	t.Run("marks superseded keys", func(t *testing.T) {
		bs, err := valid().attest()
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"# Deprecated, use components.operator.version instead.\noperatorVersion:",
			"# Deprecated, use components instead.\nimages:",
			"# Deprecated, use charts.version instead.\nhelmChartVersion:",
		} {
			if !strings.Contains(string(bs), want) {
				t.Errorf("document lacks %q:\n%s", want, bs)
			}
		}
	})

	t.Run("leaves out charts when none were released", func(t *testing.T) {
		bs, err := valid().attest()
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(bs), "charts:") {
			t.Errorf("document holds charts:\n%s", bs)
		}
	})

	t.Run("renders charts", func(t *testing.T) {
		m := valid()
		m.Charts = &Charts{Version: "v3.30.0", Index: "https://example.com/charts", Entries: map[string]Chart{
			"crds": {Image: "quay.io/calico/charts/crds:v3.30.0", Digest: "sha256:aaa", URL: "https://example.com/crds-v3.30.0.tgz"},
		}}
		bs, err := m.attest()
		if err != nil {
			t.Fatal(err)
		}
		var got Metadata
		if err := yaml.Unmarshal(bs, &got); err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(m.Charts, got.Charts); diff != "" {
			t.Errorf("charts (-want +got):\n%s", diff)
		}
	})

	t.Run("rejects incomplete charts", func(t *testing.T) {
		chart := Chart{Image: "quay.io/calico/charts/crds:v3.30.0", URL: "https://example.com/crds-v3.30.0.tgz"}
		for desc, c := range map[string]Charts{
			"no version":   {Entries: map[string]Chart{"crds": chart}},
			"no entries":   {Version: "v3.30.0"},
			"no tag":       {Version: "v3.30.0", Entries: map[string]Chart{"crds": {Image: "quay.io/calico/charts/crds", URL: chart.URL}}},
			"relative url": {Version: "v3.30.0", Entries: map[string]Chart{"crds": {Image: chart.Image, URL: "crds-v3.30.0.tgz"}}},
		} {
			t.Run(desc, func(t *testing.T) {
				m := valid()
				m.Charts = &c
				_, err := m.attest()
				wantErrContains(t, err, "charts")
			})
		}
	})

	t.Run("rejects an incomplete artifact", func(t *testing.T) {
		for desc, a := range map[string]Artifact{
			"no hash":      {Name: "release.tgz", URL: "https://example.com/release.tgz"},
			"relative url": {Name: "release.tgz", SHA256: "abc", URL: "release.tgz"},
		} {
			t.Run(desc, func(t *testing.T) {
				m := valid()
				m.Artifacts = []Artifact{a}
				_, err := m.attest()
				wantErrContains(t, err, "artifact release.tgz")
			})
		}
	})

	t.Run("rejects a document with no components", func(t *testing.T) {
		m := valid()
		m.Components = nil
		_, err := m.attest()
		wantErrContains(t, err, "no components")
	})

	t.Run("renders the full file", func(t *testing.T) {
		m := valid()
		m.Charts = testCharts()
		m.Artifacts = []Artifact{{Name: "release.tgz", Size: 5, SHA256: "abc", URL: "https://example.com/release.tgz"}}
		bs, err := m.attest()
		if err != nil {
			t.Fatal(err)
		}
		approvals.VerifyString(t, string(bs))
	})
}

func TestMetadataSections(t *testing.T) {
	t.Run("writes only the sections that are set", func(t *testing.T) {
		m := Metadata{
			Version:    "v3.30.0",
			Charts:     testCharts(),
			Components: map[string]Component{"node": {Version: "v3.30.0", Image: "quay.io/calico/node:v3.30.0", Digest: "sha256:aaa"}},
		}
		bs, err := m.sections()
		if err != nil {
			t.Fatal(err)
		}
		approvals.VerifyString(t, string(bs))
	})

	t.Run("writes only the version for a record with no sections", func(t *testing.T) {
		bs, err := Metadata{Version: "v3.30.0"}.sections()
		if err != nil {
			t.Fatal(err)
		}
		if got, want := strings.TrimSpace(string(bs)), "version: v3.30.0"; got != want {
			t.Errorf("sections = %q, want %q", got, want)
		}
	})

	for desc, tc := range map[string]struct {
		m    Metadata
		want string
	}{
		"rejects a record with no version": {Metadata{}, "no version"},
		"rejects an incomplete component":  {Metadata{Version: "v3.30.0", Components: map[string]Component{"node": {Image: "quay.io/calico/node:v3.30.0"}}}, "component node"},
		"rejects incomplete charts":        {Metadata{Version: "v3.30.0", Charts: &Charts{Version: "v3.30.0"}}, "charts"},
		"rejects an incomplete artifact":   {Metadata{Version: "v3.30.0", Artifacts: []Artifact{{Name: "release.tgz", URL: "https://example.com/release.tgz"}}}, "artifact release.tgz"},
	} {
		t.Run(desc, func(t *testing.T) {
			_, err := tc.m.sections()
			wantErrContains(t, err, tc.want)
		})
	}
}

func testCharts() *Charts {
	return &Charts{Version: "v3.30.0", Index: "https://example.com/charts", Entries: map[string]Chart{
		"crds": {Image: "quay.io/calico/charts/crds:v3.30.0", Digest: "sha256:aaa", URL: "https://example.com/crds-v3.30.0.tgz"},
	}}
}

func TestArtifacts(t *testing.T) {
	newDir := func(t *testing.T) string {
		dir := t.TempDir()
		for name, body := range map[string]string{
			"release.tgz":        "hello",
			"notes.md":           "notes",
			FileName:             "version: v3.30.0",
			outputs.SumsFileName: "sums",
			"charts/a.tgz":       "chart",
		} {
			path := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	names := func(artifacts []Artifact) []string {
		var out []string
		for _, a := range artifacts {
			out = append(out, a.Name)
		}
		return out
	}

	t.Run("adds the top-level files at the base URL, without the metadata and sums", func(t *testing.T) {
		var m Metadata
		if err := m.AddArtifacts(newDir(t), "https://example.com/v3.30.0", fsutil.DirFiles); err != nil {
			t.Fatal(err)
		}
		want := []Artifact{
			{Name: "notes.md", Size: 5, SHA256: "ab5aa97074c454a0632057e704220d9a6678fbf773a0a5806fc09b8173b07309", URL: "https://example.com/v3.30.0/notes.md"},
			{Name: "release.tgz", Size: 5, SHA256: "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824", URL: "https://example.com/v3.30.0/release.tgz"},
		}
		if diff := cmp.Diff(want, m.Artifacts); diff != "" {
			t.Errorf("artifacts (-want +got):\n%s", diff)
		}
	})

	t.Run("adds in any order to the same sorted list", func(t *testing.T) {
		dir := newDir(t)
		var m Metadata
		for _, name := range []string{"release.tgz", "notes.md"} {
			if err := m.AddArtifacts(dir, "https://example.com", fsutil.DirFiles, fsutil.Include(name)); err != nil {
				t.Fatal(err)
			}
		}
		if diff := cmp.Diff([]string{"notes.md", "release.tgz"}, names(m.Artifacts)); diff != "" {
			t.Errorf("names (-want +got):\n%s", diff)
		}
	})

	t.Run("fails on a missing dir", func(t *testing.T) {
		var m Metadata
		wantErrContains(t, m.AddArtifacts(filepath.Join(t.TempDir(), "missing"), "https://example.com", fsutil.DirFiles), "list artifacts")
	})

	t.Run("check passes when every download is added", func(t *testing.T) {
		dir := newDir(t)
		var m Metadata
		if err := m.AddArtifacts(dir, "https://example.com", fsutil.DirFiles); err != nil {
			t.Fatal(err)
		}
		if err := m.CheckArtifacts(dir, fsutil.DirFiles); err != nil {
			t.Error(err)
		}
	})

	t.Run("check names a download no step added", func(t *testing.T) {
		dir := newDir(t)
		var m Metadata
		if err := m.AddArtifacts(dir, "https://example.com", fsutil.DirFiles, fsutil.Include("release.tgz")); err != nil {
			t.Fatal(err)
		}
		wantErrContains(t, m.CheckArtifacts(dir, fsutil.DirFiles), "no step describes downloads [notes.md]")
	})
}

func TestDescribeComponents(t *testing.T) {
	node := registry.Component{Registry: "quay.io/calico", Image: "node", Version: "v3.30.0"}
	released := map[string]registry.Component{"node": node}
	recorded := registry.NewDigestSource(registry.DigestsByRepo([]string{
		"quay.io/calico/node:v3.30.0@sha256:rec",
	}))
	none := registry.NewDigestSource()

	t.Run("prefers a record to a resolve", func(t *testing.T) {
		got, err := DescribeComponents(recorded, released, Digests{Resolve: resolveTo("", false, fmt.Errorf("must not resolve"))})
		if err != nil {
			t.Fatal(err)
		}
		want := Component{Version: "v3.30.0", Image: "quay.io/calico/node:v3.30.0", Digest: "sha256:rec"}
		if diff := cmp.Diff(want, got["node"]); diff != "" {
			t.Errorf("node (-want +got):\n%s", diff)
		}
	})

	t.Run("resolves what no record holds", func(t *testing.T) {
		got, err := DescribeComponents(none, released, Digests{Resolve: resolveTo("sha256:res", true, nil)})
		if err != nil {
			t.Fatal(err)
		}
		if got["node"].Digest != "sha256:res" {
			t.Errorf("node digest = %q, want sha256:res", got["node"].Digest)
		}
	})

	t.Run("leaves out the digest of an unpublished image", func(t *testing.T) {
		got, err := DescribeComponents(none, released, Digests{Resolve: resolveTo("sha256:stale", false, nil)})
		if err != nil {
			t.Fatal(err)
		}
		want := Component{Version: "v3.30.0", Image: "quay.io/calico/node:v3.30.0"}
		if diff := cmp.Diff(want, got["node"]); diff != "" {
			t.Errorf("node (-want +got):\n%s", diff)
		}
	})

	t.Run("fails on an unpublished image when digests are required", func(t *testing.T) {
		_, err := DescribeComponents(none, released, Digests{Resolve: resolveTo("", false, nil), Require: true})
		wantErrContains(t, err, "quay.io/calico/node:v3.30.0 is not published")
	})

	t.Run("fails on a resolve error", func(t *testing.T) {
		_, err := DescribeComponents(none, released, Digests{Resolve: resolveTo("", false, fmt.Errorf("unauthorized"))})
		wantErrContains(t, err, "quay.io/calico/node:v3.30.0")
		wantErrContains(t, err, "unauthorized")
	})

	t.Run("fails with no resolver for what no record holds", func(t *testing.T) {
		_, err := DescribeComponents(none, released, Digests{})
		wantErrContains(t, err, "no resolver")
	})

	t.Run("records a component with no image by version alone", func(t *testing.T) {
		got, err := DescribeComponents(none, map[string]registry.Component{
			"calico": {Version: "v3.30.0"},
		}, Digests{Resolve: resolveTo("", false, fmt.Errorf("must not resolve"))})
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(Component{Version: "v3.30.0"}, got["calico"]); diff != "" {
			t.Errorf("calico (-want +got):\n%s", diff)
		}
	})
}

func resolveTo(digest string, exists bool, err error) registry.DigestResolver {
	return func(string) (string, bool, error) { return digest, exists, err }
}

func wantErrContains(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("err = %v, want it to contain %q", err, want)
	}
}
