package sync

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	stdsync "sync"
	"time"

	"github.com/nuxencs/seigo/internal/connections"
	"github.com/nuxencs/seigo/internal/id"
	"github.com/nuxencs/seigo/internal/inventory"
	"github.com/nuxencs/seigo/internal/people"
	"github.com/nuxencs/seigo/internal/providers"
	"github.com/rs/zerolog"
)

var (
	ErrPersonNotFound  = errors.New("Person not found")
	ErrBaselineInvalid = errors.New("baseline account is not mapped to this Person")
	ErrPlanNotFound    = errors.New("sync plan not found")
	ErrBusy            = errors.New("a synchronization operation is in progress")
	ErrStrategyInvalid = errors.New("strategy must be baseline or merge")
)

type Repository interface {
	SaveSyncPreview(context.Context, string, string, Plan, []Observation) error
	SyncPlan(context.Context, string) (Plan, error)
	SyncPlanForApply(context.Context, string) (Plan, error)
	SyncPlanSummary(context.Context, string) (Plan, error)
	SyncPlanMutations(context.Context, string, MutationPageRequest) (MutationPage, error)
	SetPlanStatus(context.Context, string, PlanStatus, time.Time) error
	SetMutationResult(context.Context, string, MutationState, string, time.Time, *Observation) error
	MarkPersonInitialized(context.Context, string, time.Time) error
	SyncView(context.Context) (View, error)
	SyncActivity(context.Context, int) (View, error)
	LatestObservedBySource(context.Context) (map[string]Observation, error)
	LatestObservedForSources(context.Context, []string) (map[string]Observation, error)
	PendingPropagationGroups(context.Context) ([]inventory.PlaybackGroupKey, error)
	RecordObservation(context.Context, Observation) (bool, error)
	RecentOutboundMatch(context.Context, string, providers.Playback, time.Time) (bool, error)
	LatestExplicitObservations(context.Context, string, string, int) ([]Observation, error)
	SavePlaybackProjection(context.Context, Observation, time.Time) error
	CreatePlaybackConflict(context.Context, Conflict) error
	PlaybackConflict(context.Context, string) (Conflict, error)
	OpenConflictForCanonical(context.Context, string, string) (bool, error)
	OpenPlaybackConflict(context.Context, string, string) (Conflict, error)
	ResolvePlaybackConflict(context.Context, string, string, time.Time) error
	PropagationState(context.Context, string) (string, error)
	SavePropagation(context.Context, string, Observation, string, string, string, time.Time, *Observation) error
	SettleSupersededPropagations(context.Context, string, string, string) error
	UnfinishedPropagations(context.Context, string, string) ([]UnfinishedPropagation, error)
	SettlePropagations(context.Context, []string, time.Time) error
	OpenPlaybackConflictCount(context.Context) (int, error)
}

type Service struct {
	repository  Repository
	inventory   *inventory.Service
	connections *connections.Service
	people      *people.Service
	providers   *providers.Registry
	logger      zerolog.Logger
	now         func() time.Time
	operationMu stdsync.Mutex
	fallbackMu  stdsync.Mutex
	// fallbacks records when a webhook that could not be applied last caused a
	// full reconciliation, keyed by the account or item it named.
	fallbacks map[string]time.Time
	eventMu   stdsync.Mutex
	// events holds playback events for items that had no matched group yet.
	events  map[string]rememberedEvent
	pauseMu stdsync.Mutex
	// pauses holds, per destination item, how often in a row its server
	// accepted a change without applying it, and the time before which no
	// further change is sent to it.
	pauses map[string]writePause
}

// PreviewStrategy selects how an initial sync chooses the state to write.
type PreviewStrategy string

const (
	// StrategyBaseline copies the baseline account's state to the other
	// accounts, including "unwatched".
	StrategyBaseline PreviewStrategy = "baseline"
	// StrategyMerge never removes progress: an item watched on any account
	// becomes watched everywhere, and otherwise the most recent resume
	// position is copied if it is recent enough.
	StrategyMerge PreviewStrategy = "merge"

	// DefaultMergeResumeMaxAge is how old a resume position may be to be
	// copied by a merge. Older positions stay where they are.
	DefaultMergeResumeMaxAge = 30 * 24 * time.Hour
)

// PreviewOptions tune an initial sync preview. The zero value is the baseline strategy.
type PreviewOptions struct {
	Strategy PreviewStrategy
	// ResumeMaxAge limits which resume positions a merge copies. Zero uses
	// DefaultMergeResumeMaxAge; a negative value copies none.
	ResumeMaxAge time.Duration
}

