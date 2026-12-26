package sync

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/nuxencs/seigo/internal/id"
	"github.com/nuxencs/seigo/internal/inventory"
	"github.com/nuxencs/seigo/internal/logging"
	"github.com/nuxencs/seigo/internal/providers"
)

const (
	clockSkewWindow = 2 * time.Minute
	// targetedFallbackInterval is how long a webhook for the same unknown
	// account or item does not start another full reconciliation. The first
	// one already looked for it; the scheduled reconciliation looks again.
	targetedFallbackInterval = 6 * time.Hour
	// rememberedEventTTL is how long a playback event for an item without a
	// matched group is kept, waiting for a scan to add the item and its copies.
	rememberedEventTTL = 24 * time.Hour
	// rememberedEventLimit bounds the events kept in memory.
	rememberedEventLimit = 1024
)

// rememberedEvent is a playback event that named an item seigo could not act
// on yet: the item was not in the inventory, or had no copy on another server.
type rememberedEvent struct {
	hint PlaybackRefreshHint
	at   time.Time
}

// eventTargets are the stored account items that a playback event named.
// When such an item, or another copy of the same media for the same Person,
// is observed for the first time and already shows progress, that progress
// is the Person's action and not a state that was always there.
type eventTargets struct {
	// items maps an account item ID to the key of its remembered event.
	items  map[string]string
	groups map[string]struct{}
}

func (targets eventTargets) add(accountItemID, personID, canonicalID, key string) eventTargets {
	if accountItemID == "" || personID == "" || canonicalID == "" {
		return targets
	}
	if targets.items == nil {
		targets.items = make(map[string]string)
		targets.groups = make(map[string]struct{})
	}
	targets.items[accountItemID] = key
	targets.groups[playbackGroupKey(personID, canonicalID)] = struct{}{}
	return targets
}

var ErrConflictNotFound = errors.New("playback conflict not found")

func (service *Service) Reconcile(ctx context.Context) (ReconcileReport, error) {
	service.operationMu.Lock()
	defer service.operationMu.Unlock()
	return service.reconcile(ctx)
}

// ReconcilePoll performs a lightweight active-playback poll and reconciles only
// changed or pending groups, falling back to a full reconciliation when any
// library required a full scan.
func (service *Service) ReconcilePoll(ctx context.Context) (ReconcileReport, error) {
	service.operationMu.Lock()
	defer service.operationMu.Unlock()
	poll, err := service.inventory.PollPlayback(ctx)
	if err != nil {
		return ReconcileReport{ScanMode: "poll"}, err
	}
	if poll.FullReconcile {
		previous, err := service.repository.LatestObservedBySource(ctx)
		if err != nil {
			return ReconcileReport{ScanMode: "full", FallbackReason: poll.FallbackReason}, err
		}
		view, err := service.inventory.PlaybackView(ctx, "")
		if err != nil {
			return ReconcileReport{ScanMode: "full", FallbackReason: poll.FallbackReason}, err
		}
		view.Issues = poll.Issues
		report, err := service.reconcileView(ctx, previous, view)
		report.ScanMode = "full"
		report.FallbackReason = poll.FallbackReason
		return report, err
	}
	groupSet := make(map[inventory.PlaybackGroupKey]struct{}, len(poll.ChangedGroups))
	for _, group := range poll.ChangedGroups {
		if group.PersonID != "" && group.CanonicalID != "" {
			groupSet[group] = struct{}{}
		}
	}
	pendingGroups, err := service.repository.PendingPropagationGroups(ctx)
	if err != nil {
		return ReconcileReport{ScanMode: "poll"}, err
	}
	for _, group := range pendingGroups {
		if group.PersonID != "" && group.CanonicalID != "" {
			groupSet[group] = struct{}{}
		}
	}
	if len(groupSet) == 0 {
		return ReconcileReport{
			ScanMode:     "poll",
			CheckedItems: poll.CheckedItems,
			Failed:       len(poll.Issues),
			Issues:       append([]inventory.ScanIssue(nil), poll.Issues...),
		}, nil
	}
	groups := make([]inventory.PlaybackGroupKey, 0, len(groupSet))
	for group := range groupSet {
		groups = append(groups, group)
	}
	view, err := service.inventory.PlaybackViewForGroups(ctx, groups)
	if err != nil {
		return ReconcileReport{ScanMode: "poll"}, err
	}
	view.Issues = poll.Issues
	sourceIDs := make([]string, 0, len(view.Items))
	for _, item := range view.Items {
		sourceIDs = append(sourceIDs, item.ID)
	}
	previous, err := service.repository.LatestObservedForSources(ctx, sourceIDs)
	if err != nil {
		return ReconcileReport{ScanMode: "poll"}, err
	}
	report, err := service.reconcileView(ctx, previous, view)
	report.ScanMode = "poll"
	if poll.CheckedItems > report.CheckedItems {
		report.CheckedItems = poll.CheckedItems
	}
	return report, err
}

