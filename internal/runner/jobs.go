package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/undont/gh-bench/internal/logutil"
	"golang.org/x/sync/errgroup"
)

// Job represents a GitHub Actions job.
type Job struct {
	DatabaseID int64  `json:"databaseId"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Steps      []Step `json:"steps"`
}

// Step represents a GitHub Actions job step.
type Step struct {
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	Number     int       `json:"number"`
	StartedAt  time.Time `json:"startedAt"`
}

// apiStep is a Step in the REST API's snake_case spelling.
type apiStep struct {
	Step
	StartedAt time.Time `json:"started_at"`
}

// jobInfo pairs a Job with the run attempt it came from.
type jobInfo struct {
	Job
	Attempt int
}

// apiJob is the REST API representation of a job, including run_attempt.
type apiJob struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion"`
	RunAttempt int       `json:"run_attempt"`
	Steps      []apiStep `json:"steps"`
}

// jobSteps pairs a jobInfo with its failed steps.
type jobSteps struct {
	info  jobInfo
	steps []Step
}

// skipStepNames are GitHub Actions infrastructure steps that never contain test output.
var skipStepNames = []string{
	"Set up job",
	"Complete job",
	"Post ",
	"Initialize containers",
	"Stop containers",
}

// shouldSkipStep returns true for GitHub Actions infrastructure steps
// that never contain test output.
func shouldSkipStep(name string) bool {
	for _, s := range skipStepNames {
		if name == s || strings.HasPrefix(name, s) {
			return true
		}
	}
	return false
}

// GetFailedSteps retrieves the failed steps for a workflow run and fetches their logs.
// Jobs that never got a runner come after them, with no log.
func GetFailedSteps(ctx context.Context, runID int64) ([]StepResult, error) {
	jobs, err := getJobsForRun(strconv.FormatInt(runID, 10))
	if err != nil {
		return nil, fmt.Errorf("fetching jobs: %w", err)
	}

	noRunner := collectJobsWithoutRunner(jobs)
	toFetch := collectFailedJobSteps(jobs)
	if len(toFetch) == 0 {
		return noRunner, nil
	}

	logs, err := fetchJobLogsParallel(ctx, toFetch, runID)
	if err != nil {
		return nil, err
	}

	return append(assembleStepResults(toFetch, logs), noRunner...), nil
}

// collectJobsWithoutRunner returns the jobs GitHub cancelled because no runner picked them up.
func collectJobsWithoutRunner(jobs []jobInfo) []StepResult {
	var out []StepResult
	for _, info := range jobs {
		if info.Conclusion != "cancelled" || len(info.Steps) > 0 {
			continue
		}
		if reason := noRunnerReason(info.DatabaseID); reason != "" {
			out = append(out, StepResult{Name: info.Name, Attempt: info.Attempt, NoRunner: reason})
		}
	}
	return out
}

// noRunnerReason returns a job's annotations when one says no runner picked it up.
// It returns "" for a job cancelled for another reason, or when they can't be read.
func noRunnerReason(jobID int64) string {
	out, err := Executor.Run("api",
		"repos/{owner}/{repo}/check-runs/"+strconv.FormatInt(jobID, 10)+"/annotations")
	if err != nil {
		return ""
	}
	var annotations []struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal([]byte(out), &annotations); err != nil {
		return ""
	}

	var found bool
	messages := make([]string, len(annotations))
	for i, a := range annotations {
		messages[i] = strings.TrimSpace(a.Message)
		found = found || strings.Contains(a.Message, "not acquired by Runner")
	}
	if !found {
		return ""
	}
	return strings.Join(messages, "\n")
}

// collectFailedJobSteps filters the job list down to jobs with failed steps,
// returning each job paired with its relevant failed steps.
func collectFailedJobSteps(jobs []jobInfo) []jobSteps {
	var out []jobSteps
	for _, info := range jobs {
		if info.Conclusion != "failure" && info.Conclusion != "cancelled" {
			continue
		}
		if failed := failedStepsFor(info.Steps); len(failed) > 0 {
			out = append(out, jobSteps{info: info, steps: failed})
		}
	}
	return out
}

