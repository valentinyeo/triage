package repodocs

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var (
	inlineOn = regexp.MustCompile(`^on:\s*\[(.*)\]\s*$`)
	blockKey = regexp.MustCompile(`^  ([a-z_]+):`)
	jobName  = regexp.MustCompile(`^    name:\s*(\S+)\s*$`)
)

func workflowTriggers(lines []string) []string {
	for i, l := range lines {
		if m := inlineOn.FindStringSubmatch(l); m != nil {
			var out []string
			for _, p := range strings.Split(m[1], ",") {
				out = append(out, strings.TrimSpace(p))
			}
			return out
		}
		if strings.TrimSpace(l) == "on:" {
			var out []string
			for _, n := range lines[i+1:] {
				if n != "" && !strings.HasPrefix(n, " ") {
					break
				}
				if m := blockKey.FindStringSubmatch(n); m != nil {
					out = append(out, m[1])
				}
			}
			return out
		}
	}
	return nil
}

func pullRequestJobNames(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	if !slices.Contains(workflowTriggers(lines), "pull_request") {
		return nil
	}
	if strings.Contains(string(b), "paths:") || strings.Contains(string(b), "paths-ignore:") {
		t.Errorf("%s runs on pull requests but filters by path, so a required check would never report on other PRs", filepath.Base(path))
	}
	var names []string
	inJobs := false
	for _, l := range lines {
		if l == "jobs:" {
			inJobs = true
			continue
		}
		if inJobs && l != "" && !strings.HasPrefix(l, " ") {
			inJobs = false
		}
		if m := jobName.FindStringSubmatch(l); inJobs && m != nil {
			names = append(names, m[1])
		}
	}
	return names
}

func TestRequiredChecksMatchPullRequestJobs(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", ".github", "required-checks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var required []string
	if err := json.Unmarshal(b, &required); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join("..", "..", ".github", "workflows", "*.yml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no workflows found: %v", err)
	}
	var jobs []string
	for _, f := range files {
		jobs = append(jobs, pullRequestJobNames(t, f)...)
	}
	slices.Sort(required)
	slices.Sort(jobs)
	if !slices.Equal(required, jobs) {
		t.Fatalf(".github/required-checks.json lists %v but the pull request jobs are %v: update the list and the GitHub ruleset on main together (gh api repos/valentinyeo/triage/rulesets)", required, jobs)
	}
}

func TestWorkflowTriggers(t *testing.T) {
	cases := map[string][]string{
		"on: [push, pull_request]":                                     {"push", "pull_request"},
		"on:\n  schedule:\n    - cron: x\n  workflow_dispatch:\njobs:": {"schedule", "workflow_dispatch"},
	}
	for in, want := range cases {
		if got := workflowTriggers(strings.Split(in, "\n")); !slices.Equal(got, want) {
			t.Errorf("workflowTriggers(%q) = %v, want %v", in, got, want)
		}
	}
}