func (service *Service) reconcile(ctx context.Context) (ReconcileReport, error) {
	previous, err := service.repository.LatestObservedBySource(ctx)
	if err != nil {
		return ReconcileReport{}, err
	}
	view, err := service.inventory.ScanPlayback(ctx)
	if err != nil {
		return ReconcileReport{}, err
	}
	report, err := service.reconcileView(ctx, previous, view)
	report.ScanMode = "full"
	return report, err
}

func (service *Service) ReconcileWebhook(ctx context.Context, hint PlaybackRefreshHint) (ReconcileReport, error) {
	return service.ReconcileWebhooks(ctx, []PlaybackRefreshHint{hint})
}

func (service *Service) ReconcileWebhooks(ctx context.Context, hints []PlaybackRefreshHint) (ReconcileReport, error) {
	service.operationMu.Lock()
	defer service.operationMu.Unlock()
	logger := logging.FromContext(ctx, service.logger)
	groupSet := make(map[inventory.PlaybackGroupKey]struct{}, len(hints))
	skipped := ""
	var hinted eventTargets
	for _, hint := range hints {
		result, err := service.inventory.RefreshPlayback(ctx, inventory.PlaybackRefreshRequest{
			ConnectionID: hint.ConnectionID, AccountRemoteID: hint.AccountRemoteID,
			AccountName: hint.AccountName, RemoteItemID: hint.RemoteItemID,
		})
		if err != nil {
			return ReconcileReport{ScanMode: "targeted"}, err
		}
		if !result.Updated {
			if result.Reason == "item_not_in_inventory" {
				// The server has the item and the account acted on it. The scan
				// that adds it must not take that action for an old state. The
				// other events of this run are handed to that scan as well.
				for _, each := range hints {
					service.rememberEvent(each)
				}
			}
			if !service.allowTargetedFallback(hint, result.Reason) {
				logger.Info().Str("fallback_reason", result.Reason).
					Str("connection_id", hint.ConnectionID).Str("provider", string(result.ProviderKind)).Msg("webhook refresh skipped: a recent inventory scan did not find its target")
				skipped = result.Reason
				continue
			}
			logger.Info().Str("scan_mode", "full").Str("fallback_reason", result.Reason).
				Str("connection_id", hint.ConnectionID).Str("provider", string(result.ProviderKind)).Msg("webhook refresh fell back to inventory scan")
			report, err := service.reconcile(ctx)
			report.FallbackReason = result.Reason
			return report, err
		}
		// The event is kept until its item has an observation. Usually that is
		// at the end of this run. An item without a copy on another server has
		// none yet; its event waits for the scan that matches it, so the action
		// is not taken for an old state when the copies appear.
		service.rememberEvent(hint)
		hinted = hinted.add(result.AccountItemID, result.PersonID, result.CanonicalID, rememberedEventKey(hint))
		if result.PersonID != "" && result.CanonicalID != "" {
			groupSet[inventory.PlaybackGroupKey{PersonID: result.PersonID, CanonicalID: result.CanonicalID}] = struct{}{}
		}
	}
	pendingGroups, err := service.repository.PendingPropagationGroups(ctx)
	if err != nil {
		return ReconcileReport{ScanMode: "targeted"}, err
	}
	for _, group := range pendingGroups {
		if group.PersonID != "" && group.CanonicalID != "" {
			groupSet[group] = struct{}{}
		}
	}
	if len(groupSet) == 0 {
		return ReconcileReport{ScanMode: "targeted", FallbackReason: skipped}, nil
	}
	groups := make([]inventory.PlaybackGroupKey, 0, len(groupSet))
	for group := range groupSet {
		groups = append(groups, group)
	}
	view, err := service.inventory.PlaybackViewForGroups(ctx, groups)
	if err != nil {
		return ReconcileReport{ScanMode: "targeted"}, err
	}
	sourceIDs := make([]string, 0, len(view.Items))
	for _, item := range view.Items {
		sourceIDs = append(sourceIDs, item.ID)
	}
	previous, err := service.repository.LatestObservedForSources(ctx, sourceIDs)
	if err != nil {
		return ReconcileReport{ScanMode: "targeted"}, err
	}
	report, err := service.reconcileEvents(ctx, previous, view, hinted)
	report.ScanMode = "targeted"
	if report.FallbackReason == "" {
		report.FallbackReason = skipped
	}
	return report, err
}