func (options PreviewOptions) normalized() (PreviewOptions, error) {
	switch options.Strategy {
	case "":
		options.Strategy = StrategyBaseline
	case StrategyBaseline, StrategyMerge:
	default:
		return options, ErrStrategyInvalid
	}
	if options.ResumeMaxAge == 0 {
		options.ResumeMaxAge = DefaultMergeResumeMaxAge
	}
	return options, nil
}

func NewService(repository Repository, inventoryService *inventory.Service, connectionService *connections.Service, peopleService *people.Service, registry *providers.Registry, logger zerolog.Logger) *Service {
	logger = logger.With().Str("component", "sync").Logger()
	return &Service{
		repository: repository, inventory: inventoryService, connections: connectionService,
		people: peopleService, providers: registry, logger: logger, now: time.Now,
	}
}

// RunIfIdle runs a local data mutation only when no reconcile, initial sync, or
// conflict resolution holds operationMu. It fails fast with ErrBusy instead of
// waiting, because those operations can run for minutes.
func (service *Service) RunIfIdle(operation func() error) error {
	if !service.operationMu.TryLock() {
		return ErrBusy
	}
	defer service.operationMu.Unlock()
	return operation()
}

func (service *Service) Preview(ctx context.Context, personID, baselineAccountID string) (Plan, error) {
	return service.preview(ctx, personID, baselineAccountID, PreviewOptions{}, true)
}

// PreviewSummary creates and persists an initial sync preview without loading
// complete media details for every mutation. Use PlanMutations to read pages.
func (service *Service) PreviewSummary(ctx context.Context, personID, baselineAccountID string) (Plan, error) {
	return service.preview(ctx, personID, baselineAccountID, PreviewOptions{}, false)
}

// PreviewSummaryWith is PreviewSummary with an explicit strategy.
func (service *Service) PreviewSummaryWith(ctx context.Context, personID, baselineAccountID string, options PreviewOptions) (Plan, error) {
	return service.preview(ctx, personID, baselineAccountID, options, false)
}

// PreviewWith is Preview with an explicit strategy.
func (service *Service) PreviewWith(ctx context.Context, personID, baselineAccountID string, options PreviewOptions) (Plan, error) {
	return service.preview(ctx, personID, baselineAccountID, options, true)
}

