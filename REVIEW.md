# Code Review Policy

@CODING_STANDARDS.md

This file holds the code review policy for this repository.

## Review Priorities

Prioritize defects that threaten service correctness, availability, or security:

- **Blockers / Urgent:** data corruption or wrong vector shapes/dimensions, authentication or cryptography weaknesses, concurrency races and lifecycle/shutdown leaks, unbounded memory or mismatched HTTP deadlines, and missing regression tests for bug fixes.
- **Non-blocking:** clarity improvements that do not mask a defect.

## Required Evidence

- **Verification commands:** Every pull request must name the exact test and check commands run; asserting "tests pass" without the commands is insufficient.
- **Regression tests:** Bug fixes must include a test that fails without the fix, using `-race` for concurrent cache, queue, coalescer, or lifecycle paths.
- **Performance and micro-optimization PRs:** Require a benchmark that exists in the repository, run against the actual production function with A/B/A (or A/A) control runs showing an improvement wider than the measurement noise floor. Close duplicate implementations of an already-evaluated optimization with a link to the prior measurement.

## What Not to Flag

- Style-only edits, formatting preferences, and naming bikesheds.
- Issues already enforced by `golangci-lint`, `go vet`, or `govulncheck` in CI.
