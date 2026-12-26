package sync

import (
	"context"
	"errors"
	"fmt"
	stdsync "sync"
	"time"

	"github.com/nuxencs/seigo/internal/connections"
	"github.com/nuxencs/seigo/internal/id"
	"github.com/nuxencs/seigo/internal/inventory"
	"github.com/nuxencs/seigo/internal/logging"
	"github.com/nuxencs/seigo/internal/providers"
)

const (
	maximumConcurrentProviderRequests        = providers.MaximumConcurrentStateWrites
	maximumConcurrentPropagationDestinations = maximumConcurrentProviderRequests
)

type propagationAccess struct {
	connection connections.Connection
	account    connections.RemoteAccount
	endpoint   providers.Endpoint
}

type connectionAccess struct {
	connection connections.Connection
	endpoint   providers.Endpoint
}

type propagationMetrics struct {
	mu                  stdsync.Mutex
	sessionFetches      int
	sessionDuration     time.Duration
	writeOperations     int
	writeDuration       time.Duration
	activeRequests      int
	maximumConcurrent   int
	providerActiveSince time.Time
	providerActiveWall  time.Duration
}

type propagationRun struct {
	service   *Service
	operation string
	started   time.Time
	ctx       context.Context

	accessMu         stdsync.Mutex
	accountAccess    map[string]func() (propagationAccess, error)
	connectionAccess map[string]func() (connectionAccess, error)
	sessions         map[string]func() ([]providers.ActiveSession, error)
	prefetched       map[string]bool
	serverSlots      map[string]chan struct{}
	providerSlots    chan struct{}
	prefetches       stdsync.WaitGroup
	metrics          propagationMetrics
}

type propagationBatch struct {
	winner Observation
	items  []inventory.PlaybackItem
}

type propagationJob struct {
	winner      Observation
	destination inventory.PlaybackItem
}

func newPropagationRun(ctx context.Context, service *Service, operation string) *propagationRun {
	return &propagationRun{
		service: service, operation: operation, started: time.Now(), ctx: ctx,
		accountAccess:    make(map[string]func() (propagationAccess, error)),
		connectionAccess: make(map[string]func() (connectionAccess, error)),
		sessions:         make(map[string]func() ([]providers.ActiveSession, error)),
		prefetched:       make(map[string]bool),
		serverSlots:      make(map[string]chan struct{}), providerSlots: make(chan struct{}, maximumConcurrentProviderRequests),
	}
}

func (run *propagationRun) finish() {
	run.prefetches.Wait()
	run.metrics.mu.Lock()
	sessionFetches := run.metrics.sessionFetches
	sessionDuration := run.metrics.sessionDuration
	writeOperations := run.metrics.writeOperations
	writeDuration := run.metrics.writeDuration
	providerActiveWall := run.metrics.providerActiveWall
	maximumConcurrent := run.metrics.maximumConcurrent
	run.metrics.mu.Unlock()
	if sessionFetches == 0 && writeOperations == 0 {
		return
	}
	logger := logging.FromContext(run.ctx, run.service.logger)
	logger.Info().
		Str("operation", run.operation).
		Int64("duration_ms", time.Since(run.started).Milliseconds()).
		Int("active_session_fetches", sessionFetches).
		Int64("active_session_total_ms", sessionDuration.Milliseconds()).
		Int("provider_write_operations", writeOperations).
		Int64("provider_write_total_ms", writeDuration.Milliseconds()).
		Int64("provider_http_wall_ms", providerActiveWall.Milliseconds()).
		Int("provider_operation_max_concurrent", maximumConcurrent).
		Msg("playback propagation completed")
}

func (run *propagationRun) prefetchSessions(ctx context.Context, winner Observation, items []inventory.PlaybackItem) {
	for _, destination := range items {
		if destination.RemoteAccountID == winner.RemoteAccountID ||
			(destination.MatchStatus != inventory.MatchAutomatic && destination.MatchStatus != inventory.MatchManual) ||
			playbackEqual(destination.Playback, winner.Playback) || run.service.writePaused(destination.ID) ||
			!run.markSessionPrefetched(destination.ConnectionID) {
			continue
		}
		connectionID := destination.ConnectionID
		kind := destination.ProviderKind
		run.prefetches.Go(func() {
			_, _ = run.activeSessions(ctx, connectionID, kind)
		})
	}
}