func (service *Service) preview(ctx context.Context, personID, baselineAccountID string, options PreviewOptions, loadDetails bool) (Plan, error) {
	options, err := options.normalized()
	if err != nil {
		return Plan{}, err
	}
	peopleList, err := service.people.List(ctx)
	if err != nil {
		return Plan{}, err
	}
	var selected *people.Person
	baselineName := ""
	for index := range peopleList {
		if peopleList[index].ID != personID {
			continue
		}
		selected = &peopleList[index]
		for _, mapping := range selected.Mappings {
			if mapping.Account.ID == baselineAccountID {
				baselineName = mapping.Account.ConnectionName + " · " + mapping.Account.Name
			}
		}
		break
	}
	if selected == nil {
		return Plan{}, ErrPersonNotFound
	}
	if baselineName == "" {
		return Plan{}, ErrBaselineInvalid
	}
	receivingAccounts := make(map[string]bool, len(selected.Mappings))
	for _, mapping := range selected.Mappings {
		receivingAccounts[mapping.Account.ID] = mapping.Account.SyncDirection == connections.SendAndReceive
	}

	view, err := service.inventory.PlaybackView(ctx, personID)
	if err != nil {
		return Plan{}, err
	}
	now := service.now().UTC()
	planID, err := id.New()
	if err != nil {
		return Plan{}, fmt.Errorf("generate sync plan ID: %w", err)
	}
	plan := Plan{
		ID: planID, PersonID: personID, PersonName: selected.Name, BaselineAccountID: baselineAccountID,
		BaselineName: baselineName, Strategy: options.Strategy, Status: PlanPreview, CreatedAt: now, Mutations: []Mutation{},
	}
	byCanonical := make(map[string][]*inventory.PlaybackItem)
	observations := make([]Observation, 0, len(view.Items))
	for index := range view.Items {
		item := &view.Items[index]
		if item.PersonID != personID || item.CanonicalID == "" {
			continue
		}
		byCanonical[item.CanonicalID] = append(byCanonical[item.CanonicalID], item)
		observations = append(observations, observedItem(*item, now))
	}
	for canonicalID, items := range byCanonical {
		var baseline *inventory.PlaybackItem
		if options.Strategy == StrategyMerge {
			baseline = mergeSource(items, baselineAccountID, now, options.ResumeMaxAge)
		} else {
			for index := range items {
				if items[index].RemoteAccountID == baselineAccountID && matched(items[index]) {
					baseline = items[index]
					break
				}
			}
		}
		if baseline == nil {
			continue
		}
		for _, destination := range items {
			if destination.ID == baseline.ID || !receivingAccounts[destination.RemoteAccountID] || !matched(destination) ||
				(options.Strategy != StrategyMerge && destination.RemoteAccountID == baselineAccountID) ||
				playbackEqual(baseline.Playback, destination.Playback) {
				continue
			}
			mutationID, err := id.New()
			if err != nil {
				return Plan{}, fmt.Errorf("generate mutation ID: %w", err)
			}
			key := id.Derive("initial-sync-mutation", planID, personID, canonicalID, destination.ID,
				string(baseline.Playback.Status), strconv.FormatInt(baseline.Playback.PositionMS, 10), strconv.FormatInt(baseline.Playback.DurationMS, 10))
			plan.Mutations = append(plan.Mutations, Mutation{
				ID: mutationID, PlanID: planID, IdempotencyKey: key, CanonicalID: canonicalID,
				Destination: inventory.AccountItem{ID: destination.ID}, From: destination.Playback, To: baseline.Playback, State: MutationPending,
			})
		}
	}
	if loadDetails && len(plan.Mutations) > 0 {
		// Only callers that inspect returned mutations need complete media details.
		destinationIDs := make([]string, 0, len(plan.Mutations))
		for _, mutation := range plan.Mutations {
			destinationIDs = append(destinationIDs, mutation.Destination.ID)
		}
		destinations, err := service.inventory.Lookup(ctx, inventory.LookupRequest{SourceIDs: destinationIDs})
		if err != nil {
			return Plan{}, fmt.Errorf("load preview destinations: %w", err)
		}
		byID := make(map[string]*inventory.AccountItem, len(destinations))
		for index := range destinations {
			byID[destinations[index].ID] = &destinations[index]
		}
		for index := range plan.Mutations {
			destination := byID[plan.Mutations[index].Destination.ID]
			if destination == nil || destination.PersonID != personID {
				return Plan{}, errors.New("preview destination is no longer linked to this Person")
			}
			plan.Mutations[index].Destination = *destination
		}
	}
	if err := service.repository.SaveSyncPreview(ctx, personID, baselineAccountID, plan, observations); err != nil {
		return Plan{}, fmt.Errorf("save sync preview: %w", err)
	}
	plan.MutationCount = len(plan.Mutations)
	if !loadDetails {
		plan.Mutations = nil
	}
	service.logger.Info().
		Str("plan_id", plan.ID).
		Str("person_id", plan.PersonID).
		Str("baseline_account_id", plan.BaselineAccountID).
		Int("mutations", plan.MutationCount).
		Int("observations", len(observations)).
		Msg("initial synchronization preview created")
	return plan, nil
}

func (service *Service) Apply(ctx context.Context, planID string) (Plan, error) {
	return service.apply(ctx, planID, true)
}

// ApplySummary executes an initial sync plan and returns plan metadata without
// reloading every mutation's full media metadata after completion.
func (service *Service) ApplySummary(ctx context.Context, planID string) (Plan, error) {
	return service.apply(ctx, planID, false)
}

