// Copyright (C) 2026 StackGen, Inc. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/stackgenhq/chinit/pkg/chinit/domain/fail"
	"github.com/stackgenhq/chinit/pkg/chinit/domain/model"
)

// FatalError aliases fail.FatalError, Fatal and IsFatal wrap errors
// into it (the leaf package the host-ops adapters also classify
// through); the aliases keep the engine's call sites short.
type FatalError = fail.FatalError

// Fatal wraps err as a FatalError (see fail.Fatal).
func Fatal(err error) error { return fail.Fatal(err) }

// IsFatal reports whether err is a FatalError (see fail.IsFatal).
func IsFatal(err error) bool { return fail.IsFatal(err) }

// Policy is one step's retry contract. Zero values mean "sane default";
// only the knobs a step actually needs are set.
type Policy struct {
	// Attempts is the max tries (0 → 1). Duration-bounded steps (the
	// claim sweep) set Attempts high and rely on Deadline.
	Attempts int
	// BaseDelay is the first retry delay; each subsequent delay grows by
	// Factor (0 → 2) up to MaxDelay (0 → 30s). Jitter spreads herd
	// restarts across an ASG.
	BaseDelay time.Duration
	MaxDelay  time.Duration
	Factor    float64
	// Deadline bounds the WHOLE operation including waits (0 → none).
	// Steps that must finish within a known window (the 2-minute spot
	// drain; the one-lease-window claim) set this.
	Deadline time.Duration
	// Sleep abstracts waiting so tests inject a fake clock. nil →
	// time.Sleep.
	Sleep func(d time.Duration)
}

func (p Policy) withDefaults() Policy {
	if p.Attempts == 0 {
		p.Attempts = 1
	}
	if p.BaseDelay == 0 {
		p.BaseDelay = 2 * time.Second
	}
	if p.MaxDelay == 0 {
		p.MaxDelay = 30 * time.Second
	}
	if p.Factor == 0 {
		p.Factor = 2
	}
	if p.Sleep == nil {
		p.Sleep = time.Sleep
	}
	return p
}

// retryable decides whether to try again. Fatal errors never retry; nil
// context is fine; everything else retries until the policy exhausts.
func retryable(err error) bool { return err != nil && !IsFatal(err) }

// Do runs op under the policy: classification, backoff with jitter,
// deadline enforcement. The op receives the remaining-deadline context so
// long operations (S3 fetch, IMDS probe) abort instead of overrunning.
func Do(ctx context.Context, p Policy, op func(ctx context.Context) error) error {
	p = p.withDefaults()

	// The deadline window spans ALL attempts: p.Deadline bounds the
	// whole operation (attempts, sleeps and all). start is the clock the
	// remaining-window arithmetic below uses.
	start := time.Now()
	ctx, cancel := p.windowContext(ctx)
	defer cancel()

	var lastErr error
	for attempt := 1; attempt <= p.Attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return closedWindowError(attempt, lastErr, err)
		}

		lastErr = op(ctx)
		if lastErr == nil {
			return nil
		}
		if !retryable(lastErr) {
			return lastErr
		}
		if attempt == p.Attempts {
			break
		}

		delay := backoff(p, attempt)
		if p.Deadline > 0 {
			if remaining := p.Deadline - time.Since(start); remaining <= delay {
				// No window left for another attempt: fail now
				// instead of sleeping past the deadline.
				return fmt.Errorf("retry window exhausted after attempt %d: %w", attempt, lastErr)
			}
		}
		p.Sleep(delay)
	}
	if lastErr == nil {
		lastErr = errors.New("retry policy exhausted")
	}
	return fmt.Errorf("after %d attempts: %w", p.Attempts, lastErr)
}

// windowContext bounds ctx by the policy's Deadline, armed once so the
// window spans every attempt and sleep. Without a Deadline it returns
// ctx unchanged with a no-op cancel.
func (p Policy) windowContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if p.Deadline <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, p.Deadline)
}

