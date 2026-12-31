// Copyright (c) 2025 Tigera, Inc. All rights reserved.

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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	approvals "github.com/approvals/go-approval-tests"
	"github.com/google/go-github/v53/github"

	"github.com/projectcalico/calico/release/internal/defaults"
	"github.com/projectcalico/calico/release/internal/version"
)

func TestOutputReleaseNotes(t *testing.T) {
	outputFilePath := filepath.Join(t.TempDir(), "release-notes.md")
	if err := outputReleaseNotes([]*ReleaseNoteIssueData{
		{
			ID:   123,
			Note: "This is a test release note.",
			Repo: "calico",
			URL:  "https://github.com/projectcalico/calico/pull/123",
		},
		{
			ID:   456,
			Note: "Another test release note.",
			Repo: "calico",
			URL:  "https://github.com/projectcalico/calico/pull/456",
		},
	}, outputFilePath); err != nil {
		t.Fatalf("Failed to output release notes: %v", err)
	}
	relNotes, err := os.ReadFile(outputFilePath)
	if err != nil {
		t.Fatalf("Failed to read output file: %v", err)
	}
	dateRegex := regexp.MustCompile(`\b\d{2} [A-Za-z]{3} \d{4}\b`)
	approvals.VerifyString(t, string(relNotes),
		approvals.Options().AddScrubber(approvals.CreateRegexScrubber(dateRegex, "[Date]")))
}

func TestCheckReleaseNotes(t *testing.T) {
	dir := t.TempDir()
	write := func(t *testing.T, name, content string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tc := range []struct {
		name    string
		path    string
		wantErr bool
	}{
		{name: "present", path: write(t, "notes.md", "notes")},
		{name: "missing", path: filepath.Join(dir, "missing.md"), wantErr: true},
		{name: "empty", path: write(t, "empty.md", ""), wantErr: true},
		{name: "a directory", path: dir, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := CheckReleaseNotes(tc.path); (err != nil) != tc.wantErr {
				t.Errorf("CheckReleaseNotes(%s) = %v, want error %v", tc.path, err, tc.wantErr)
			}
		})
	}
}

func TestReleaseNotes(t *testing.T) {
	const milestone = 7
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, v any) {
		if err := json.NewEncoder(w).Encode(v); err != nil {
			t.Error(err)
		}
	}
	mux.HandleFunc("GET /repos/projectcalico/{repo}/milestones", func(w http.ResponseWriter, r *http.Request) {
		// GitHub lists only open milestones unless asked for the rest.
		if s := r.URL.Query().Get("state"); s != "all" && s != "closed" {
			reply(w, []any{})
			return
		}
		reply(w, []any{map[string]any{"number": milestone, "title": defaults.ProductName + " v3.30.0", "state": "closed"}})
	})
	mux.HandleFunc("GET /repos/projectcalico/{repo}/issues", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("repo") != "calico" {
			reply(w, []any{})
			return
		}
		reply(w, []any{map[string]any{
			"number": 1, "state": "closed", "title": "a fix",
			"body":         "```release-note\nFixes a thing.\n```",
			"labels":       []any{map[string]any{"name": releaseNoteRequiredLabel}},
			"pull_request": map[string]any{"url": "https://example.test/pulls/1"},
		}})
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	client := github.NewClient(srv.Client())
	base, err := url.Parse(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	client.BaseURL = base

	t.Run("a closed milestone still gives notes", func(t *testing.T) {
		ver, err := version.New("v3.30.0")
		if err != nil {
			t.Fatal(err)
		}
		path, err := ReleaseNotes(client, "projectcalico", "", t.TempDir(), ver)
		if err != nil {
			t.Fatal(err)
		}
		notes, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(notes), "Fixes a thing.") {
			t.Errorf("notes lack the PR's note:\n%s", notes)
		}
	})
}