func (run *propagationRun) markSessionPrefetched(connectionID string) bool {
	run.accessMu.Lock()
	defer run.accessMu.Unlock()
	if run.prefetched[connectionID] {
		return false
	}
	run.prefetched[connectionID] = true
	return true
}

func (run *propagationRun) propagateItems(ctx context.Context, winner Observation, items []inventory.PlaybackItem) (ReconcileReport, error) {
	run.prefetchSessions(ctx, winner, items)
	return run.propagateBatches(ctx, []propagationBatch{{winner: winner, items: items}})
}

func (run *propagationRun) propagateBatches(ctx context.Context, batches []propagationBatch) (ReconcileReport, error) {
	jobsList := make([]propagationJob, 0)
	for _, batch := range batches {
		for _, destination := range batch.items {
			if destination.RemoteAccountID == batch.winner.RemoteAccountID ||
				(destination.MatchStatus != inventory.MatchAutomatic && destination.MatchStatus != inventory.MatchManual) ||
				playbackEqual(destination.Playback, batch.winner.Playback) {
				continue
			}
			jobsList = append(jobsList, propagationJob{winner: batch.winner, destination: destination})
		}
	}
	if len(jobsList) == 0 {
		return ReconcileReport{}, nil
	}

	results := make([]ReconcileReport, len(jobsList))
	errorsByDestination := make([]error, len(jobsList))
	run.parallel(len(jobsList), func(index int) {
		job := jobsList[index]
		results[index], errorsByDestination[index] = run.propagateDestination(ctx, job.winner, job.destination)
	})

	report := ReconcileReport{}
	var firstErr error
	for index := range results {
		report.Writes += results[index].Writes
		report.Active += results[index].Active
		report.Failed += results[index].Failed
		report.Issues = append(report.Issues, results[index].Issues...)
		report.stale = append(report.stale, results[index].stale...)
		if firstErr == nil && errorsByDestination[index] != nil {
			firstErr = errorsByDestination[index]
		}
	}
	return report, firstErr
}

func (run *propagationRun) parallel(count int, operation func(int)) {
	jobs := make(chan int)
	workers := min(count, maximumConcurrentPropagationDestinations)
	var group stdsync.WaitGroup
	for range workers {
		group.Go(func() {
			for index := range jobs {
				operation(index)
			}
		})
	}
	for index := range count {
		jobs <- index
	}
	close(jobs)
	group.Wait()
}