// closedWindowError reports a context that closed before attempt ran.
// After at least one failed attempt (a backoff sleep overran the window)
// it is the same window exhaustion the pre-sleep check reports, carrying
// the op's last error; before the first attempt nothing ran, so the
// context error is the cause.
func closedWindowError(attempt int, lastErr, ctxErr error) error {
	if lastErr != nil && errors.Is(ctxErr, context.DeadlineExceeded) {
		return fmt.Errorf("retry window exhausted after attempt %d: %w", attempt-1, lastErr)
	}
	return fmt.Errorf("retry deadline exceeded before attempt %d: %w", attempt, ctxErr)
}

// backoff computes the attempt's delay: BaseDelay * Factor^(attempt-1),
// capped at MaxDelay, plus up to 20% jitter.
func backoff(p Policy, attempt int) time.Duration {
	d := p.BaseDelay
	for i := 1; i < attempt; i++ {
		d = time.Duration(float64(d) * p.Factor)
		if d >= p.MaxDelay {
			return p.MaxDelay
		}
	}
	if d > p.MaxDelay {
		d = p.MaxDelay
	}
	// Jitter: 0.9x..1.1x. A fleet rebooting together must not stampede
	// the metadata service or the lease table in lockstep.
	jitter := 0.9 + 0.2*rand.Float64()
	return time.Duration(float64(d) * jitter)
}

// Clock abstracts time for the engine (step timestamps, durations). The
// default is the wall clock; tests run the pipeline instantly.
type Clock interface {
	Now() time.Time
	Since(t time.Time) time.Duration
}

type wallClock struct{}

func (wallClock) Now() time.Time                  { return time.Now() }
func (wallClock) Since(t time.Time) time.Duration { return time.Since(t) }

// NewWallClock returns the production clock.
func NewWallClock() Clock { return wallClock{} }

// Criticality preserves the bash script's `set -e` vs `|| echo WARNING`
// split as a first-class property of each step.
type Criticality int

const (
	// Critical: failure stops the boot (exit non-zero) so the ASG
	// replaces the node. Disks, secrets, render, start.
	Critical Criticality = iota
	// BestEffort: failure logs a loud WARNING and the boot continues —
	// a reader booting while a peer is down must still join.
	BestEffort
)

func (c Criticality) String() string {
	if c == BestEffort {
		return "best-effort"
	}
	return "critical"
}

// Step is one convergent boot operation. Steps probe real state before
// acting (idempotent), so a re-run resumes.
type Step interface {
	// Name is the step identity in the state file and [TIMING] output.
	Name() string
	// Criticality declares the failure semantics.
	Criticality() Criticality
	// Policy is the retry contract for the step's operations.
	Policy() Policy
	// Run executes the step once (retries wrap it).
	Run(ctx context.Context) error
}

// StepFunc adapts a function to Step. Most steps are closures over the
// spec, provider and host; the struct form is reserved for steps that
// need their own state.
func StepFunc(name string, crit Criticality, policy Policy, run func(ctx context.Context) error) Step {
	return stepFunc{name: name, crit: crit, policy: policy, run: run}
}

type stepFunc struct {
	name   string
	crit   Criticality
	policy Policy
	run    func(ctx context.Context) error
}

func (s stepFunc) Name() string                  { return s.name }
func (s stepFunc) Criticality() Criticality      { return s.crit }
func (s stepFunc) Policy() Policy                { return s.policy }
func (s stepFunc) Run(ctx context.Context) error { return s.run(ctx) }

