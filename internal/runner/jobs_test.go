package runner

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/undont/gh-bench/internal/logutil"
)

func TestGetFailedSteps_SingleFailure(t *testing.T) {
	stub := newStubExecutor()
	stub.handlers["run view 100 --json jobs"] = `{
		"jobs": [
			{
				"databaseId": 1001,
				"name": "build",
				"status": "completed",
				"conclusion": "success",
				"steps": []
			},
			{
				"databaseId": 1002,
				"name": "test",
				"status": "completed",
				"conclusion": "failure",
				"steps": [
					{"name": "Setup", "status": "completed", "conclusion": "success", "number": 1},
					{"name": "Run tests", "status": "completed", "conclusion": "failure", "number": 2}
				]
			}
		]
	}`
	// API-style raw log (no tab prefixes).
	stub.handlers["api repos/{owner}/{repo}/actions/jobs/1002/logs --allow-escape-sequences"] = "FAIL: something went wrong\nerror at line 42"

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	steps, err := GetFailedSteps(context.Background(), 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("expected 1 failed step, got %d", len(steps))
	}
	if steps[0].Name != "Run tests" {
		t.Errorf("unexpected step name: %q", steps[0].Name)
	}
	if !strings.Contains(steps[0].Log, "FAIL: something went wrong") {
		t.Errorf("expected log to contain failure output, got: %q", steps[0].Log)
	}
}

func TestGetFailedSteps_FallsBackToRunView(t *testing.T) {
	stub := newStubExecutor()
	stub.handlers["run view 100 --json jobs"] = `{
		"jobs": [
			{
				"databaseId": 1002,
				"name": "test",
				"status": "completed",
				"conclusion": "failure",
				"steps": [
					{"name": "Run tests", "status": "completed", "conclusion": "failure", "number": 1}
				]
			}
		]
	}`
	// API fails, fallback to gh run view --log --job
	stub.handlers["run view 100 --log --job 1002"] = "test\tRun tests\tline 1\ntest\tRun tests\tline 2"

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	steps, err := GetFailedSteps(context.Background(), 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("expected 1 failed step, got %d", len(steps))
	}
	// Fallback should strip tab prefixes.
	if strings.Contains(steps[0].Log, "test\t") {
		t.Errorf("expected tab prefixes to be stripped, got: %q", steps[0].Log)
	}
	if !strings.Contains(steps[0].Log, "line 1") {
		t.Errorf("expected content to be preserved, got: %q", steps[0].Log)
	}
}

func TestFetchJobLog_PassesAllowEscapeSequences(t *testing.T) {
	stub := newStubExecutor()
	stub.handlers["api repos/{owner}/{repo}/actions/jobs/1002/logs --allow-escape-sequences"] = "\x1b[36mok\x1b[0m"

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	lp, err := fetchJobLog(context.Background(), 1002, 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"api", "repos/{owner}/{repo}/actions/jobs/1002/logs", "--allow-escape-sequences"}
	if got := stub.calls[0]; strings.Join(got, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("api call args = %q, want %q", got, want)
	}
	if lp.clean != "ok" {
		t.Errorf("expected escape sequences stripped, got: %q", lp.clean)
	}
}

