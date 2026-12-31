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
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/sirupsen/logrus"

	"github.com/projectcalico/calico/release/internal/distribution"
	"github.com/projectcalico/calico/release/internal/fsutil"
	"github.com/projectcalico/calico/release/internal/plan"
)

// Document is metadata.yaml split into the sections the steps own. Each
// section fills only its own keys of Record, so a step prints the same alone
// as in the full file.
type Document struct {
	Record Record

	// Release fills the fields no step owns. Only the full file runs it.
	Release func() error

	Sections map[string]func() error

	// Complete checks the full file once every section is in. Nil skips it.
	Complete func() error
}

// Write writes the full file, or only the chosen steps' sections, or every
// section but the skipped ones.
func (d Document) Write(w io.Writer, o plan.StepOptions) error {
	steps, skip := o.Steps, o.Skip
	names := slices.Sorted(maps.Keys(d.Sections))
	var unknown []string
	for _, s := range slices.Concat(steps, skip) {
		if _, ok := d.Sections[s]; !ok {
			unknown = append(unknown, s)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("no metadata for steps %v, want any of %v", unknown, names)
	}
	if len(steps) == 0 && len(skip) == 0 {
		if err := d.Release(); err != nil {
			return err
		}
		if err := d.fill(names); err != nil {
			return err
		}
		if d.Complete != nil {
			if err := d.Complete(); err != nil {
				return err
			}
		}
		return writeRecord(d.Record, w, Record.attest)
	}
	if len(steps) == 0 {
		steps = slices.DeleteFunc(names, func(s string) bool { return slices.Contains(skip, s) })
	}
	if err := d.fill(slices.Compact(slices.Sorted(slices.Values(steps)))); err != nil {
		return err
	}
	return writeRecord(d.Record, w, Record.sections)
}

// WriteFile writes the full file into dir. A failed document leaves no file.
func (d Document) WriteFile(dir string) error {
	if dir == "" {
		return errors.New("metadata: no directory to write to")
	}
	var buf bytes.Buffer
	if err := d.Write(&buf, plan.StepOptions{}); err != nil {
		return err
	}
	path := filepath.Join(dir, FileName)
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	logrus.WithField("path", path).Info("Wrote release metadata")
	return nil
}

// Upload builds a fresh document per attempt, so a retry starts from an empty
// record. requires names the steps whose publish records the document reads.
func Upload(doc func() Document, dir string, requires ...string) distribution.Upload {
	return distribution.Upload{
		Handler:  distribution.Preparer{Kind: Step, Action: func() error { return doc().WriteFile(dir) }},
		Requires: requires,
		Done:     func() error { return fsutil.FilePresent(filepath.Join(dir, FileName)) },
	}
}

func (d Document) fill(steps []string) error {
	for _, s := range steps {
		if err := d.Sections[s](); err != nil {
			return fmt.Errorf("%s metadata: %w", s, err)
		}
	}
	return nil
}