func rememberedEventKey(hint PlaybackRefreshHint) string {
	return hint.ConnectionID + "\x00" + hint.AccountRemoteID + "\x00" + strings.ToLower(hint.AccountName) + "\x00" + hint.RemoteItemID
}

// rememberEvent keeps a playback event that could not be acted on yet.
func (service *Service) rememberEvent(hint PlaybackRefreshHint) {
	if hint.ConnectionID == "" || hint.RemoteItemID == "" || (hint.AccountRemoteID == "" && hint.AccountName == "") {
		return
	}
	now := service.now()
	service.eventMu.Lock()
	defer service.eventMu.Unlock()
	if service.events == nil {
		service.events = make(map[string]rememberedEvent)
	}
	key := rememberedEventKey(hint)
	if _, known := service.events[key]; !known && len(service.events) >= rememberedEventLimit {
		oldestKey, oldestAt := "", now
		for existing, event := range service.events {
			if now.Sub(event.at) >= rememberedEventTTL {
				delete(service.events, existing)
			} else if !event.at.After(oldestAt) {
				oldestKey, oldestAt = existing, event.at
			}
		}
		if len(service.events) >= rememberedEventLimit {
			delete(service.events, oldestKey)
		}
	}
	service.events[key] = rememberedEvent{hint: hint, at: now}
}

// rememberedTargets finds the remembered events whose items are now in the
// inventory with a matched group.
func (service *Service) rememberedTargets(ctx context.Context, targets eventTargets) (eventTargets, error) {
	now := service.now()
	located := make(map[string]struct{}, len(targets.items))
	for _, key := range targets.items {
		located[key] = struct{}{}
	}
	service.eventMu.Lock()
	pending := make(map[string]PlaybackRefreshHint, len(service.events))
	for key, event := range service.events {
		if now.Sub(event.at) >= rememberedEventTTL {
			delete(service.events, key)
			continue
		}
		// The events of the current run were located when they were refreshed.
		if _, done := located[key]; !done {
			pending[key] = event.hint
		}
	}
	service.eventMu.Unlock()
	for key, hint := range pending {
		located, err := service.inventory.LocatePlayback(ctx, inventory.PlaybackRefreshRequest{
			ConnectionID: hint.ConnectionID, AccountRemoteID: hint.AccountRemoteID,
			AccountName: hint.AccountName, RemoteItemID: hint.RemoteItemID,
		})
		if err != nil {
			return targets, err
		}
		if located.Updated {
			targets = targets.add(located.AccountItemID, located.PersonID, located.CanonicalID, key)
		}
	}
	return targets, nil
}