func TestFetchJobLog_FlagRejectedFallsBackToRunView(t *testing.T) {
	stub := newStubExecutor()
	// no api handler: the stub errors as gh < 2.97 does on an unknown flag
	stub.handlers["run view 100 --log --job 1002"] = "test\tRun tests\tline 1"

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	lp, err := fetchJobLog(context.Background(), 1002, 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if lp.clean != "line 1" {
		t.Errorf("expected run view fallback log, got: %q", lp.clean)
	}
}

func TestGetFailedSteps_NoFailures(t *testing.T) {
	stub := newStubExecutor()
	stub.handlers["run view 200 --json jobs"] = `{
		"jobs": [
			{
				"databaseId": 2001,
				"name": "build",
				"status": "completed",
				"conclusion": "success",
				"steps": [
					{"name": "Build", "status": "completed", "conclusion": "success", "number": 1}
				]
			}
		]
	}`

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	steps, err := GetFailedSteps(context.Background(), 200)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(steps) != 0 {
		t.Fatalf("expected 0 failed steps, got %d", len(steps))
	}
}

func TestGetFailedSteps_JobsWithoutRunner(t *testing.T) {
	const notAcquired = "The job was not acquired by Runner of type hosted even after multiple attempts"

	tests := []struct {
		name        string
		conclusion  string
		steps       string
		annotations string
		want        string
	}{
		{"no runner", "cancelled", `[]`, `[{"message": "` + notAcquired + `"}, {"message": "Longer queue times."}]`, notAcquired + "\nLonger queue times."},
		{"cancelled by hand", "cancelled", `[]`, `[{"message": "The run was canceled by @octocat."}]`, ""},
		{"no annotations", "cancelled", `[]`, `[]`, ""},
		{"unreadable annotations", "cancelled", `[]`, `not json`, ""},
		{"skipped", "skipped", `[]`, `[{"message": "` + notAcquired + `"}]`, ""},
		{"cancelled while running", "cancelled", `[{"name": "Run tests", "conclusion": "cancelled"}]`, `[{"message": "` + notAcquired + `"}]`, ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stub := newStubExecutor()
			stub.handlers["runs/300/jobs"] = `{"jobs": [{"id": 3001, "name": "All Tests", "conclusion": "` + tt.conclusion + `", "run_attempt": 3, "steps": ` + tt.steps + `}]}`
			stub.handlers["check-runs/3001/annotations"] = tt.annotations

			orig := Executor
			Executor = stub
			defer func() { Executor = orig }()

			steps, err := GetFailedSteps(context.Background(), 300)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.want == "" {
				if len(steps) != 0 {
					t.Fatalf("expected no results, got %+v", steps)
				}
				return
			}
			if len(steps) != 1 {
				t.Fatalf("expected 1 result, got %d", len(steps))
			}
			if want := (StepResult{Name: "All Tests", Attempt: 3, NoRunner: tt.want}); steps[0] != want {
				t.Errorf("got %+v, want %+v", steps[0], want)
			}
		})
	}
}

func TestGetFailedSteps_FailedStepAndJobWithoutRunner(t *testing.T) {
	stub := newStubExecutor()
	stub.handlers["runs/301/jobs"] = `{"jobs": [
		{"id": 3011, "name": "mac", "conclusion": "cancelled", "run_attempt": 1, "steps": []},
		{"id": 3012, "name": "linux", "conclusion": "failure", "run_attempt": 1, "steps": [{"name": "Run tests", "conclusion": "failure", "number": 1}]}
	]}`
	stub.handlers["check-runs/3011/annotations"] = `[{"message": "The job was not acquired by Runner of type hosted"}]`
	stub.handlers["jobs/3012/logs"] = "FAIL: something went wrong"

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	steps, err := GetFailedSteps(context.Background(), 301)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(steps) != 2 || steps[0].Name != "Run tests" || steps[1].Name != "mac" {
		t.Fatalf("expected the failed step, then the job without a runner, got %+v", steps)
	}
}

func TestGetFailedSteps_InvalidJSON(t *testing.T) {
	stub := newStubExecutor()
	stub.handlers["run view 300 --json jobs"] = `not valid json`

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	_, err := GetFailedSteps(context.Background(), 300)
	if err == nil {
		t.Fatal("expected error for invalid JSON")
	}
}

func TestGetFailedSteps_SkipsInfrastructureSteps(t *testing.T) {
	stub := newStubExecutor()
	stub.handlers["run view 500 --json jobs"] = `{
		"jobs": [
			{
				"databaseId": 5001,
				"name": "test",
				"status": "completed",
				"conclusion": "failure",
				"steps": [
					{"name": "Set up job", "status": "completed", "conclusion": "failure", "number": 1},
					{"name": "Run tests", "status": "completed", "conclusion": "failure", "number": 2},
					{"name": "Post Run actions/checkout@v4", "status": "completed", "conclusion": "failure", "number": 3},
					{"name": "Complete job", "status": "completed", "conclusion": "failure", "number": 4}
				]
			}
		]
	}`
	stub.handlers["api repos/{owner}/{repo}/actions/jobs/5001/logs --allow-escape-sequences"] = "test output"

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	steps, err := GetFailedSteps(context.Background(), 500)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Only "Run tests" should remain — the others are infrastructure.
	if len(steps) != 1 {
		t.Fatalf("expected 1 step (infrastructure filtered), got %d", len(steps))
	}
	if steps[0].Name != "Run tests" {
		t.Errorf("unexpected step: %q", steps[0].Name)
	}
}