// propagateDestination brings one destination to the winner's state. The
// write is framed by two reads of the destination:
//
// Before the write, the destination must still hold the state the decision
// was based on. If a person changed it in the meantime and no event or scan
// has shown that change yet, writing would replace an action that was never
// weighed against the winner. The destination is then left alone and its
// group is reported as stale, so the caller evaluates it again with the new
// state.
//
// After the write, the destination must hold the written state. A server can
// accept a request and not apply it. Only a confirmed write is recorded as
// succeeded; anything else is recorded as failed and is tried again by the
// next run, like a request that the server refused. A destination that keeps
// accepting changes without applying them is tried again after growing pauses.
func (run *propagationRun) propagateDestination(ctx context.Context, winner Observation, destination inventory.PlaybackItem) (ReconcileReport, error) {
	report := ReconcileReport{}
	key := id.Derive("propagation", winner.ID, destination.ID)
	state, err := run.service.repository.PropagationState(ctx, key)
	if err != nil || state == "succeeded" {
		return report, err
	}
	access, err := run.inventoryAccess(ctx, destination.RemoteAccountID)
	if err != nil {
		return propagationFailure(destination, err), nil
	}
	if access.account.SyncDirection == connections.SendOnly {
		return report, nil
	}
	now := run.service.now().UTC()
	if run.service.writePaused(destination.ID) {
		// The record keeps the group among the unfinished ones, so that a
		// later run comes back to it. One record is enough for the whole pause.
		if state == "" {
			if err := run.service.repository.SavePropagation(ctx, key, winner, destination.ID, "active", "Waiting to try again: the server did not apply the last changes", now, nil); err != nil {
				return report, err
			}
		}
		report.Active = 1
		return report, nil
	}
	sessions, err := run.activeSessions(ctx, access.connection.ID, access.connection.Kind)
	if err != nil {
		return propagationFailure(destination, fmt.Errorf("read active %s sessions: %w", access.connection.Kind, err)), nil
	}
	if activeSessionMatches(access.connection.Kind, sessions, access.account, destination.RemoteID) {
		if err := run.service.repository.SavePropagation(ctx, key, winner, destination.ID, "active", "Destination item is in an active session", now, nil); err != nil {
			return report, err
		}
		report.Active = 1
		return report, nil
	}
	fail := func(cause error, outbound *Observation) (ReconcileReport, error) {
		if saveErr := run.service.repository.SavePropagation(ctx, key, winner, destination.ID, "failed", cause.Error(), run.service.now().UTC(), outbound); saveErr != nil {
			return report, saveErr
		}
		return propagationFailure(destination, cause), nil
	}
	outbound := func(at time.Time) Observation {
		fingerprint := id.Derive("outbound-observation", key)
		return Observation{
			ID: id.Derive("observation", fingerprint), PersonID: winner.PersonID, CanonicalID: winner.CanonicalID,
			AccountItemID: destination.ID, RemoteAccountID: destination.RemoteAccountID, ProviderKind: destination.ProviderKind,
			EventKind: "outbound", Playback: winner.Playback, ObservedAt: at, ActionAt: at,
			TimeQuality: "outbound", ExplicitAction: false, Provenance: "propagated from observation " + winner.ID,
			Fingerprint: fingerprint,
		}
	}

	before, verdict, err := run.checkBeforeWrite(ctx, access, destination.RemoteID, destination.Playback, winner.Playback)
	switch verdict {
	case destinationUnreadable:
		return fail(err, nil)
	case destinationChanged:
		logger := logging.FromContext(ctx, run.service.logger)
		logger.Info().
			Str("connection_id", access.connection.ID).Str("provider", string(access.connection.Kind)).
			Str("expected", string(destination.Playback.Status)).Str("found", string(before.Status)).
			Msg("destination changed since it was last read; not overwriting it")
		if err := run.service.repository.SavePropagation(ctx, key, winner, destination.ID, "active", "Destination changed since it was last read", now, nil); err != nil {
			return report, err
		}
		report.stale = []inventory.PlaybackGroupKey{{PersonID: winner.PersonID, CanonicalID: winner.CanonicalID}}
		return report, nil
	case destinationAlreadyThere:
		if err := run.service.repository.SavePropagation(ctx, key, winner, destination.ID, "succeeded", "", now, nil); err != nil {
			return report, err
		}
		run.service.clearWritePause(destination.ID)
		run.recordConfirmation(ctx, outbound(now), before, key)
		return report, nil
	}

	err = run.providerRequest(ctx, access.connection.ID, false, func() error {
		return run.service.connections.WritePlaybackState(ctx, destination.RemoteAccountID, providers.StateWriteRequest{
			Endpoint: access.endpoint, AccountRemoteID: access.account.RemoteID, RemoteItemID: destination.RemoteID,
			PreviousStatus: destination.Playback.Status, Playback: winner.Playback,
		})
	})
	if errors.Is(err, connections.ErrAccountSendOnly) {
		return report, nil
	}
	if err != nil {
		return fail(err, nil)
	}
	written := outbound(run.service.now().UTC())
	after, err := run.checkAfterWrite(ctx, access, destination.RemoteID, before, winner.Playback, verdict == destinationUnchecked)
	if err != nil {
		if unapplied := (unappliedWriteError{}); errors.As(err, &unapplied) {
			attempts, wait := run.service.noteUnappliedWrite(destination.ID)
			logger := logging.FromContext(ctx, run.service.logger)
			logger.Warn().
				Str("connection_id", access.connection.ID).Str("provider", string(access.connection.Kind)).
				Str("written", describePlayback(unapplied.written)).Str("reported", describePlayback(unapplied.reported)).
				Int("unapplied_in_a_row", attempts).Str("next_attempt_after", wait.String()).
				Msg("server accepted a change without applying it")
		}
		// The request was sent, so the outbound record is kept: if the server
		// applies it late, the next read recognizes it as this write's echo.
		return fail(err, &written)
	}
	run.service.clearWritePause(destination.ID)
	if err := run.service.repository.SavePropagation(ctx, key, winner, destination.ID, "succeeded", "", written.ObservedAt, &written); err != nil {
		return report, err
	}
	if verdict != destinationUnchecked {
		run.recordConfirmation(ctx, written, after, key)
	}
	report.Writes = 1
	return report, nil
}