func (service *Service) apply(ctx context.Context, planID string, loadResultMutations bool) (result Plan, applyErr error) {
	service.operationMu.Lock()
	defer service.operationMu.Unlock()
	startedAt := time.Now()
	started := false
	mutationCount := 0
	succeededCount := 0
	failedCount := 0
	personID := ""
	defer func() {
		if !started {
			return
		}
		event := service.logger.Info()
		message := "initial synchronization completed"
		if applyErr != nil {
			event = service.logger.Error().Err(applyErr)
			message = "initial synchronization failed"
		} else if result.Status == PlanFailed {
			event = service.logger.Warn()
		}
		event.
			Str("plan_id", planID).
			Str("person_id", personID).
			Str("status", string(result.Status)).
			Int("mutations", mutationCount).
			Int("succeeded", succeededCount).
			Int("failed", failedCount).
			Int64("duration_ms", time.Since(startedAt).Milliseconds()).
			Msg(message)
	}()
	plan, err := service.repository.SyncPlanForApply(ctx, planID)
	if err != nil {
		return Plan{}, err
	}
	if plan.Status == PlanApplied {
		if loadResultMutations {
			return service.repository.SyncPlan(ctx, plan.ID)
		}
		plan.Mutations = nil
		return plan, nil
	}
	started = true
	mutationCount = len(plan.Mutations)
	personID = plan.PersonID
	service.logger.Info().
		Str("plan_id", plan.ID).
		Str("person_id", plan.PersonID).
		Int("mutations", mutationCount).
		Msg("initial synchronization started")
	now := service.now().UTC()
	if err := service.repository.SetPlanStatus(ctx, plan.ID, PlanApplying, now); err != nil {
		return Plan{}, err
	}
	propagation := newPropagationRun(ctx, service, "initial_sync")
	defer propagation.finish()
	results := make([]mutationApplyResult, len(plan.Mutations))
	propagation.parallel(len(plan.Mutations), func(index int) {
		mutation := plan.Mutations[index]
		if mutation.State != MutationSucceeded {
			results[index] = propagation.applyMutation(ctx, plan, mutation)
		}
	})
	failed := false
	for index, res := range results {
		if res.err != nil {
			return Plan{}, res.err
		}
		if res.failed {
			failed = true
			failedCount++
		} else if plan.Mutations[index].State == MutationSucceeded || !res.failed {
			succeededCount++
		}
	}
	finishedAt := service.now().UTC()
	status := PlanApplied
	if failed {
		status = PlanFailed
	}
	if err := service.repository.SetPlanStatus(ctx, plan.ID, status, finishedAt); err != nil {
		return Plan{}, err
	}
	if !failed {
		if err := service.repository.MarkPersonInitialized(ctx, plan.PersonID, finishedAt); err != nil {
			return Plan{}, err
		}
	}
	if loadResultMutations {
		return service.repository.SyncPlan(ctx, plan.ID)
	}
	return service.repository.SyncPlanSummary(ctx, plan.ID)
}

type mutationApplyResult struct {
	failed bool
	err    error
}

// applyMutation writes one planned change, framed by the same two reads as a
// propagated change: the destination must still hold the state the preview
// showed, and after the write it must hold the planned state. A plan is only
// applied completely when every change was confirmed by its server.
func (run *propagationRun) applyMutation(ctx context.Context, plan Plan, mutation Mutation) mutationApplyResult {
	access, err := run.inventoryAccess(ctx, mutation.Destination.RemoteAccountID)
	if err == nil && access.account.SyncDirection == connections.SendOnly {
		err = connections.ErrAccountSendOnly
	}
	var confirmed providers.Playback
	verdict := destinationUnchecked
	if err == nil {
		var sessions []providers.ActiveSession
		sessions, err = run.activeSessions(ctx, access.connection.ID, access.connection.Kind)
		if err != nil {
			err = fmt.Errorf("read active %s sessions: %w", access.connection.Kind, err)
		} else if activeSessionMatches(access.connection.Kind, sessions, access.account, mutation.Destination.RemoteID) {
			err = errors.New("destination item is in an active session")
		}
	}
	if err == nil {
		confirmed, verdict, err = run.checkBeforeWrite(ctx, access, mutation.Destination.RemoteID, mutation.From, mutation.To)
		if verdict == destinationChanged {
			err = fmt.Errorf("the item is now %s on the server, not %s as in the preview; create a new preview", describePlayback(confirmed), describePlayback(mutation.From))
		}
	}
	if err == nil && verdict != destinationAlreadyThere {
		err = run.providerRequest(ctx, access.connection.ID, false, func() error {
			return run.service.connections.WritePlaybackState(ctx, mutation.Destination.RemoteAccountID, providers.StateWriteRequest{
				Endpoint: access.endpoint, AccountRemoteID: access.account.RemoteID,
				RemoteItemID:   mutation.Destination.RemoteID,
				PreviousStatus: mutation.From.Status, Playback: mutation.To,
			})
		})
		if err == nil {
			confirmed, err = run.checkAfterWrite(ctx, access, mutation.Destination.RemoteID, confirmed, mutation.To, verdict == destinationUnchecked)
		}
	}
	appliedAt := run.service.now().UTC()
	if err != nil {
		saveErr := run.service.repository.SetMutationResult(ctx, mutation.ID, MutationFailed, err.Error(), appliedAt, nil)
		return mutationApplyResult{failed: true, err: saveErr}
	}
	observation := outboundMutation(plan, mutation, appliedAt)
	err = run.service.repository.SetMutationResult(ctx, mutation.ID, MutationSucceeded, "", appliedAt, &observation)
	if err == nil && verdict != destinationUnchecked {
		run.recordConfirmation(ctx, observation, confirmed, mutation.IdempotencyKey)
	}
	return mutationApplyResult{err: err}
}

func (service *Service) View(ctx context.Context) (View, error) {
	return service.repository.SyncView(ctx)
}