func TestStripLogPrefixes(t *testing.T) {
	input := "job1\tStep1\tline 1\njob1\tStep1\tline 2\nno tabs here"
	result := stripLogPrefixes(input)
	if result != "line 1\nline 2\nno tabs here" {
		t.Errorf("unexpected result: %q", result)
	}
}

func TestStripLogPrefixes_WithTimestamps(t *testing.T) {
	// Real-world GitHub Actions log format: job\tstep\ttimestamp content
	input := "test\tRun tests\t2026-03-16T13:34:37.3465175Z ok  \tgithub.com/foo/bar\t1.234s\n" +
		"test\tRun tests\t2026-03-16T13:34:37.3558618Z ok  \tgithub.com/foo/baz\t0.567s\n" +
		"no tabs here"
	got := stripLogPrefixes(input)
	want := "ok  \tgithub.com/foo/bar\t1.234s\nok  \tgithub.com/foo/baz\t0.567s\nno tabs here"
	if got != want {
		t.Errorf("stripLogPrefixes() = %q, want %q", got, want)
	}
}

func TestStripTabPrefixesOnly(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{
			"strips tab prefixes preserves timestamps",
			"test\tRun tests\t2026-03-16T13:34:37.3465175Z content here\n" +
				"test\tRun tests\t2026-03-16T13:34:38.1234567Z more content",
			"2026-03-16T13:34:37.3465175Z content here\n" +
				"2026-03-16T13:34:38.1234567Z more content",
		},
		{
			"no tabs preserves line",
			"no tabs here",
			"no tabs here",
		},
		{
			"single tab preserves line",
			"only\tone tab",
			"only\tone tab",
		},
		{
			"strips bom after tab prefixes",
			"test\tRun tests\t\ufeff2026-03-16T13:34:37.3465175Z ##[group]Run make test",
			"2026-03-16T13:34:37.3465175Z ##[group]Run make test",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := stripTabPrefixesOnly(tt.input)
			if got != tt.want {
				t.Errorf("stripTabPrefixesOnly() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGetFailedSteps_RawLogPreservesTimestamps(t *testing.T) {
	stub := newStubExecutor()
	stub.handlers["run view 100 --json jobs"] = `{
		"jobs": [
			{
				"databaseId": 1002,
				"name": "test",
				"status": "completed",
				"conclusion": "failure",
				"steps": [
					{"name": "Run tests", "status": "completed", "conclusion": "failure", "number": 1}
				]
			}
		]
	}`
	// API-style raw log with timestamps.
	stub.handlers["api repos/{owner}/{repo}/actions/jobs/1002/logs --allow-escape-sequences"] = "2026-03-20T12:15:15.1234567Z --- FAIL: TestFoo (0.01s)\n2026-03-20T12:15:16.1234567Z FAIL"

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	steps, err := GetFailedSteps(context.Background(), 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(steps))
	}
	// Log should have timestamps stripped.
	if strings.Contains(steps[0].Log, "2026-03-20") {
		t.Errorf("Log should not contain timestamps, got: %q", steps[0].Log)
	}
	// RawLog should preserve timestamps.
	if !strings.Contains(steps[0].RawLog, "2026-03-20T12:15:15.1234567Z") {
		t.Errorf("RawLog should preserve timestamps, got: %q", steps[0].RawLog)
	}
}

func TestGetFailedSteps_FallbackRawLogPreservesTimestamps(t *testing.T) {
	stub := newStubExecutor()
	stub.handlers["run view 100 --json jobs"] = `{
		"jobs": [
			{
				"databaseId": 1002,
				"name": "test",
				"status": "completed",
				"conclusion": "failure",
				"steps": [
					{"name": "Run tests", "status": "completed", "conclusion": "failure", "number": 1}
				]
			}
		]
	}`
	// API fails, fallback to gh run view --log --job (with tab prefixes + timestamps).
	stub.handlers["run view 100 --log --job 1002"] = "test\tRun tests\t2026-03-20T12:15:15.1234567Z --- FAIL: TestFoo"

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	steps, err := GetFailedSteps(context.Background(), 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(steps))
	}
	// Log should have both tab prefixes and timestamps stripped.
	if strings.Contains(steps[0].Log, "2026-03-20") || strings.Contains(steps[0].Log, "test\t") {
		t.Errorf("Log should be clean, got: %q", steps[0].Log)
	}
	// RawLog should have tab prefixes stripped but timestamps preserved.
	if !strings.Contains(steps[0].RawLog, "2026-03-20T12:15:15.1234567Z") {
		t.Errorf("RawLog should preserve timestamps, got: %q", steps[0].RawLog)
	}
	if strings.Contains(steps[0].RawLog, "test\t") {
		t.Errorf("RawLog should not contain tab prefixes, got: %q", steps[0].RawLog)
	}
}

func TestSegmentByStep(t *testing.T) {
	// Realistic layout: a step's command echo + shell line sit inside the
	// "##[group]Run <step>" header, but the real output is emitted after the
	// matching ##[endgroup]. A composite action emits its own nested group.
	steps := []Step{{Name: "Run tests"}, {Name: "Generate coverage"}}
	log := "##[group]Run tests\nmake test\nshell: /usr/bin/bash -e {0}\n##[endgroup]\n" +
		"FAIL: TestFoo\nerror at line 42\n" +
		"##[group]Run nested-setup\ninternal noise\n##[endgroup]\n" +
		"more real output\n" +
		"##[group]Generate coverage\ngo tool cover\nshell: /usr/bin/bash -e {0}\n##[endgroup]\n" +
		"coverage: 80%"

	t.Run("captures output after the header endgroup", func(t *testing.T) {
		got := segmentByStep(log, "Run tests", steps)
		if !strings.Contains(got, "FAIL: TestFoo") || !strings.Contains(got, "error at line 42") {
			t.Errorf("expected real step output, got %q", got)
		}
		if strings.Contains(got, "coverage: 80%") {
			t.Errorf("should not bleed into the next step, got %q", got)
		}
	})

	t.Run("keeps nested composite-group content", func(t *testing.T) {
		got := segmentByStep(log, "Run tests", steps)
		if !strings.Contains(got, "internal noise") || !strings.Contains(got, "more real output") {
			t.Errorf("nested group content should be retained, got %q", got)
		}
	})

	t.Run("stops at the next sibling step", func(t *testing.T) {
		got := segmentByStep(log, "Generate coverage", steps)
		want := "go tool cover\nshell: /usr/bin/bash -e {0}\ncoverage: 80%"
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})

	t.Run("case insensitive match", func(t *testing.T) {
		got := segmentByStep(log, "run tests", steps)
		if !strings.Contains(got, "FAIL: TestFoo") {
			t.Errorf("expected case-insensitive match, got %q", got)
		}
	})

	t.Run("no markers falls back to full log", func(t *testing.T) {
		plain := "just some log output\nno markers here"
		got := segmentByStep(plain, "Run tests", steps)
		if got != plain {
			t.Errorf("expected full log fallback, got %q", got)
		}
	})

	t.Run("no matching step falls back to full log", func(t *testing.T) {
		got := segmentByStep(log, "Nonexistent step", steps)
		if got != log {
			t.Errorf("expected full log fallback, got %q", got)
		}
	})
}

func TestGetFailedSteps_MultipleStepsSegmented(t *testing.T) {
	stub := newStubExecutor()
	stub.handlers["run view 100 --json jobs"] = `{
		"jobs": [
			{
				"databaseId": 1002,
				"name": "test",
				"status": "completed",
				"conclusion": "failure",
				"steps": [
					{"name": "Run tests", "status": "completed", "conclusion": "failure", "number": 1},
					{"name": "Generate coverage", "status": "completed", "conclusion": "failure", "number": 2}
				]
			}
		]
	}`
	stub.handlers["api repos/{owner}/{repo}/actions/jobs/1002/logs --allow-escape-sequences"] =
		"2026-03-20T12:15:15.1234567Z ##[group]Run tests\n" +
			"2026-03-20T12:15:16.1234567Z FAIL: TestFoo\n" +
			"2026-03-20T12:15:17.1234567Z ##[endgroup]\n" +
			"2026-03-20T12:15:18.1234567Z ##[group]Generate coverage\n" +
			"2026-03-20T12:15:19.1234567Z coverage: 80%\n" +
			"2026-03-20T12:15:20.1234567Z ##[endgroup]"

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	steps, err := GetFailedSteps(context.Background(), 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(steps) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(steps))
	}
	if !strings.Contains(steps[0].Log, "FAIL: TestFoo") {
		t.Errorf("step 0 should contain test failure, got %q", steps[0].Log)
	}
	if strings.Contains(steps[0].Log, "coverage: 80%") {
		t.Errorf("step 0 should not contain coverage output, got %q", steps[0].Log)
	}
	if !strings.Contains(steps[1].Log, "coverage: 80%") {
		t.Errorf("step 1 should contain coverage output, got %q", steps[1].Log)
	}
	if strings.Contains(steps[1].Log, "FAIL: TestFoo") {
		t.Errorf("step 1 should not contain test failure, got %q", steps[1].Log)
	}
}