// ParallelGroup is a Step that runs its children CONCURRENTLY and
// completes when every child has (the barrier). It exists because the
// boot's wall-clock poles are IO-bound and INDEPENDENT: the ordinal
// claim sweep (settle_identity) can legally wait out a predecessor's
// lease for many minutes while the bundle fetch, EBS attach and OS
// tuning all run — serializing them pays the sum instead of the max.
//
// Criticality semantics inside a group:
// - ANY Critical child failing fails the group Criticalally and
// cancels the group's remaining children (a failed disk mount
// must not leave the node half-converged while TLS writes files).
// - A BestEffort child failing alone is recorded and the group
// succeeds — the same log-and-continue contract a standalone
// BestEffort step has. BestEffort children are NOT cancel-safe
// to skip: their work (monitoring, units) is orthogonal, and the
// serial engine never skipped them on a sibling's failure either.
//
// Each child runs under ITS OWN retry Policy (the group adds no retry
// of its own), and state recording is per-child (a resume skips only
// the children that completed — the group re-runs the rest).
type ParallelGroup struct {
	Children []Step
}

// Name reports the group's phase name ("phase: a|b|c" — the [TIMING]
// line and state file carry it; children keep their own names).
func (g ParallelGroup) Name() string {
	names := make([]string, 0, len(g.Children))
	for _, c := range g.Children {
		names = append(names, c.Name())
	}
	return "phase: " + strings.Join(names, "|")
}

// Criticality answers Critical when ANY child is Critical (a Critical
// child's failure must abort the boot, so the group must be able to
// convey it — see runGroup).
func (g ParallelGroup) Criticality() Criticality {
	for _, c := range g.Children {
		if c.Criticality() == Critical {
			return Critical
		}
	}
	return BestEffort
}

// Policy answers the default single-attempt policy: the group itself
// is a barrier, not an operation — retries belong to each child.
func (g ParallelGroup) Policy() Policy { return Policy{Attempts: 1} }

// Run is unreachable through the engine (the engine dispatches groups
// via the type assertion, never calling Run) but satisfies the Step
// interface so a group can nest inside steps slices and dry-run plans.
func (g ParallelGroup) Run(ctx context.Context) error {
	for _, c := range g.Children {
		if err := c.Run(ctx); err != nil {
			return err
		}
	}
	return nil
}

// Engine runs the ordered pipeline with state tracking, retries and the
// [TIMING] summary.
type Engine struct {
	clock Clock
	// stateStore persists step results; nil → in-memory only (tests).
	stateStore StateStore
	// snapshot, when set, is persisted with the state so the job
	// subcommands reload the settled identity (nil → nothing extra
	// is written; unit tests exercise the engine without identity).
	snapshot *bootIdentity
	// specHash invalidates prior step results: a run against a NEW
	// bundle hash re-runs every step (re-render), a re-run against the
	// SAME hash resumes (skips done steps).
	specHash string
	// refresh is set by the refresh path: identity is restored from the
	// state file instead of re-derived (a re-claimed identity would
	// renumber the node mid-flight — but note the engine itself does not
	// act on this flag; the Boot pipeline branches on Boot.Refresh), and
	// every step re-executes instead of resuming past done steps.
	refresh bool
	// shared is the ONE in-memory state object the run and the
	// identity persister both mutate. Without it the persister's
	// Load+Save races the run's Load-at-start+Save-per-step: the
	// run's stale copy (loaded BEFORE settle_identity) overwrites
	// the persisted identity on the very next step record — the
	// live chinit-cutover (schema-sync found "no settled
	// identity" in a state.json whose node-env proved the settle
	// had run).
	shared *modelState
}

// VolumesPersister returns a closure the boot's track_own_volumes
// step calls with this node's own volume IDs: they merge into the
// shared state and save immediately, the same contract as the
// identity persister (a later crash must not lose them). No-op when
// the engine has no store (unit tests).
func (e *Engine) VolumesPersister() func([]string) {
	if e.stateStore == nil {
		return nil
	}
	return func(ids []string) {
		state := e.writableState()
		state.TrackedVolumes = ids
		e.saveState(state)
	}
}

// StateStore persists the boot state file.
type StateStore interface {
	Load() (*modelState, error)
	Save(st *modelState) error
}