// destinationVerdict is what the read before a write found.
type destinationVerdict int

const (
	// destinationAsExpected: the destination holds the state the decision assumed.
	destinationAsExpected destinationVerdict = iota
	// destinationAlreadyThere: it already holds the state to be written.
	destinationAlreadyThere
	// destinationChanged: it holds a state that was not taken into account.
	destinationChanged
	// destinationUnreadable: it could not be read; the write is not attempted.
	destinationUnreadable
	// destinationUnchecked: the provider cannot read single items.
	destinationUnchecked
)

// checkBeforeWrite reads the destination and compares it with the state the
// caller last knew and with the state it wants to write.
func (run *propagationRun) checkBeforeWrite(ctx context.Context, access propagationAccess, remoteItemID string, known, wanted providers.Playback) (providers.Playback, destinationVerdict, error) {
	current, found, err := run.service.inventory.ReadBackPlayback(ctx, access.connection, access.account, access.endpoint, remoteItemID)
	switch {
	case errors.Is(err, inventory.ErrPlaybackReadUnsupported):
		return providers.Playback{}, destinationUnchecked, nil
	case err != nil:
		return providers.Playback{}, destinationUnreadable, fmt.Errorf("read the destination before writing: %w", err)
	case !found:
		return providers.Playback{}, destinationUnreadable, errors.New("the destination item is no longer available")
	case playbackEqual(current, wanted):
		return current, destinationAlreadyThere, nil
	case !playbackEqual(current, known):
		return current, destinationChanged, nil
	}
	return current, destinationAsExpected, nil
}

// checkAfterWrite reads the destination back and reports an error unless it
// holds the written state. before is the state read before the write.
func (run *propagationRun) checkAfterWrite(ctx context.Context, access propagationAccess, remoteItemID string, before, written providers.Playback, unchecked bool) (providers.Playback, error) {
	if unchecked {
		return written, nil
	}
	current, found, err := run.service.inventory.ReadBackPlayback(ctx, access.connection, access.account, access.endpoint, remoteItemID)
	switch {
	case err != nil:
		return providers.Playback{}, fmt.Errorf("the change was sent but could not be confirmed: %w", err)
	case !found:
		return providers.Playback{}, errors.New("the change was sent but the item could not be read back")
	case !playbackEqual(current, written):
		return current, unappliedWriteError{written: written, reported: current, unchanged: playbackEqual(current, before)}
	}
	return current, nil
}

// unappliedWriteError means that a server accepted a change and holds another
// state afterwards: the one it had before, or one of its own making, such as
// "watched" for a position near the end.
type unappliedWriteError struct {
	written, reported providers.Playback
	unchanged         bool
}

func (err unappliedWriteError) Error() string {
	if err.unchanged {
		return fmt.Sprintf("the server accepted the change to %s but still reports %s", describePlayback(err.written), describePlayback(err.reported))
	}
	return fmt.Sprintf("the server accepted the change to %s but reports %s instead", describePlayback(err.written), describePlayback(err.reported))
}

// unappliedWriteDelays is the pause before the next change is sent to a
// destination, after each change in a row that its server accepted without
// applying. The first repeat follows with the next run, which repairs a single
// dropped request. A server that never takes a state, whatever its reason,
// would otherwise be written to with every run, and every one of those runs
// would be degraded and followed by a full check.
var unappliedWriteDelays = []time.Duration{0, 10 * time.Minute, time.Hour, 6 * time.Hour, 24 * time.Hour}

