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
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"
	"go.yaml.in/yaml/v3"

	"github.com/projectcalico/calico/release/internal/distribution"
	"github.com/projectcalico/calico/release/internal/fsutil"
	"github.com/projectcalico/calico/release/internal/plan"
)

func TestDocument(t *testing.T) {
	newDoc := func(filled *[]string) (Document, *Metadata) {
		m := &Metadata{Version: "v3.30.0"}
		section := func(name string, fill func()) func() error {
			return func() error {
				*filled = append(*filled, name)
				fill()
				return nil
			}
		}
		return Document{
			Record: m,
			Release: func() error {
				*filled = append(*filled, "release")
				m.OperatorVersion = "v1.38.0"
				m.Source = Source{Repository: "projectcalico/calico", Commit: "abc"}
				return nil
			},
			Sections: map[string]func() error{
				"images": section("images", func() {
					m.AddComponents(map[string]Component{"node": {Version: "v3.30.0"}})
				}),
				"operator": section("operator", func() {
					m.AddComponents(map[string]Component{"operator": {Version: "v1.38.0"}})
				}),
				"charts": section("charts", func() { m.Charts = testCharts() }),
			},
			Complete: func() error {
				*filled = append(*filled, "complete")
				return nil
			},
		}, m
	}
	write := func(t *testing.T, steps, skip []string) ([]string, Metadata) {
		t.Helper()
		var filled []string
		d, _ := newDoc(&filled)
		var buf bytes.Buffer
		if err := d.Write(&buf, plan.StepOptions{Steps: steps, Skip: skip}); err != nil {
			t.Fatal(err)
		}
		var got Metadata
		if err := yaml.Unmarshal(buf.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		return filled, got
	}

	t.Run("the full file fills the release and every section", func(t *testing.T) {
		filled, got := write(t, nil, nil)
		if want := []string{"release", "charts", "images", "operator", "complete"}; !slices.Equal(filled, want) {
			t.Errorf("filled %v, want %v", filled, want)
		}
		if got.Source.Commit == "" || got.OperatorVersion == "" || got.Charts == nil || len(got.Components) != 2 {
			t.Errorf("full file = %+v, want the release fields and every section", got)
		}
	})

	t.Run("steps print only their sections and the version", func(t *testing.T) {
		filled, got := write(t, []string{"operator", "images", "operator"}, nil)
		if want := []string{"images", "operator"}; !slices.Equal(filled, want) {
			t.Errorf("filled %v, want %v", filled, want)
		}
		want := Metadata{Version: "v3.30.0", Components: map[string]Component{
			"node":     {Version: "v3.30.0"},
			"operator": {Version: "v1.38.0"},
		}}
		if diff := cmp.Diff(want, got); diff != "" {
			t.Errorf("sections (-want +got):\n%s", diff)
		}
	})

	t.Run("skip prints every other section", func(t *testing.T) {
		filled, _ := write(t, nil, []string{"images"})
		if want := []string{"charts", "operator"}; !slices.Equal(filled, want) {
			t.Errorf("filled %v, want %v", filled, want)
		}
	})

	t.Run("the sections in any order make up the full file", func(t *testing.T) {
		var filled []string
		d, m := newDoc(&filled)
		for _, s := range []string{"operator", "images", "charts"} {
			if err := d.Sections[s](); err != nil {
				t.Fatal(err)
			}
		}
		_, full := write(t, nil, nil)
		m.OperatorVersion, m.Source = full.OperatorVersion, full.Source
		attested, err := m.attested()
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(full, attested); diff != "" {
			t.Errorf("reverse order (-full +reverse):\n%s", diff)
		}
	})

	for desc, tc := range map[string]struct {
		steps, skip []string
		want        string
	}{
		"rejects an unknown step": {[]string{"nope"}, nil, "want any of [charts images operator]"},
		"rejects an unknown skip": {nil, []string{"nope"}, "no metadata for steps [nope]"},
	} {
		t.Run(desc, func(t *testing.T) {
			var filled []string
			d, _ := newDoc(&filled)
			var buf bytes.Buffer
			wantErrContains(t, d.Write(&buf, plan.StepOptions{Steps: tc.steps, Skip: tc.skip}), tc.want)
			if buf.Len() != 0 || len(filled) != 0 {
				t.Errorf("wrote %q and filled %v, want nothing", buf.String(), filled)
			}
		})
	}

	t.Run("WriteFile writes the full file into the dir", func(t *testing.T) {
		var filled []string
		d, _ := newDoc(&filled)
		dir := t.TempDir()
		if err := d.WriteFile(dir); err != nil {
			t.Fatal(err)
		}
		var want bytes.Buffer
		var refilled []string
		fresh, _ := newDoc(&refilled)
		if err := fresh.Write(&want, plan.StepOptions{}); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(dir, FileName))
		if err != nil {
			t.Fatal(err)
		}
		if diff := cmp.Diff(want.String(), string(got)); diff != "" {
			t.Errorf("file (-want +got):\n%s", diff)
		}
	})

	t.Run("WriteFile leaves no file when the document fails", func(t *testing.T) {
		var filled []string
		d, _ := newDoc(&filled)
		d.Sections["charts"] = func() error { return errors.New("boom") }
		dir := t.TempDir()
		wantErrContains(t, d.WriteFile(dir), "boom")
		if _, err := os.Stat(filepath.Join(dir, FileName)); !os.IsNotExist(err) {
			t.Errorf("stat = %v, want no file", err)
		}
	})

	t.Run("a failed check writes nothing", func(t *testing.T) {
		var filled []string
		d, _ := newDoc(&filled)
		d.Complete = func() error { return errors.New("boom") }
		var buf bytes.Buffer
		wantErrContains(t, d.Write(&buf, plan.StepOptions{}), "boom")
		if buf.Len() != 0 {
			t.Errorf("wrote %q, want nothing", buf.String())
		}
	})

	t.Run("Upload retries from a fresh document", func(t *testing.T) {
		src := t.TempDir()
		if err := os.WriteFile(filepath.Join(src, "calicoctl"), []byte("bin"), 0o644); err != nil {
			t.Fatal(err)
		}
		attempts := 0
		build := func() Document {
			var filled []string
			d, m := newDoc(&filled)
			d.Sections["binaries"] = func() error { return m.AddArtifacts(src, "https://example.com", fsutil.DirFiles) }
			op := d.Sections["operator"]
			d.Sections["operator"] = func() error {
				if attempts++; attempts == 1 {
					return errors.New("transient")
				}
				return op()
			}
			return d
		}
		dir := t.TempDir()
		u := Upload(build, dir)
		if u.Handler.Name() != Step {
			t.Errorf("name = %q, want %q", u.Handler.Name(), Step)
		}
		action := u.Handler.(distribution.Preparer).Action
		wantErrContains(t, action(), "transient")
		if err := action(); err != nil {
			t.Fatal(err)
		}
		bs, err := os.ReadFile(filepath.Join(dir, FileName))
		if err != nil {
			t.Fatal(err)
		}
		var got Metadata
		if err := yaml.Unmarshal(bs, &got); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, a := range got.Artifacts {
			names = append(names, a.Name)
		}
		if diff := cmp.Diff([]string{"calicoctl"}, names); diff != "" {
			t.Errorf("artifacts (-want +got):\n%s", diff)
		}
	})

	t.Run("Upload requires the steps the caller names", func(t *testing.T) {
		var filled []string
		u := Upload(func() Document { d, _ := newDoc(&filled); return d }, t.TempDir(), "images", "charts")
		if diff := cmp.Diff([]string{"images", "charts"}, u.Requires); diff != "" {
			t.Errorf("requires (-want +got):\n%s", diff)
		}
	})

	t.Run("Upload is done once the file is written", func(t *testing.T) {
		var filled []string
		dir := t.TempDir()
		u := Upload(func() Document { d, _ := newDoc(&filled); return d }, dir)
		if err := u.Done(); err == nil {
			t.Fatal("done before the file was written")
		}
		if err := u.Handler.(distribution.Preparer).Action(); err != nil {
			t.Fatalf("action: %v", err)
		}
		if err := u.Done(); err != nil {
			t.Errorf("not done after the file was written: %v", err)
		}
	})

	t.Run("WriteFile needs a dir", func(t *testing.T) {
		var filled []string
		d, _ := newDoc(&filled)
		wantErrContains(t, d.WriteFile(""), "no directory")
	})
}