func TestGetFailedSteps_RunViewSegmentsNamedStep(t *testing.T) {
	fixture, err := os.ReadFile("testdata/run-view-named-step.log")
	if err != nil {
		t.Fatal(err)
	}
	stub := newStubExecutor()
	stub.handlers["run view 100 --json jobs"] = `{
		"jobs": [
			{
				"databaseId": 1002,
				"name": "Startup Benchmark",
				"status": "completed",
				"conclusion": "failure",
				"steps": [
					{"name": "Install benchmark dependencies", "status": "completed", "conclusion": "success", "number": 4},
					{"name": "Benchmark zsh startup", "status": "completed", "conclusion": "failure", "number": 5},
					{"name": "Post Run actions/checkout@v4", "status": "completed", "conclusion": "success", "number": 6}
				]
			}
		]
	}`
	stub.handlers["run view 100 --log --job 1002"] = string(fixture)

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	steps, err := GetFailedSteps(context.Background(), 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(steps))
	}

	for name, log := range map[string]string{"Log": steps[0].Log, "RawLog": steps[0].RawLog} {
		for _, want := range []string{"Benchmarking zsh startup", "KeyError: 'median'"} {
			if !strings.Contains(log, want) {
				t.Errorf("%s missing %q, got %q", name, want, log)
			}
		}
		for _, unwanted := range []string{"Downloading bottle manifests", "Post job cleanup.", "git version", "^[", "\ufeff", "Startup Benchmark\t"} {
			if strings.Contains(log, unwanted) {
				t.Errorf("%s contains %q, got %q", name, unwanted, log)
			}
		}
	}
	if strings.Contains(steps[0].Log, "2026-11-04T") {
		t.Errorf("Log should have no timestamps, got %q", steps[0].Log)
	}
	if !strings.HasPrefix(steps[0].RawLog, "2026-11-04T20:17:37.5576010Z ##[group]Run ") {
		t.Errorf("RawLog should start at the step's timestamped header, got %q", steps[0].RawLog)
	}
}