// writePauseLimit bounds the destinations whose unapplied writes are counted.
const writePauseLimit = 1024

// writePause counts the changes in a row that a destination's server accepted
// without applying, and holds the time before which no further one is sent.
type writePause struct {
	attempts int
	until    time.Time
}

// writePaused reports whether changes to a destination wait for a pause to end.
func (service *Service) writePaused(destinationID string) bool {
	service.pauseMu.Lock()
	defer service.pauseMu.Unlock()
	pause, known := service.pauses[destinationID]
	return known && service.now().Before(pause.until)
}

// noteUnappliedWrite counts a change that the destination's server accepted
// without applying, and returns the count and the pause that follows.
func (service *Service) noteUnappliedWrite(destinationID string) (int, time.Duration) {
	now := service.now()
	service.pauseMu.Lock()
	defer service.pauseMu.Unlock()
	if service.pauses == nil {
		service.pauses = make(map[string]writePause)
	}
	pause, known := service.pauses[destinationID]
	longest := unappliedWriteDelays[len(unappliedWriteDelays)-1]
	if known && now.Sub(pause.until) > longest {
		// Too long ago to count as the same streak.
		pause = writePause{}
	}
	if !known && len(service.pauses) >= writePauseLimit {
		oldest := ""
		for id, entry := range service.pauses {
			if oldest == "" || entry.until.Before(service.pauses[oldest].until) {
				oldest = id
			}
		}
		delete(service.pauses, oldest)
	}
	pause.attempts++
	wait := unappliedWriteDelays[min(pause.attempts-1, len(unappliedWriteDelays)-1)]
	pause.until = now.Add(wait)
	service.pauses[destinationID] = pause
	return pause.attempts, wait
}

// clearWritePause ends the streak of a destination that holds a written state.
func (service *Service) clearWritePause(destinationID string) {
	service.pauseMu.Lock()
	defer service.pauseMu.Unlock()
	delete(service.pauses, destinationID)
}

func describePlayback(playback providers.Playback) string {
	if playback.Status == providers.PlaybackInProgress {
		return fmt.Sprintf("in progress at %s", (time.Duration(playback.PositionMS) * time.Millisecond).Round(time.Second))
	}
	return string(playback.Status)
}

// recordConfirmation records the state read back after a write as the
// account's current state. A later change on that account, including a change
// back, is then seen as a new action even when no poll ran in between.
func (run *propagationRun) recordConfirmation(ctx context.Context, outbound Observation, confirmed providers.Playback, key string) {
	// The confirmation must be newer than the outbound record it follows.
	confirmedAt := run.service.now().UTC()
	if !confirmedAt.After(outbound.ObservedAt) {
		confirmedAt = outbound.ObservedAt.Add(time.Nanosecond)
	}
	fingerprint := id.Derive("outbound-confirmation", key)
	confirmation := Observation{
		ID: id.Derive("observation", fingerprint), PersonID: outbound.PersonID, CanonicalID: outbound.CanonicalID,
		AccountItemID: outbound.AccountItemID, RemoteAccountID: outbound.RemoteAccountID, ProviderKind: outbound.ProviderKind,
		EventKind: "observed", Playback: confirmed, ObservedAt: confirmedAt, ActionAt: confirmedAt,
		TimeQuality: "observed", ExplicitAction: false, Provenance: "confirmed outbound write", Fingerprint: fingerprint,
	}
	if _, err := run.service.repository.RecordObservation(ctx, confirmation); err != nil {
		logger := logging.FromContext(ctx, run.service.logger)
		logger.Warn().Err(err).Msg("record confirmed outbound write")
	}
}

func propagationFailure(destination inventory.PlaybackItem, err error) ReconcileReport {
	return ReconcileReport{Failed: 1, Issues: []inventory.ScanIssue{{
		ConnectionID: destination.ConnectionID, ConnectionName: destination.ConnectionName,
		AccountID: destination.RemoteAccountID, AccountName: destination.AccountName,
		LibraryID: destination.LibraryID, Message: err.Error(),
	}}}
}