// NewEngine builds an engine. nil clock/store use the defaults.
func NewEngine(clock Clock, store StateStore) *Engine {
	if clock == nil {
		clock = NewWallClock()
	}
	return &Engine{clock: clock, stateStore: store}
}

// WithRefresh switches the run to refresh semantics: every step re-executes
// (no resume-skip), the settle_identity step re-uses the persisted identity
// instead of re-claiming leases, and keeper raft state is preserved. The
// engine still records results (refresh outcomes are observable in the state
// file and [TIMING] output, and a fatal refresh failure leaves the node loud
// rather than silently half-applied).
func (e *Engine) WithRefresh(refresh bool) *Engine {
	e.refresh = refresh
	return e
}

// WithIdentity pins the settled-identity snapshot and the spec hash the
// run executes against (the boot sets both after the identity step; the
// state file carries them for the job subcommands and for resume
// invalidation).
func (e *Engine) WithIdentity(identity *model.NodeIdentity, cloud, specHash string) *Engine {
	if identity != nil {
		e.snapshot = toBootIdentity(identity, cloud)
	}
	e.specHash = specHash
	return e
}

// IdentityPersister returns a closure the boot's settle step calls the
// moment identity is settled: it merges the snapshot into the loaded
// state and saves immediately (a later crash must not lose it, and the
// job subcommands read the identity from the state file). No-op when
// the engine has no store (unit tests).
func (e *Engine) IdentityPersister(cloud string) func(model.NodeIdentity) {
	if e.stateStore == nil {
		return nil
	}
	return func(identity model.NodeIdentity) {
		// Mutate the SHARED state (the run's copy), then save: the
		// run's next per-step Save must carry the identity, not
		// clobber it. A nil shared state (persister called outside
		// a run) falls back to a fresh load.
		state := e.writableState()
		state.Identity = toBootIdentity(&identity, cloud)
		e.saveState(state)
	}
}

// writableState resolves the ONE in-memory state object the run and
// the persisters mutate: the run's shared copy when a run is active,
// a fresh load otherwise (persister called outside a run), an empty
// state when nothing loads (first boot).
func (e *Engine) writableState() *modelState {
	if e.shared != nil {
		return e.shared
	}
	if loaded, err := e.stateStore.Load(); err == nil && loaded != nil {
		return loaded
	}
	return &modelState{}
}

// saveState persists the persister's mutation, carrying the current
// spec hash so resume invalidation survives the snapshot.
func (e *Engine) saveState(state *modelState) {
	if e.specHash != "" {
		state.SpecHash = e.specHash
	}
	_ = e.stateStore.Save(state)
}

// toBootIdentity maps the domain identity onto the storage shape.
func toBootIdentity(identity *model.NodeIdentity, cloud string) *bootIdentity {
	return &bootIdentity{
		Role:        string(identity.Role),
		Hostname:    identity.Hostname,
		InstanceID:  identity.InstanceID,
		PrivateIP:   identity.PrivateIP,
		Region:      identity.Region,
		ClusterName: identity.ClusterName,
		DNSZone:     identity.DNSZone,
		CRName:      identity.CRName,
		CROrdinal:   identity.CROrdinal,
		ZoneID:      identity.ZoneID,
		LeaseTable:  identity.LeaseTable,
		Cloud:       cloud,
	}
}

// RunResult is the pipeline outcome: every step's status and whether the
// boot overall succeeded.
type RunResult struct {
	Steps      []StepOutcome
	Fatality   error // the Critical failure, if any
	StartedAt  time.Time
	FinishedAt time.Time
}

// StepOutcome is one step's engine-level result.
type StepOutcome struct {
	Name      string
	Crit      Criticality
	StartedAt time.Time
	Duration  time.Duration
	Err       error
	Skipped   bool
}

// Failed reports whether the step failed (BestEffort failures included:
// the summary must surface them even though the boot continued).
func (o StepOutcome) Failed() bool { return o.Err != nil }