func TestStepLogs_RunViewColumn(t *testing.T) {
	steps := []Step{{Name: "Run tests"}, {Name: "Lint"}}
	runView := "test\t run TESTS \tFAIL: TestFoo\ntest\tLint\tlint ok"
	lp := logPair{clean: stripLogPrefixes(runView), raw: stripTabPrefixesOnly(runView), runView: runView}

	t.Run("matches case and whitespace insensitively", func(t *testing.T) {
		clean, raw := stepLogs(lp, Step{Name: "Run tests"}, steps)
		if clean != "FAIL: TestFoo" || raw != "FAIL: TestFoo" {
			t.Errorf("got clean %q raw %q", clean, raw)
		}
	})

	t.Run("no matching column falls back to the full log", func(t *testing.T) {
		clean, raw := stepLogs(lp, Step{Name: "Build"}, steps)
		if clean != lp.clean || raw != lp.raw {
			t.Errorf("got clean %q raw %q", clean, raw)
		}
	})
}

const restNamedStepJobs = `{
	"jobs": [
		{
			"id": 1002,
			"name": "Startup Benchmark",
			"status": "completed",
			"conclusion": "failure",
			"run_attempt": 1,
			"steps": [
				{"name": "Detect zsh-affecting changes", "conclusion": "success", "number": 3, "started_at": "2026-11-04T20:17:24Z"},
				{"name": "Install benchmark dependencies", "conclusion": "success", "number": 4, "started_at": "2026-11-04T20:17:25Z"},
				{"name": "Benchmark zsh startup", "conclusion": "failure", "number": 5, "started_at": "2026-11-04T20:17:37Z"},
				{"name": "Update startup badge", "conclusion": "skipped", "number": 6, "started_at": "2026-11-04T20:17:47Z"},
				{"name": "Post Run actions/checkout@v4", "conclusion": "success", "number": 12, "started_at": "2026-11-04T20:17:47Z"}
			]
		}
	]
}`