// forgetObservedEvents drops remembered events whose items have an observation now.
func (service *Service) forgetObservedEvents(targets eventTargets, observed map[string]Observation) {
	service.eventMu.Lock()
	defer service.eventMu.Unlock()
	for accountItemID, key := range targets.items {
		if _, seen := observed[accountItemID]; seen {
			delete(service.events, key)
		}
	}
}

// allowTargetedFallback reports whether a webhook that could not be applied
// to one item may start a full reconciliation. An item or account that a full
// reconciliation just failed to find will not be found by the next one
// either, for example an item in a library the server does not name in its
// webhooks, so repeated events for it would rescan everything for nothing.
func (service *Service) allowTargetedFallback(hint PlaybackRefreshHint, reason string) bool {
	var key string
	switch reason {
	case "item_not_in_inventory", "provider_item_not_found":
		key = "item\x00" + hint.ConnectionID + "\x00" + hint.RemoteItemID
	case "account_not_found", "ambiguous_account":
		key = "account\x00" + hint.ConnectionID + "\x00" + hint.AccountRemoteID + "\x00" + strings.ToLower(hint.AccountName)
	default:
		return true
	}
	now := service.now()
	service.fallbackMu.Lock()
	defer service.fallbackMu.Unlock()
	if last, seen := service.fallbacks[key]; seen && now.Sub(last) < targetedFallbackInterval {
		return false
	}
	if service.fallbacks == nil {
		service.fallbacks = make(map[string]time.Time)
	}
	// The map only grows with distinct unknown targets; drop expired entries
	// once it is large instead of on every call.
	if len(service.fallbacks) >= 1024 {
		for existing, last := range service.fallbacks {
			if now.Sub(last) >= targetedFallbackInterval {
				delete(service.fallbacks, existing)
			}
		}
	}
	service.fallbacks[key] = now
	return true
}

func (service *Service) reconcileView(ctx context.Context, previous map[string]Observation, view inventory.PlaybackView) (ReconcileReport, error) {
	return service.reconcileEvents(ctx, previous, view, eventTargets{})
}

// reconcileEvents reconciles a view. hinted names the items of the playback
// events that started this run. A group with a destination that turned out
// to hold an unobserved state is evaluated a second time, now with that
// state; a destination that changes yet again waits for the next run.
func (service *Service) reconcileEvents(ctx context.Context, previous map[string]Observation, view inventory.PlaybackView, hinted eventTargets) (ReconcileReport, error) {
	events, err := service.rememberedTargets(ctx, hinted)
	if err != nil {
		return ReconcileReport{}, err
	}
	report, err := service.reconcilePass(ctx, previous, view, events)
	service.forgetObservedEvents(events, previous)
	if err != nil || len(report.stale) == 0 {
		report.Active += len(report.stale)
		report.stale = nil
		return report, err
	}
	groups := report.stale
	report.stale = nil
	again, err := service.inventory.PlaybackViewForGroups(ctx, groups)
	if err != nil {
		return report, err
	}
	again.Issues = view.Issues
	sourceIDs := make([]string, 0, len(again.Items))
	for _, item := range again.Items {
		sourceIDs = append(sourceIDs, item.ID)
	}
	latest, err := service.repository.LatestObservedForSources(ctx, sourceIDs)
	if err != nil {
		return report, err
	}
	second, err := service.reconcilePass(ctx, latest, again, events)
	report.Observed += second.Observed
	report.Writes += second.Writes
	report.Active += second.Active + len(second.stale)
	report.Failed += second.Failed - len(view.Issues)
	report.Conflicts += second.Conflicts
	report.NewConflicts += second.NewConflicts
	report.ExistingConflicts += second.ExistingConflicts
	report.ResolvedConflicts += second.ResolvedConflicts
	report.Issues = append(report.Issues, second.Issues[min(len(view.Issues), len(second.Issues)):]...)
	return report, err
}

