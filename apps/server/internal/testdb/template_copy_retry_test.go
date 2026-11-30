package testdb

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// TestIsTemplateRaceError classifies the failures cloneFromTemplateWithRetry
// may retry: the template database vanished between the completeness check and
// the copy (3D000), or the clone carried another migration set's fingerprint
// (issue #1565). Everything else must be surfaced immediately.
func TestIsTemplateRaceError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil", err: nil, want: false},
		{name: "template dropped", err: pgErr("3D000", `database "go_test_template" does not exist`), want: true},
		{name: "wrapped template dropped", err: errors.Join(errors.New("create test db"), pgErr("3D000", "does not exist")), want: true},
		{name: "schema mismatch", err: errTemplateSchemaMismatch, want: true},
		{name: "wrapped schema mismatch", err: errors.Join(errors.New("copy"), errTemplateSchemaMismatch), want: true},
		{name: "undefined table is not a copy race", err: pgErr("42P01", `relation "kb.orgs" does not exist`), want: false},
		{name: "permission denied", err: pgErr("42501", "permission denied for database postgres"), want: false},
		{name: "plain error", err: errors.New("boom"), want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTemplateRaceError(tc.err); got != tc.want {
				t.Fatalf("isTemplateRaceError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// templateCloneRecorder drives cloneFromTemplateWithRetry with observable fakes
// so the retry policy can be asserted without Postgres.
type templateCloneRecorder struct {
	cloneCalls   int
	verifyCalls  int
	discardCalls int
	repairCalls  int

	cloneErrs  []error
	verifyErrs []error
	repairErr  error
	// order records the steps in the sequence they ran, so a test can assert
	// the discard/repair happen between attempts, not after the last one.
	order []string
}

func (r *templateCloneRecorder) hooks() templateCloneHooks {
	return templateCloneHooks{
		clone: func() error {
			r.cloneCalls++
			r.order = append(r.order, "clone")
			if r.cloneCalls <= len(r.cloneErrs) {
				if err := r.cloneErrs[r.cloneCalls-1]; err != nil {
					return err
				}
			}
			return nil
		},
		verify: func() error {
			r.verifyCalls++
			r.order = append(r.order, "verify")
			if r.verifyCalls <= len(r.verifyErrs) {
				return r.verifyErrs[r.verifyCalls-1]
			}
			return nil
		},
		discard: func() {
			r.discardCalls++
			r.order = append(r.order, "discard")
		},
		repair: func() error {
			r.repairCalls++
			r.order = append(r.order, "repair")
			return r.repairErr
		},
	}
}

// TestCloneFromTemplateWithRetryRetriesMissingTemplate is the regression guard
// for the first symptom in #1565: a copy that hit a rebuild saw the template
// dropped (3D000). It must repair the template and copy again instead of
// failing the test.
func TestCloneFromTemplateWithRetryRetriesMissingTemplate(t *testing.T) {
	rec := &templateCloneRecorder{
		cloneErrs: []error{pgErr("3D000", `database "go_test_template" does not exist`)},
	}

	if err := cloneFromTemplateWithRetry(context.Background(), rec.hooks()); err != nil {
		t.Fatalf("retry should have succeeded on the second attempt, got %v", err)
	}
	if rec.cloneCalls != 2 {
		t.Fatalf("clone calls = %d, want 2", rec.cloneCalls)
	}
	if rec.discardCalls != 1 || rec.repairCalls != 1 {
		t.Fatalf("discard/repair calls = %d/%d, want 1/1", rec.discardCalls, rec.repairCalls)
	}
	// A clone that never got created is discarded with DROP IF EXISTS, then the
	// template is repaired before the second copy.
	if got, want := strings.Join(rec.order, ","), "clone,discard,repair,clone,verify"; got != want {
		t.Fatalf("step order = %q, want %q", got, want)
	}
}

// TestCloneFromTemplateWithRetryRetriesFingerprintMismatch covers the second
// symptom in #1565: the copy succeeded but cloned a template another worktree
// rebuilt from a different migration set (the incomplete-schema case). The
// clone must be discarded and the template repaired for this migration set.
func TestCloneFromTemplateWithRetryRetriesFingerprintMismatch(t *testing.T) {
	rec := &templateCloneRecorder{
		verifyErrs: []error{errTemplateSchemaMismatch},
	}

	if err := cloneFromTemplateWithRetry(context.Background(), rec.hooks()); err != nil {
		t.Fatalf("retry should have succeeded on the second attempt, got %v", err)
	}
	if rec.cloneCalls != 2 || rec.verifyCalls != 2 {
		t.Fatalf("clone/verify calls = %d/%d, want 2/2", rec.cloneCalls, rec.verifyCalls)
	}
	if got, want := strings.Join(rec.order, ","), "clone,verify,discard,repair,clone,verify"; got != want {
		t.Fatalf("step order = %q, want %q", got, want)
	}
}

// TestCloneFromTemplateWithRetryDoesNotRetryRealErrors makes sure a failure a
// retry cannot fix (permissions, disk) is surfaced on the first attempt.
func TestCloneFromTemplateWithRetryDoesNotRetryRealErrors(t *testing.T) {
	rec := &templateCloneRecorder{
		cloneErrs: []error{pgErr("42501", "permission denied for database postgres")},
	}

	err := cloneFromTemplateWithRetry(context.Background(), rec.hooks())
	if err == nil {
		t.Fatal("want the permission error, got nil")
	}
	if !strings.Contains(err.Error(), "42501") {
		t.Fatalf("error = %v, want it to carry SQLSTATE 42501", err)
	}
	if rec.cloneCalls != 1 || rec.discardCalls != 0 || rec.repairCalls != 0 {
		t.Fatalf("clone/discard/repair calls = %d/%d/%d, want 1/0/0",
			rec.cloneCalls, rec.discardCalls, rec.repairCalls)
	}
}

// TestCloneFromTemplateWithRetryGivesUpLoudly bounds the retries: a template
// that is permanently out of reach (or permanently divergent) must fail with
// the attempt count instead of looping or returning a half-built clone.
func TestCloneFromTemplateWithRetryGivesUpLoudly(t *testing.T) {
	rec := &templateCloneRecorder{
		cloneErrs: []error{
			pgErr("3D000", "gone"),
			pgErr("3D000", "gone"),
			pgErr("3D000", "gone"),
			pgErr("3D000", "unreached"),
		},
	}

	err := cloneFromTemplateWithRetry(context.Background(), rec.hooks())
	if err == nil {
		t.Fatal("want an error after the attempts are exhausted, got nil")
	}
	if !strings.Contains(err.Error(), "after 3 attempt") {
		t.Fatalf("error = %v, want it to report the attempt count", err)
	}
	if rec.cloneCalls != templateCopyAttempts {
		t.Fatalf("clone calls = %d, want %d", rec.cloneCalls, templateCopyAttempts)
	}
	// One repair between each pair of attempts, never after the last one.
	if rec.repairCalls != templateCopyAttempts-1 || rec.discardCalls != templateCopyAttempts-1 {
		t.Fatalf("discard/repair calls = %d/%d, want %d/%d",
			rec.discardCalls, rec.repairCalls, templateCopyAttempts-1, templateCopyAttempts-1)
	}
}

// TestCloneFromTemplateWithRetrySurfacesRepairFailure makes a template that
// cannot be rebuilt (broken migrations, no privileges) fail with the repair
// error rather than a generic "copy failed".
func TestCloneFromTemplateWithRetrySurfacesRepairFailure(t *testing.T) {
	repairErr := errors.New("apply migrations to template: boom")
	rec := &templateCloneRecorder{
		cloneErrs: []error{pgErr("3D000", "gone")},
		repairErr: repairErr,
	}

	err := cloneFromTemplateWithRetry(context.Background(), rec.hooks())
	if err == nil {
		t.Fatal("want the repair failure, got nil")
	}
	if !errors.Is(err, repairErr) {
		t.Fatalf("error = %v, want it to wrap %v", err, repairErr)
	}
	if rec.cloneCalls != 1 {
		t.Fatalf("clone calls = %d, want 1 (no copy after a failed repair)", rec.cloneCalls)
	}
}

// TestCloneFromTemplateWithRetryStopsOnCancelledContext keeps a cancelled test
// run from sitting in the retry loop only to fail anyway.
func TestCloneFromTemplateWithRetryStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	rec := &templateCloneRecorder{
		cloneErrs: []error{pgErr("3D000", "gone")},
	}

	cancel()
	err := cloneFromTemplateWithRetry(ctx, rec.hooks())
	if err == nil {
		t.Fatal("want an error, got nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want it to wrap context.Canceled", err)
	}
	if rec.repairCalls != 0 {
		t.Fatalf("repair calls = %d, want 0 after cancellation", rec.repairCalls)
	}
}