// failedStepsFor returns the non-infrastructure steps with a failure conclusion.
func failedStepsFor(steps []Step) []Step {
	var out []Step
	for _, s := range steps {
		if s.Conclusion == "failure" && !shouldSkipStep(s.Name) {
			out = append(out, s)
		}
	}
	return out
}

// fetchJobLogsParallel fetches logs for each job in toFetch concurrently.
func fetchJobLogsParallel(ctx context.Context, toFetch []jobSteps, runID int64) ([]logPair, error) {
	logs := make([]logPair, len(toFetch))
	g, ctx := errgroup.WithContext(ctx)
	for i, js := range toFetch {
		g.Go(func() error {
			lp, err := fetchJobLog(ctx, js.info.DatabaseID, runID)
			if err != nil {
				return fmt.Errorf("fetching log for job %d: %w", js.info.DatabaseID, err)
			}
			logs[i] = lp
			return nil
		})
	}
	return logs, g.Wait()
}

// assembleStepResults builds StepResult values from fetched logs,
// segmenting by step name when group markers are present.
func assembleStepResults(toFetch []jobSteps, logs []logPair) []StepResult {
	var out []StepResult
	for i, js := range toFetch {
		for _, step := range js.steps {
			clean, raw := stepLogs(logs[i], step, js.info.Steps)
			out = append(out, StepResult{
				Name:    step.Name,
				Log:     clean,
				RawLog:  raw,
				Attempt: js.info.Attempt,
			})
		}
	}
	return out
}

// stepLogs prefers the run-view step column, then step timing, over group
// headers, whose labels carry the step's command rather than its name.
func stepLogs(lp logPair, step Step, allSteps []Step) (clean, raw string) {
	if lines := runViewStepLines(lp.runView, step.Name); lines != "" {
		return stripLogPrefixes(lines), stripTabPrefixesOnly(lines)
	}
	if start, end, ok := timedStepRange(lp.raw, step, allSteps); ok {
		return lineRange(lp.clean, start, end), lineRange(lp.raw, start, end)
	}
	return segmentByStep(lp.clean, step.Name, allSteps), segmentByStep(lp.raw, step.Name, allSteps)
}

// timedStepRange returns the [start, end) line range of step in a timestamped log.
// step timing has one-second resolution and adjacent steps share boundary seconds,
// so the range is anchored on "##[group]Run " step headers: the first one stamped
// at or after the step's start and before the next later-starting step's start, up
// to the first one stamped at or after that next start, or "Post job cleanup."
func timedStepRange(raw string, step Step, allSteps []Step) (start, end int, ok bool) {
	if step.StartedAt.IsZero() {
		return 0, 0, false
	}
	next := nextStepStart(step.StartedAt, allSteps)

	lines := strings.Split(raw, "\n")
	start = -1
	for i, line := range lines {
		stamp, body, ok := splitTimestamp(line)
		if !ok {
			continue
		}
		isHeader := strings.HasPrefix(body, stepHeader)
		if start < 0 {
			if !isHeader || stamp.Before(step.StartedAt) {
				continue
			}
			if !next.IsZero() && !stamp.Before(next) {
				return 0, 0, false // header belongs to a later step
			}
			start = i
			continue
		}
		if strings.TrimSpace(body) == "Post job cleanup." {
			return start, i, true
		}
		if isHeader && !next.IsZero() && !stamp.Before(next) {
			return start, i, true
		}
	}
	if start < 0 {
		return 0, 0, false
	}
	return start, len(lines), true
}

const stepHeader = "##[group]Run "

// nextStepStart returns the earliest step start after started, or the zero time.
func nextStepStart(started time.Time, allSteps []Step) time.Time {
	var next time.Time
	for _, s := range allSteps {
		if s.StartedAt.After(started) && (next.IsZero() || s.StartedAt.Before(next)) {
			next = s.StartedAt
		}
	}
	return next
}

// splitTimestamp returns a log line's timestamp truncated to the second, and the rest of the line.
func splitTimestamp(line string) (time.Time, string, bool) {
	line = strings.TrimPrefix(line, "\ufeff")
	loc := logutil.TimestampRe.FindStringIndex(line)
	if loc == nil {
		return time.Time{}, "", false
	}
	stamp, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(line[:loc[1]]))
	if err != nil {
		return time.Time{}, "", false
	}
	return stamp.Truncate(time.Second), line[loc[1]:], true
}