// Run executes the steps in order, honoring: resume (skip steps the
// state file records done), retries (each step's Policy), criticality
// (stop or continue), and the fatal-error short-circuit. A Critical
// failure aborts remaining steps; a BestEffort failure continues.
// A ParallelGroup runs its children concurrently (errgroup) with the
// same resume/criticality semantics per child.
func (e *Engine) Run(ctx context.Context, steps []Step) RunResult {
	res := RunResult{
		Steps:     make([]StepOutcome, 0, len(steps)),
		StartedAt: e.clock.Now(),
	}

	var state *modelState
	if e.stateStore != nil {
		if loaded, err := e.stateStore.Load(); err == nil && loaded != nil {
			state = loaded
		}
	}
	if state == nil {
		state = &modelState{}
	}
	// The identity persister and this run share ONE state object so
	// their Save calls cannot clobber each other (see Engine.shared).
	e.shared = state

	// Spec-hash invalidation: a step recorded done under a DIFFERENT
	// bundle hash is stale (the configs it installed are not what the
	// current release vouches for) — wipe the records and re-run.
	if e.specHash != "" && state.SpecHash != "" && state.SpecHash != e.specHash {
		state.Steps = nil
	}
	if e.refresh {
		state.Steps = nil
	}
	if e.snapshot != nil {
		state.Identity = e.snapshot
	}
	if e.specHash != "" {
		state.SpecHash = e.specHash
	}

	// record is the ONE state-mutation path for the run AND the
	// parallel groups (the mutex makes concurrent child recording
	// safe; the store save stays caller-owned to keep the ordering
	// observable in tests).
	record := func(r stepRecord) {
		state.mu.Lock()
		defer state.mu.Unlock()
		state.recordStep(r)
	}

	aborted := false
	for _, st := range steps {
		if aborted {
			break
		}
		if group, ok := st.(ParallelGroup); ok {
			outcomes := e.runGroup(ctx, group, state, record)
			// The FIRST Critical failure in child order is the
			// fatality (deterministic: outcomes are indexed by
			// child). A cancelled sibling's ctx error is plain
			// (Do wraps it "retry window exhausted") — it must not
			// overwrite the FatalError that identifies the failed
			// step for FatalityStep/triage.
			for _, o := range outcomes {
				if o.Err != nil && o.Crit == Critical && res.Fatality == nil {
					res.Fatality = o.Err
				}
			}
			if res.Fatality != nil {
				aborted = true
			}
			res.Steps = append(res.Steps, outcomes...)
			if aborted {
				if e.stateStore != nil {
					_ = e.stateStore.Save(state)
				}
				res.FinishedAt = e.clock.Now()
				return res
			}
			if e.stateStore != nil {
				_ = e.stateStore.Save(state)
			}
			continue
		}
		outcome := StepOutcome{Name: st.Name(), Crit: st.Criticality()}

		// Resume: a step recorded done (and not superseded by a newer
		// spec hash — the caller re-runs deliberately when it wants
		// re-execution, e.g. a new bundle hash) is skipped. Refresh mode
		// always re-executes: the point of a refresh is to converge the
		// node onto the CURRENT spec/bundle even when nothing else
		// changed since the last boot.
		if !e.refresh {
			state.mu.Lock()
			prior := state.findStep(st.Name())
			state.mu.Unlock()
			if prior != nil && prior.Status == "done" {
				outcome.Skipped = true
				res.Steps = append(res.Steps, outcome)
				continue
			}
		}

		start := e.clock.Now()
		err := Do(ctx, st.Policy(), st.Run)
		outcome.StartedAt = start
		outcome.Duration = e.clock.Since(start)
		outcome.Err = err

		// Record: done / failed. Fatal errors annotate the step name.
		var fe *FatalError
		if errors.As(err, &fe) {
			fe.Step = st.Name()
		}
		record(stepRecord{
			Name:       st.Name(),
			Status:     statusOf(err),
			DurationMs: outcome.Duration.Milliseconds(),
			StartedAt:  start.UTC().Format(time.RFC3339),
		})
		if err != nil && e.stateStore != nil {
			// Persist even on failure: the next run must know what
			// succeeded, and triage wants the step timeline.
			_ = e.stateStore.Save(state)
		}
		res.Steps = append(res.Steps, outcome)

		if err != nil {
			if st.Criticality() == Critical {
				res.Fatality = err
				// Persist the final state before exiting.
				if e.stateStore != nil {
					_ = e.stateStore.Save(state)
				}
				res.FinishedAt = e.clock.Now()
				return res
			}
			// BestEffort: log-and-continue is the caller's job; the
			// outcome is in the result for the summary.
		}
	}

	if e.stateStore != nil {
		_ = e.stateStore.Save(state)
	}
	res.FinishedAt = e.clock.Now()
	return res
}