func (service *Service) reconcilePass(ctx context.Context, previous map[string]Observation, view inventory.PlaybackView, events eventTargets) (ReconcileReport, error) {
	propagation := newPropagationRun(ctx, service, "reconciliation")
	defer propagation.finish()
	peopleList, err := service.people.List(ctx)
	if err != nil {
		return ReconcileReport{}, err
	}
	// Groups with a write that failed or was deferred. Only these need their
	// write records settled when they turn out to be in order.
	unfinishedGroups, err := service.repository.PendingPropagationGroups(ctx)
	if err != nil {
		return ReconcileReport{}, err
	}
	unfinished := make(map[string]bool, len(unfinishedGroups))
	for _, group := range unfinishedGroups {
		unfinished[playbackGroupKey(group.PersonID, group.CanonicalID)] = true
	}
	initialized := make(map[string]bool, len(peopleList))
	for _, person := range peopleList {
		initialized[person.ID] = person.InitializedAt != nil
	}
	now := service.now().UTC()
	report := ReconcileReport{Failed: len(view.Issues), Issues: append([]inventory.ScanIssue(nil), view.Issues...)}
	affected := make(map[string]inventory.PlaybackItem)
	destinations := make(map[string][]inventory.PlaybackItem)
	pending := make(map[string]inventory.PlaybackItem)
	for _, item := range view.Items {
		if !view.Available(item) || !initialized[item.PersonID] || item.CanonicalID == "" ||
			(item.MatchStatus != inventory.MatchAutomatic && item.MatchStatus != inventory.MatchManual) {
			continue
		}
		report.CheckedItems++
		groupKey := playbackGroupKey(item.PersonID, item.CanonicalID)
		destinations[groupKey] = append(destinations[groupKey], item)
		prior, hasPrior := previous[item.ID]
		changed := hasPrior && !playbackEqual(prior.Playback, item.Playback)
		if hasPrior && !changed {
			if prior.ExplicitAction {
				pending[groupKey] = item
			}
			continue
		}
		explicit := changed
		provenance := "inventory reconciliation"
		if changed {
			// A provider can report our write after the next scheduled poll.
			echoSince := prior.ObservedAt
			echo, echoErr := service.repository.RecentOutboundMatch(ctx, item.ID, item.Playback, echoSince)
			if echoErr != nil {
				return report, echoErr
			}
			if echo {
				explicit = false
				provenance = "confirmed outbound echo"
			}
		}
		// An item seen for the first time normally only sets the baseline: its
		// state may be years old. When a playback event named this media for
		// this Person, progress on a first-seen copy is an action: on the copy
		// the event named, and on the Person's other copies too, so that they
		// compete by their own play times instead of being overwritten. A copy
		// the event did not name needs a play time of its own for that; without
		// one its age is unknown and it stays a baseline. "Unwatched" is never
		// promoted, so this can add progress elsewhere but not remove it.
		if !hasPrior && item.Playback.Status != providers.PlaybackUnwatched {
			if _, named := events.groups[groupKey]; named {
				if _, own := events.items[item.ID]; own || !item.Playback.LastPlayedAt.IsZero() {
					explicit, provenance = true, "first observation of media named by a playback event"
				}
			}
		}
		actionAt := now
		quality := "observed"
		if explicit && !item.Playback.LastPlayedAt.IsZero() {
			actionAt = item.Playback.LastPlayedAt
			quality = "provider"
		}
		fingerprint := id.Derive("playback-observation", item.ID, string(item.Playback.Status),
			strconv.FormatInt(item.Playback.PositionMS, 10), strconv.FormatInt(item.Playback.DurationMS, 10),
			strconv.FormatInt(item.Playback.LastPlayedAt.Unix(), 10))
		if changed {
			fingerprint = id.Derive("playback-transition", prior.ID, fingerprint)
		}
		observation := Observation{
			ID: id.Derive("observation", fingerprint), PersonID: item.PersonID, CanonicalID: item.CanonicalID,
			AccountItemID: item.ID, RemoteAccountID: item.RemoteAccountID, ProviderKind: item.ProviderKind,
			EventKind: "observed", Playback: item.Playback, ObservedAt: now, ActionAt: actionAt,
			TimeQuality: quality, ExplicitAction: explicit, Provenance: provenance, Fingerprint: fingerprint,
		}
		inserted, err := service.repository.RecordObservation(ctx, observation)
		if err != nil {
			return report, err
		}
		if inserted {
			report.Observed++
			previous[item.ID] = observation
			affected[groupKey] = item
		}
	}
	for groupKey, item := range pending {
		if playbackStatesDiffer(destinations[groupKey]) {
			affected[groupKey] = item
		}
	}
	// A write that failed or could not be confirmed has nothing left to do
	// once its destination, as just read, holds the state it was meant to bring.
	settled := make([]string, 0)
	for groupKey, items := range destinations {
		if !unfinished[groupKey] {
			continue
		}
		records, err := service.repository.UnfinishedPropagations(ctx, items[0].PersonID, items[0].CanonicalID)
		if err != nil {
			return report, err
		}
		for _, record := range records {
			for _, destination := range items {
				if destination.ID == record.DestinationID && playbackEqual(destination.Playback, record.Wanted) {
					settled = append(settled, record.Key)
					service.clearWritePause(destination.ID)
				}
			}
		}
	}
	if err := service.repository.SettlePropagations(ctx, settled, now); err != nil {
		return report, err
	}

	propagationBatches := make([]propagationBatch, 0, len(affected))
	for groupKey, item := range affected {
		open, err := service.repository.OpenConflictForCanonical(ctx, item.PersonID, item.CanonicalID)
		if err != nil {
			return report, err
		}
		if open {
			conflict, err := service.repository.OpenPlaybackConflict(ctx, item.PersonID, item.CanonicalID)
			if err != nil {
				return report, err
			}
			winner, advance := forwardConflictAdvance(conflict, previous)
			if advance && conflictAccountsAvailable(conflict, view) {
				unchanged, err := service.conflictPeerUnchanged(ctx, conflict, winner, previous, view)
				if err != nil {
					return report, err
				}
				advance = unchanged
			} else {
				advance = false
			}
			if advance {
				partial, err := propagation.propagateItems(ctx, winner, destinations[groupKey])
				if err != nil {
					return report, err
				}
				report.Writes += partial.Writes
				report.Active += partial.Active
				report.Failed += partial.Failed
				report.Issues = append(report.Issues, partial.Issues...)
				if len(partial.stale) > 0 {
					// A destination changed underneath; the conflict is judged again with it.
					report.stale = append(report.stale, partial.stale...)
					continue
				}
				if partial.Failed == 0 && partial.Active == 0 {
					if err := service.repository.SavePlaybackProjection(ctx, winner, now); err != nil {
						return report, err
					}
					if err := service.repository.SettleSupersededPropagations(ctx, winner.PersonID, winner.CanonicalID, winner.ID); err != nil {
						return report, err
					}
					if err := service.repository.ResolvePlaybackConflict(ctx, conflict.ID, winner.ID, now); err != nil {
						return report, err
					}
					report.ResolvedConflicts++
					logger := logging.FromContext(ctx, service.logger)
					logger.Info().Str("conflict_id", conflict.ID).Str("observation_id", winner.ID).
						Str("reason", "forward_advance").Msg("playback conflict superseded")
					continue
				}
			}
			report.Conflicts++
			report.ExistingConflicts++
			continue
		}
		observations, err := service.repository.LatestExplicitObservations(ctx, item.PersonID, item.CanonicalID, 12)
		if err != nil {
			return report, err
		}
		latestByAccount := make([]Observation, 0, 2)
		seenAccounts := make(map[string]bool)
		for _, observation := range observations {
			if seenAccounts[observation.RemoteAccountID] {
				continue
			}
			seenAccounts[observation.RemoteAccountID] = true
			latestByAccount = append(latestByAccount, observation)
			if len(latestByAccount) == 2 {
				break
			}
		}
		if len(latestByAccount) == 0 {
			continue
		}
		winner := latestByAccount[0]
		if len(latestByAccount) > 1 && playbackCompetes(winner.Playback, latestByAccount[1].Playback) &&
			absoluteDuration(winner.ActionAt.Sub(latestByAccount[1].ActionAt)) <= clockSkewWindow {
			left, right := latestByAccount[0], latestByAccount[1]
			if left.ID > right.ID {
				left, right = right, left
			}
			conflict := Conflict{
				ID:       id.Derive("playback-conflict", item.PersonID, item.CanonicalID, left.ID, right.ID),
				PersonID: item.PersonID, CanonicalID: item.CanonicalID, Left: left, Right: right,
				Reason: "Contradictory actions fall within the clock-skew window", Status: "open", CreatedAt: now,
			}
			if err := service.repository.CreatePlaybackConflict(ctx, conflict); err != nil {
				return report, err
			}
			report.Conflicts++
			report.NewConflicts++
			logger := logging.FromContext(ctx, service.logger)
			logger.Warn().Str("conflict_id", conflict.ID).Str("person_id", conflict.PersonID).
				Str("canonical_id", conflict.CanonicalID).Str("reason", conflict.Reason).Msg("playback conflict created")
			continue
		}
		if err := service.repository.SavePlaybackProjection(ctx, winner, now); err != nil {
			return report, err
		}
		if unfinished[groupKey] {
			// Writes that an earlier winner still had outstanding are moot now.
			if err := service.repository.SettleSupersededPropagations(ctx, winner.PersonID, winner.CanonicalID, winner.ID); err != nil {
				return report, err
			}
		}
		propagation.prefetchSessions(ctx, winner, destinations[groupKey])
		propagationBatches = append(propagationBatches, propagationBatch{winner: winner, items: destinations[groupKey]})
	}
	partial, err := propagation.propagateBatches(ctx, propagationBatches)
	if err != nil {
		return report, err
	}
	report.Writes += partial.Writes
	report.Active += partial.Active
	report.Failed += partial.Failed
	report.Issues = append(report.Issues, partial.Issues...)
	report.stale = append(report.stale, partial.stale...)
	return report, nil
}