func lineRange(log string, start, end int) string {
	return strings.Join(strings.Split(log, "\n")[start:end], "\n")
}

// runViewStepLines returns the lines of gh run view --log output whose step column matches stepName.
func runViewStepLines(log, stepName string) string {
	target := strings.TrimSpace(stepName)
	var b strings.Builder
	for line := range strings.SplitSeq(log, "\n") {
		_, rest, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		step, _, ok := strings.Cut(rest, "\t")
		if !ok || !strings.EqualFold(strings.TrimSpace(step), target) {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(line)
	}
	return b.String()
}

// getJobsForRun fetches jobs for a run using the REST API with filter=all so
// that jobs from all re-run attempts are visible. It deduplicates by job name,
// keeping only the result from the latest attempt for each job. Falls back to
// gh run view when the REST API is unavailable.
func getJobsForRun(runID string) ([]jobInfo, error) {
	if jobs, err := fetchJobsFromAPI(runID); err == nil {
		return deduplicateByLatestAttempt(jobs), nil
	}
	return fetchJobsFromRunView(runID)
}

// fetchJobsFromAPI calls the REST API for all jobs across all attempts.
func fetchJobsFromAPI(runID string) ([]apiJob, error) {
	out, err := Executor.Run("api",
		"repos/{owner}/{repo}/actions/runs/"+runID+"/jobs?filter=all&per_page=100")
	if err != nil {
		return nil, err
	}
	var result struct {
		Jobs []apiJob `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return nil, err
	}
	return result.Jobs, nil
}

// deduplicateByLatestAttempt keeps only the highest-attempt result for each job name.
func deduplicateByLatestAttempt(jobs []apiJob) []jobInfo {
	latest := make(map[string]apiJob, len(jobs))
	for _, rj := range jobs {
		if existing, ok := latest[rj.Name]; !ok || rj.RunAttempt > existing.RunAttempt {
			latest[rj.Name] = rj
		}
	}
	out := make([]jobInfo, 0, len(latest))
	for _, rj := range latest {
		out = append(out, jobInfo{
			Job: Job{
				DatabaseID: rj.ID,
				Name:       rj.Name,
				Status:     rj.Status,
				Conclusion: rj.Conclusion,
				Steps:      stepsFromAPI(rj.Steps),
			},
			Attempt: rj.RunAttempt,
		})
	}
	return out
}

func stepsFromAPI(steps []apiStep) []Step {
	out := make([]Step, len(steps))
	for i, s := range steps {
		out[i] = s.Step
		out[i].StartedAt = s.StartedAt
	}
	return out
}

// fetchJobsFromRunView falls back to gh run view, which returns only the latest
// attempt's jobs and carries no attempt metadata.
func fetchJobsFromRunView(runID string) ([]jobInfo, error) {
	out, err := Executor.Run("run", "view", runID, "--json", "jobs")
	if err != nil {
		return nil, err
	}
	var result struct {
		Jobs []Job `json:"jobs"`
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		return nil, fmt.Errorf("parsing jobs JSON: %w", err)
	}
	infos := make([]jobInfo, len(result.Jobs))
	for i, j := range result.Jobs {
		infos[i] = jobInfo{Job: j}
	}
	return infos, nil
}

// segmentByStep extracts the log section for a specific step.
//
// GitHub Actions wraps only a step's command echo and shell line inside the
// "##[group]Run <step>" header; the step's real stdout/stderr is emitted at
// top level after the matching ##[endgroup]. Capturing therefore runs from
// the matched header until the next sibling step's header, not the first
// ##[endgroup]. Sibling headers are recognised by matching their label
// against allSteps; group markers with non-matching labels are nested groups
// (e.g. composite actions) whose content belongs to the current step.
//
// Falls back to the full log when the step's header is not found.
func segmentByStep(log, stepName string, allSteps []Step) string {
	const groupPrefix = "##[group]"
	const endGroup = "##[endgroup]"

	target := strings.ToLower(strings.TrimSpace(stepName))
	boundaries := make(map[string]bool, len(allSteps))
	for _, s := range allSteps {
		if n := strings.ToLower(strings.TrimSpace(s.Name)); n != "" && n != target {
			boundaries[n] = true
		}
	}

	var capturing bool
	var b strings.Builder

	for line := range strings.SplitSeq(log, "\n") {
		if strings.HasPrefix(line, groupPrefix) {
			label := strings.ToLower(strings.TrimSpace(line[len(groupPrefix):]))
			if !capturing {
				if label == target {
					capturing = true
				}
				continue
			}
			if boundaries[label] {
				break // next sibling step — stop
			}
			continue // nested group marker — skip marker, keep its content
		}
		if line == endGroup {
			continue // skip every endgroup marker; output follows them
		}
		if capturing {
			// post-job cleanup runs after every step; it is never step output.
			if strings.TrimSpace(line) == "Post job cleanup." {
				break
			}
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(line)
		}
	}

	if b.Len() == 0 {
		return log // step header not found — fall back to full log
	}
	return b.String()
}

// logPair holds both the cleaned log (for parsers) and raw log (timestamps preserved).
type logPair struct {
	clean   string // timestamps stripped
	raw     string // timestamps preserved, tab-prefixes stripped
	runView string // gh run view --log output with job\tstep\t prefixes; empty for REST logs
}

// fetchJobLog retrieves the raw log for a specific job, trying the REST API
// first (faster, cleaner output) then falling back to gh run view --log.
func fetchJobLog(_ context.Context, jobID, runID int64) (logPair, error) {
	// Try REST API: GET /repos/{owner}/{repo}/actions/jobs/{job_id}/logs
	// Returns plain text — no tab-prefixed formatting, but still has timestamps.
	// gh refuses logs containing escape sequences without the flag; gh < 2.97 rejects the flag and falls through to run view
	log, err := Executor.Run("api", "repos/{owner}/{repo}/actions/jobs/"+strconv.FormatInt(jobID, 10)+"/logs",
		"--allow-escape-sequences")
	if err == nil {
		log = logutil.StripANSI(log)
		return logPair{clean: logutil.StripTimestamps(log), raw: log}, nil
	}

	// Fallback: gh run view --log --job (slower, adds job\tstep\t prefixes).
	idStr := strconv.FormatInt(runID, 10)
	log, err = Executor.Run("run", "view", idStr, "--log", "--job", strconv.FormatInt(jobID, 10))
	if err != nil {
		return logPair{}, fmt.Errorf("fetching log: %w", err)
	}

	// Strip ANSI, then tab-delimited prefixes; preserve timestamps in raw version.
	log = logutil.StripANSI(log)
	return logPair{clean: stripLogPrefixes(log), raw: stripTabPrefixesOnly(log), runView: log}, nil
}

// stripLogPrefixes removes job\tstep\t prefixes and GitHub Actions timestamps
// from gh run view --log output.
func stripLogPrefixes(log string) string {
	var b strings.Builder
	b.Grow(len(log))

	for line := range strings.SplitSeq(log, "\n") {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}

		_, after, ok := strings.Cut(line, "\t")
		if !ok {
			b.WriteString(logutil.StripTimestamp(line))
			continue
		}
		rest := after
		_, after, ok = strings.Cut(rest, "\t")
		if !ok {
			b.WriteString(logutil.StripTimestamp(line))
			continue
		}
		b.WriteString(logutil.StripTimestamp(after))
	}

	return b.String()
}

// stripTabPrefixesOnly removes job\tstep\t prefixes from gh run view --log
// output but preserves timestamps.
func stripTabPrefixesOnly(log string) string {
	var b strings.Builder
	b.Grow(len(log))

	for line := range strings.SplitSeq(log, "\n") {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}

		_, after, ok := strings.Cut(line, "\t")
		if !ok {
			b.WriteString(line)
			continue
		}
		rest := after
		_, after, ok = strings.Cut(rest, "\t")
		if !ok {
			b.WriteString(line)
			continue
		}
		b.WriteString(strings.TrimPrefix(after, "\ufeff"))
	}

	return b.String()
}