// runGroup runs a ParallelGroup's children concurrently (errgroup,
// one goroutine per child, unbounded: the group is sized by the boot
// pipeline, not user input). Semantics mirror the serial loop per
// child: resume-skip, the child's own Policy, per-child state
// recording — with two group-level rules (see ParallelGroup's doc):
// the FIRST Critical child failure cancels the siblings and fails
// the group; BestEffort failures record and continue.
func (e *Engine) runGroup(ctx context.Context, group ParallelGroup, state *modelState, record func(stepRecord)) []StepOutcome {
	g, gctx := errgroup.WithContext(ctx)
	outcomes := make([]StepOutcome, len(group.Children))

	for i, child := range group.Children {
		outcomes[i] = StepOutcome{Name: child.Name(), Crit: child.Criticality()}

		// Resume per child, under the same state lock as the serial
		// path (the findStep read races nothing: children of one
		// group have distinct names, and the serial path is not
		// running concurrently).
		state.mu.Lock()
		prior := state.findStep(child.Name())
		state.mu.Unlock()
		if !e.refresh && prior != nil && prior.Status == "done" {
			outcomes[i].Skipped = true
			continue
		}

		g.Go(func() error {
			start := e.clock.Now()
			err := Do(gctx, child.Policy(), child.Run)
			outcomes[i].StartedAt = start
			outcomes[i].Duration = e.clock.Since(start)
			outcomes[i].Err = err

			var fe *FatalError
			if errors.As(err, &fe) {
				fe.Step = child.Name()
			}
			record(stepRecord{
				Name:       child.Name(),
				Status:     statusOf(err),
				DurationMs: outcomes[i].Duration.Milliseconds(),
				StartedAt:  start.UTC().Format(time.RFC3339),
			})

			// errgroup's contract: the first non-nil return cancels
			// gctx (the siblings' in-flight work aborts through their
			// contexts) and becomes Wait's error. BestEffort failures
			// are recorded in outcomes and swallowed here — the group
			// continues exactly as the serial loop would.
			if err != nil && child.Criticality() == Critical {
				return err
			}
			return nil
		})
	}
	_ = g.Wait()
	return outcomes
}

// Since is the Clock's duration helper.
func (e *Engine) Since(t time.Time) time.Duration { return e.clock.Now().Sub(t) }

func statusOf(err error) string {
	if err == nil {
		return "done"
	}
	return "failed"
}

// modelState / stepRecord are the engine's storage view of the state
// file (kept separate from the model types so the engine owns resume
// semantics and the model stays a plain data description).
type modelState struct {
	// mu guards Steps (and the identity write) across the parallel
	// groups' concurrent child recording. The zero value is ready;
	// JSON marshaling copies field-by-field (Load/Save happen outside
	// any group's lifetime).
	mu sync.Mutex `json:"-"`
	// Identity is the settled snapshot (claimed/derived hostname, CR
	// name, lease, zone) — the recurring-job subcommands reload it
	// instead of re-deriving (the node-env contract, typed).
	Identity *bootIdentity `json:"identity,omitempty"`
	// SpecHash is the config bundle SHA the steps ran against; a new
	// hash invalidates prior results so the pipeline re-renders.
	SpecHash string `json:"spec_hash,omitempty"`
	// TrackedVolumes are this node's own non-root volume IDs recorded
	// at boot (the track_own_volumes step): the shutdown volume-release
	// path's fallback list when live discovery cannot reach the cloud
	// API mid-teardown.
	TrackedVolumes []string     `json:"tracked_volumes,omitempty"`
	Steps          []stepRecord `json:"steps"`
}