func TestGetFailedSteps_RESTSegmentsNamedStepByTiming(t *testing.T) {
	fixture, err := os.ReadFile("testdata/rest-named-step.log")
	if err != nil {
		t.Fatal(err)
	}
	stub := newStubExecutor()
	stub.handlers["api repos/{owner}/{repo}/actions/runs/100/jobs?filter=all"] = restNamedStepJobs
	stub.handlers["api repos/{owner}/{repo}/actions/jobs/1002/logs --allow-escape-sequences"] = string(fixture)

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	steps, err := GetFailedSteps(context.Background(), 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(steps))
	}

	for name, log := range map[string]string{"Log": steps[0].Log, "RawLog": steps[0].RawLog} {
		for _, want := range []string{"##[group]Run ./scripts/ci/benchmark-startup.sh 125", "Benchmarking zsh startup", "KeyError: 'median'"} {
			if !strings.Contains(log, want) {
				t.Errorf("%s missing %q, got %q", name, want, log)
			}
		}
		for _, unwanted := range []string{"Pouring fnm", "Caveats", "Post job cleanup.", "git version", "\x1b"} {
			if strings.Contains(log, unwanted) {
				t.Errorf("%s contains %q, got %q", name, unwanted, log)
			}
		}
	}
	if strings.Contains(steps[0].Log, "2026-11-04T") {
		t.Errorf("Log should have no timestamps, got %q", steps[0].Log)
	}
	if !strings.HasPrefix(steps[0].RawLog, "2026-11-04T20:17:37.5576030Z ##[group]Run ") {
		t.Errorf("RawLog should start at the step's timestamped header, got %q", steps[0].RawLog)
	}
}

func TestStepLogs_Timing(t *testing.T) {
	fixture, err := os.ReadFile("testdata/rest-named-step.log")
	if err != nil {
		t.Fatal(err)
	}
	raw := logutil.StripANSI(string(fixture))
	lp := logPair{clean: logutil.StripTimestamps(raw), raw: raw}
	steps := restNamedSteps(t)

	t.Run("nested group in the start second does not anchor the step", func(t *testing.T) {
		_, raw := stepLogs(lp, steps[1], steps)
		if !strings.HasPrefix(raw, "2026-11-04T20:17:25.5969330Z ##[group]Run brew install") {
			t.Errorf("should start at the brew header, got %q", raw)
		}
		if !strings.HasSuffix(raw, "Caveats") || strings.Contains(raw, "benchmark-startup.sh") {
			t.Errorf("should end before the next step's header, got %q", raw)
		}
	})

	t.Run("missing timing falls back to header match", func(t *testing.T) {
		clean, raw := stepLogs(lp, Step{Name: "Benchmark zsh startup"}, steps)
		if clean != lp.clean || raw != lp.raw {
			t.Errorf("got clean %q raw %q", clean, raw)
		}
	})

	t.Run("step without its own header falls back", func(t *testing.T) {
		raw := "\ufeff2026-11-04T20:17:20.4645780Z Current runner version: '2.338.2'\n" +
			"2026-11-04T20:17:22.3692800Z ##[group]Run actions/checkout@v4\n" +
			"2026-11-04T20:17:22.3693680Z with:"
		lp := logPair{clean: logutil.StripTimestamps(raw), raw: raw}
		steps := []Step{
			{Name: "Set up job", StartedAt: time.Date(2026, 11, 4, 20, 17, 20, 0, time.UTC)},
			{Name: "Run actions/checkout@v4", StartedAt: time.Date(2026, 11, 4, 20, 17, 22, 0, time.UTC)},
		}
		clean, got := stepLogs(lp, steps[0], steps)
		if clean != lp.clean || got != lp.raw {
			t.Errorf("should fall back to the full log, got clean %q raw %q", clean, got)
		}
	})
}