func (run *propagationRun) inventoryAccess(ctx context.Context, accountID string) (propagationAccess, error) {
	run.accessMu.Lock()
	load, ok := run.accountAccess[accountID]
	if !ok {
		load = stdsync.OnceValues(func() (propagationAccess, error) {
			connection, account, endpoint, err := run.service.connections.InventoryAccess(ctx, accountID)
			return propagationAccess{connection: connection, account: account, endpoint: endpoint}, err
		})
		run.accountAccess[accountID] = load
	}
	run.accessMu.Unlock()
	return load()
}

func (run *propagationRun) serverAccess(ctx context.Context, connectionID string) (connectionAccess, error) {
	run.accessMu.Lock()
	load, ok := run.connectionAccess[connectionID]
	if !ok {
		load = stdsync.OnceValues(func() (connectionAccess, error) {
			connection, endpoint, err := run.service.connections.ConnectionAccess(ctx, connectionID)
			return connectionAccess{connection: connection, endpoint: endpoint}, err
		})
		run.connectionAccess[connectionID] = load
	}
	run.accessMu.Unlock()
	return load()
}

func (run *propagationRun) activeSessions(ctx context.Context, connectionID string, kind providers.Kind) ([]providers.ActiveSession, error) {
	run.accessMu.Lock()
	load, ok := run.sessions[connectionID]
	if !ok {
		load = stdsync.OnceValues(func() ([]providers.ActiveSession, error) {
			access, err := run.serverAccess(ctx, connectionID)
			if err != nil {
				return nil, err
			}
			reader, err := run.service.providers.ActiveSessionReader(kind)
			if err != nil {
				return nil, err
			}
			var sessions []providers.ActiveSession
			err = run.providerRequest(ctx, connectionID, true, func() error {
				sessions, err = reader.ActiveSessions(ctx, providers.ActiveSessionRequest{Endpoint: access.endpoint})
				return err
			})
			return sessions, err
		})
		run.sessions[connectionID] = load
	}
	run.accessMu.Unlock()
	return load()
}

func (run *propagationRun) providerRequest(ctx context.Context, connectionID string, session bool, request func() error) error {
	serverSlot := run.serverSlot(connectionID)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case serverSlot <- struct{}{}:
	}
	defer func() { <-serverSlot }()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case run.providerSlots <- struct{}{}:
	}
	defer func() { <-run.providerSlots }()
	finished := run.beginProviderRequest(session)
	defer finished()
	return request()
}

func (run *propagationRun) beginProviderRequest(session bool) func() {
	started := time.Now()
	run.metrics.mu.Lock()
	if session {
		run.metrics.sessionFetches++
	} else {
		run.metrics.writeOperations++
	}
	if run.metrics.activeRequests == 0 {
		run.metrics.providerActiveSince = started
	}
	run.metrics.activeRequests++
	run.metrics.maximumConcurrent = max(run.metrics.maximumConcurrent, run.metrics.activeRequests)
	run.metrics.mu.Unlock()
	return func() {
		completed := time.Now()
		run.metrics.mu.Lock()
		if session {
			run.metrics.sessionDuration += completed.Sub(started)
		} else {
			run.metrics.writeDuration += completed.Sub(started)
		}
		run.metrics.activeRequests--
		if run.metrics.activeRequests == 0 {
			run.metrics.providerActiveWall += completed.Sub(run.metrics.providerActiveSince)
		}
		run.metrics.mu.Unlock()
	}
}

func (run *propagationRun) serverSlot(connectionID string) chan struct{} {
	run.accessMu.Lock()
	defer run.accessMu.Unlock()
	slot, ok := run.serverSlots[connectionID]
	if !ok {
		slot = make(chan struct{}, providers.MaximumConcurrentStateWrites)
		run.serverSlots[connectionID] = slot
	}
	return slot
}

func activeSessionMatches(kind providers.Kind, sessions []providers.ActiveSession, account connections.RemoteAccount, itemID string) bool {
	for _, session := range sessions {
		if session.RemoteItemID != itemID {
			continue
		}
		if kind == providers.Plex {
			if account.Name == "" || session.AccountName == "" || session.AccountName == account.Name {
				return true
			}
			continue
		}
		if session.AccountRemoteID == account.RemoteID {
			return true
		}
	}
	return false
}