// bootIdentity is the persisted subset of model.NodeIdentity (kept
// local to the engine so the storage shape evolves independently of the
// domain type).
type bootIdentity struct {
	Role        string `json:"role"`
	Hostname    string `json:"hostname"`
	InstanceID  string `json:"instance_id"`
	PrivateIP   string `json:"private_ip"`
	Region      string `json:"region"`
	ClusterName string `json:"cluster_name"`
	DNSZone     string `json:"dns_zone"`
	CRName      string `json:"cr_name,omitempty"`
	CROrdinal   int    `json:"cr_ordinal"`
	ZoneID      string `json:"zone_id,omitempty"`
	LeaseTable  string `json:"lease_table,omitempty"`
	Cloud       string `json:"cloud,omitempty"`
}

type stepRecord struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	DurationMs int64  `json:"duration_ms"`
	StartedAt  string `json:"started_at"`
}

func (m *modelState) findStep(name string) *stepRecord {
	for i := range m.Steps {
		if m.Steps[i].Name == name {
			return &m.Steps[i]
		}
	}
	return nil
}

func (m *modelState) recordStep(r stepRecord) {
	if prior := m.findStep(r.Name); prior != nil {
		*prior = r
		return
	}
	m.Steps = append(m.Steps, r)
}

// FormatTimingSummary prints the [TIMING] block the bash script printed
// (dashboards grep the format; chinit keeps it byte-compatible in shape).
func FormatTimingSummary(w io.Writer, res RunResult) {
	total := time.Duration(0)
	for _, s := range res.Steps {
		total += s.Duration
	}
	const sep = "============================================================================"
	_, _ = fmt.Fprintln(w, sep)
	_, _ = fmt.Fprintln(w, "[TIMING] CLOUD-INIT TIMING SUMMARY")
	_, _ = fmt.Fprintln(w, sep)
	for _, s := range res.Steps {
		if s.Skipped {
			_, _ = fmt.Fprintf(w, "[TIMING]   %-40s %5s (skipped: already done)\n", s.Name, "0s")
			continue
		}
		_, _ = fmt.Fprintf(w, "[TIMING]   %-40s %4ds\n", s.Name, int(s.Duration.Seconds()))
	}
	_, _ = fmt.Fprintln(w, sep)
	_, _ = fmt.Fprintf(w, "[TIMING] Total cloud-init time: %ds\n", int(total.Seconds()))
	_, _ = fmt.Fprintln(w, sep)
}

// DescribeFailures renders the failed steps (WARNING lines for
// BestEffort, ERROR for the Critical one) — the boot log's triage section.
func DescribeFailures(w io.Writer, res RunResult) {
	for _, s := range res.Steps {
		if s.Err == nil {
			continue
		}
		if res.Fatality != nil && s.Name == res.FatalityStep() {
			_, _ = fmt.Fprintf(w, "ERROR: critical step %s failed: %s — boot aborted\n", s.Name, s.Err)
			continue
		}
		_, _ = fmt.Fprintf(w, "WARNING: best-effort step %s failed: %s — boot continues\n", s.Name, s.Err)
	}
}

// FatalityStep returns the name of the step whose Critical failure aborted
// the run ("" when the run completed).
func (r RunResult) FatalityStep() string {
	var fe *FatalError
	if errors.As(r.Fatality, &fe) && fe.Step != "" {
		return fe.Step
	}
	return ""
}

var _ = strings.TrimSpace