// Plan returns metadata; use PlanMutations to inspect a bounded page of changes.
func (service *Service) Plan(ctx context.Context, planID string) (Plan, error) {
	return service.repository.SyncPlanSummary(ctx, planID)
}

func (service *Service) PlanMutations(ctx context.Context, planID string, request MutationPageRequest) (MutationPage, error) {
	return service.repository.SyncPlanMutations(ctx, planID, request.Normalize())
}

func (service *Service) OpenConflictCount(ctx context.Context) (int, error) {
	return service.repository.OpenPlaybackConflictCount(ctx)
}

func (service *Service) RecentActivity(ctx context.Context, limit int) (View, error) {
	if limit <= 0 {
		return View{Observations: []Observation{}, Conflicts: []Conflict{}}, nil
	}
	return service.repository.SyncActivity(ctx, limit)
}

func matched(item *inventory.PlaybackItem) bool {
	return item.MatchStatus == inventory.MatchAutomatic || item.MatchStatus == inventory.MatchManual
}

// mergeSource picks the item whose state a merge writes to the other copies
// of one media group, or nil when nothing should be written. A watched copy
// wins, the most recently played one first. Without a watched copy the most
// recently played resume position wins, unless it is older than maxAge or has
// no play time: stale positions stay on the account that has them. The
// preferred account breaks ties.
func mergeSource(items []*inventory.PlaybackItem, preferredAccountID string, now time.Time, maxAge time.Duration) *inventory.PlaybackItem {
	var source *inventory.PlaybackItem
	newer := func(candidate *inventory.PlaybackItem) bool {
		if source == nil {
			return true
		}
		if !candidate.Playback.LastPlayedAt.Equal(source.Playback.LastPlayedAt) {
			return candidate.Playback.LastPlayedAt.After(source.Playback.LastPlayedAt)
		}
		if candidate.Playback.PositionMS != source.Playback.PositionMS && candidate.Playback.Status == providers.PlaybackInProgress {
			return candidate.Playback.PositionMS > source.Playback.PositionMS
		}
		return candidate.RemoteAccountID == preferredAccountID && source.RemoteAccountID != preferredAccountID
	}
	for _, status := range []providers.PlaybackStatus{providers.PlaybackWatched, providers.PlaybackInProgress} {
		for _, item := range items {
			if matched(item) && item.Playback.Status == status && newer(item) {
				source = item
			}
		}
		if source != nil {
			break
		}
	}
	if source == nil || source.Playback.Status == providers.PlaybackWatched {
		return source
	}
	playedAt := source.Playback.LastPlayedAt
	if maxAge < 0 || playedAt.IsZero() || now.Sub(playedAt) > maxAge {
		return nil
	}
	return source
}

func playbackEqual(left, right providers.Playback) bool {
	if left.Status != right.Status {
		return false
	}
	if left.Status == providers.PlaybackInProgress {
		delta := left.PositionMS - right.PositionMS
		if delta < 0 {
			delta = -delta
		}
		return delta <= 1_000
	}
	return true
}

func observedItem(item inventory.PlaybackItem, observedAt time.Time) Observation {
	fingerprint := id.Derive("playback-observation", item.ID, string(item.Playback.Status),
		strconv.FormatInt(item.Playback.PositionMS, 10), strconv.FormatInt(item.Playback.DurationMS, 10),
		strconv.FormatInt(item.Playback.LastPlayedAt.Unix(), 10))
	return Observation{
		ID: id.Derive("observation", fingerprint), PersonID: item.PersonID, CanonicalID: item.CanonicalID,
		AccountItemID: item.ID, RemoteAccountID: item.RemoteAccountID, ProviderKind: item.ProviderKind,
		EventKind: "observed", Playback: item.Playback, ObservedAt: observedAt, ActionAt: observedAt,
		TimeQuality: "observed", ExplicitAction: false,
		Provenance: "inventory preview", Fingerprint: fingerprint,
	}
}

func outboundMutation(plan Plan, mutation Mutation, observedAt time.Time) Observation {
	fingerprint := id.Derive("outbound-observation", mutation.IdempotencyKey)
	return Observation{
		ID: id.Derive("observation", fingerprint), PersonID: plan.PersonID, CanonicalID: mutation.CanonicalID,
		AccountItemID: mutation.Destination.ID, RemoteAccountID: mutation.Destination.RemoteAccountID,
		ProviderKind: mutation.Destination.ProviderKind, EventKind: "outbound", Playback: mutation.To,
		ObservedAt: observedAt, ActionAt: observedAt, TimeQuality: "outbound", ExplicitAction: false,
		Provenance: "initial sync plan " + plan.ID, Fingerprint: fingerprint,
	}
}