func (service *Service) propagate(ctx context.Context, winner Observation, view inventory.PlaybackView) (ReconcileReport, error) {
	items := make([]inventory.PlaybackItem, 0)
	for _, item := range view.Items {
		if view.Available(item) && item.PersonID == winner.PersonID && item.CanonicalID == winner.CanonicalID &&
			(item.MatchStatus == inventory.MatchAutomatic || item.MatchStatus == inventory.MatchManual) {
			items = append(items, item)
		}
	}
	return service.propagateItems(ctx, winner, items)
}

func (service *Service) propagateItems(ctx context.Context, winner Observation, items []inventory.PlaybackItem) (ReconcileReport, error) {
	propagation := newPropagationRun(ctx, service, "reconciliation")
	defer propagation.finish()
	return propagation.propagateItems(ctx, winner, items)
}

func playbackGroupKey(personID, canonicalID string) string {
	return personID + "\x00" + canonicalID
}

func playbackStatesDiffer(items []inventory.PlaybackItem) bool {
	if len(items) < 2 {
		return false
	}
	baseline := items[0].Playback
	for _, item := range items[1:] {
		if !playbackEqual(baseline, item.Playback) {
			return true
		}
	}
	return false
}

func playbackCompetes(left, right providers.Playback) bool {
	if left.Status != right.Status {
		return true
	}
	if left.Status != providers.PlaybackInProgress {
		return false
	}
	return absoluteDuration(time.Duration(left.PositionMS-right.PositionMS)*time.Millisecond) > 30*time.Second
}

func absoluteDuration(value time.Duration) time.Duration {
	if value < 0 {
		return -value
	}
	return value
}