func restNamedSteps(t *testing.T) []Step {
	t.Helper()
	var result struct {
		Jobs []apiJob `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(restNamedStepJobs), &result); err != nil {
		t.Fatal(err)
	}
	return stepsFromAPI(result.Jobs[0].Steps)
}

func TestShouldSkipStep(t *testing.T) {
	tests := []struct {
		name string
		skip bool
	}{
		{"Set up job", true},
		{"Complete job", true},
		{"Post Run actions/checkout@v4", true},
		{"Post Run actions/cache@v3", true},
		{"Initialize containers", true},
		{"Run tests", false},
		{"Run integration-platform tests", false},
		{"Build", false},
		{"Check CI status", false},
	}

	for _, tt := range tests {
		if got := shouldSkipStep(tt.name); got != tt.skip {
			t.Errorf("shouldSkipStep(%q) = %v, want %v", tt.name, got, tt.skip)
		}
	}
}

func TestDeduplicateByLatestAttempt(t *testing.T) {
	jobs := []apiJob{
		{ID: 1, Name: "test", RunAttempt: 1, Conclusion: "failure"},
		{ID: 2, Name: "test", RunAttempt: 2, Conclusion: "failure"},
		{ID: 3, Name: "build", RunAttempt: 1, Conclusion: "success"},
	}

	got := deduplicateByLatestAttempt(jobs)

	byName := make(map[string]jobInfo, len(got))
	for _, j := range got {
		byName[j.Name] = j
	}

	if len(byName) != 2 {
		t.Fatalf("expected 2 unique jobs, got %d", len(byName))
	}
	if byName["test"].DatabaseID != 2 {
		t.Errorf("test job: got databaseId %d, want 2 (latest attempt)", byName["test"].DatabaseID)
	}
	if byName["test"].Attempt != 2 {
		t.Errorf("test job: got attempt %d, want 2", byName["test"].Attempt)
	}
	if byName["build"].DatabaseID != 3 {
		t.Errorf("build job: got databaseId %d, want 3", byName["build"].DatabaseID)
	}
}

func TestDeduplicateByLatestAttempt_SingleAttempt(t *testing.T) {
	jobs := []apiJob{
		{ID: 10, Name: "lint", RunAttempt: 1, Conclusion: "failure"},
	}
	got := deduplicateByLatestAttempt(jobs)
	if len(got) != 1 || got[0].DatabaseID != 10 || got[0].Attempt != 1 {
		t.Errorf("unexpected result: %+v", got)
	}
}

func TestGetFailedSteps_MultipleAttempts(t *testing.T) {
	stub := newStubExecutor()
	// REST API returns jobs from both attempt 1 and attempt 2 for the same job name.
	// Attempt 1 failed; attempt 2 also failed (re-run). Only attempt 2 should surface.
	stub.handlers["api repos/{owner}/{repo}/actions/runs/100/jobs"] = `{
		"jobs": [
			{
				"id": 1001,
				"name": "test",
				"status": "completed",
				"conclusion": "failure",
				"run_attempt": 1,
				"steps": [
					{"name": "Run tests", "status": "completed", "conclusion": "failure", "number": 1}
				]
			},
			{
				"id": 1002,
				"name": "test",
				"status": "completed",
				"conclusion": "failure",
				"run_attempt": 2,
				"steps": [
					{"name": "Run tests", "status": "completed", "conclusion": "failure", "number": 1}
				]
			}
		]
	}`
	stub.handlers["api repos/{owner}/{repo}/actions/jobs/1002/logs --allow-escape-sequences"] = "FAIL: TestBar\nerror on attempt 2"

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	steps, err := GetFailedSteps(context.Background(), 100)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("expected 1 step (latest attempt only), got %d", len(steps))
	}
	if steps[0].Attempt != 2 {
		t.Errorf("expected Attempt=2, got %d", steps[0].Attempt)
	}
	if !strings.Contains(steps[0].Log, "error on attempt 2") {
		t.Errorf("expected log from attempt 2, got: %q", steps[0].Log)
	}
}

func TestGetFailedSteps_AttemptAnnotatedOnFirstAttempt(t *testing.T) {
	stub := newStubExecutor()
	stub.handlers["api repos/{owner}/{repo}/actions/runs/200/jobs"] = `{
		"jobs": [
			{
				"id": 2001,
				"name": "test",
				"status": "completed",
				"conclusion": "failure",
				"run_attempt": 1,
				"steps": [
					{"name": "Run tests", "status": "completed", "conclusion": "failure", "number": 1}
				]
			}
		]
	}`
	stub.handlers["api repos/{owner}/{repo}/actions/jobs/2001/logs --allow-escape-sequences"] = "FAIL: TestFoo"

	orig := Executor
	Executor = stub
	defer func() { Executor = orig }()

	steps, err := GetFailedSteps(context.Background(), 200)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(steps) != 1 {
		t.Fatalf("expected 1 step, got %d", len(steps))
	}
	if steps[0].Attempt != 1 {
		t.Errorf("expected Attempt=1, got %d", steps[0].Attempt)
	}
}
