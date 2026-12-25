package inventory

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/nuxencs/seigo/internal/connections"
	"github.com/nuxencs/seigo/internal/id"
	"github.com/nuxencs/seigo/internal/providers"
)

// Each worker retains one library's snapshots; bound both memory and provider load.
const maximumConcurrentInventoryServers = 2

type mappedAccount struct {
	personID string
	account  connections.RemoteAccount
}

type accountAccess struct {
	mappedAccount
	remote   connections.RemoteAccount
	endpoint providers.Endpoint
	// libraries holds the remote IDs of the libraries the account may read.
	// It is nil when the provider does not restrict libraries per account.
	libraries map[string]struct{}
}

func (access accountAccess) canRead(library connections.Library) bool {
	if access.libraries == nil {
		return true
	}
	_, ok := access.libraries[library.RemoteID]
	return ok
}

// splitLibraryAccesses separates the accounts that may read a library from the
// accounts it is not shared with.
func splitLibraryAccesses(accesses []accountAccess, library connections.Library) (readers, excluded []accountAccess) {
	readers = make([]accountAccess, 0, len(accesses))
	for _, access := range accesses {
		if access.canRead(library) {
			readers = append(readers, access)
		} else {
			excluded = append(excluded, access)
		}
	}
	return readers, excluded
}

type connectionScan struct {
	issues                                []ScanIssue
	providerDuration, persistenceDuration time.Duration
	providerItems, snapshots              int
	serverChanged                         bool
}

type libraryScan struct {
	snapshots        []AccountSnapshot
	issues           []ScanIssue
	providerDuration time.Duration
	providerItems    int
}

func (service *Service) prepareAccountAccesses(
	ctx context.Context,
	connection connections.Connection,
	mappedAccounts []mappedAccount,
) ([]accountAccess, []ScanIssue) {
	accesses := make([]accountAccess, 0, len(mappedAccounts))
	var issues []ScanIssue
	libraryReader, restrictsLibraries := service.providers.AccountLibraryReader(connection.Kind)
	for _, mapped := range mappedAccounts {
		_, account, endpoint, err := service.connections.InventoryAccess(ctx, mapped.account.ID)
		if err != nil {
			issues = append(issues, ScanIssue{
				ConnectionID: connection.ID, ConnectionName: connection.Name,
				AccountID: mapped.account.ID, AccountName: mapped.account.Name,
				Message: fmt.Sprintf("prepare %s account: %v", connection.Kind, err),
			})
			continue
		}
		access := accountAccess{mappedAccount: mapped, remote: account, endpoint: endpoint}
		// Ask the server which libraries the account may use. Reading or
		// writing another library fails, or reads data the account cannot use.
		if restrictsLibraries {
			remoteIDs, err := libraryReader.AccessibleLibraries(ctx, endpoint, account.RemoteID)
			if err != nil {
				issues = append(issues, ScanIssue{
					ConnectionID: connection.ID, ConnectionName: connection.Name,
					AccountID: mapped.account.ID, AccountName: mapped.account.Name,
					Message: fmt.Sprintf("list %s libraries for account: %v", connection.Kind, err),
				})
				continue
			}
			if remoteIDs != nil {
				access.libraries = make(map[string]struct{}, len(remoteIDs))
				for _, remoteID := range remoteIDs {
					access.libraries[remoteID] = struct{}{}
				}
			}
		}
		accesses = append(accesses, access)
	}
	return accesses, issues
}

func (service *Service) scanConnection(ctx context.Context, connection connections.Connection, mappedAccounts []mappedAccount, now time.Time) (connectionScan, error) {
	var scan connectionScan
	reader, err := service.providers.InventoryReader(connection.Kind)
	if err != nil {
		for _, mapped := range mappedAccounts {
			scan.issues = append(scan.issues, ScanIssue{
				ConnectionID: connection.ID, ConnectionName: connection.Name,
				AccountID: mapped.account.ID, AccountName: mapped.account.Name, Message: err.Error(),
			})
		}
		return scan, nil
	}
	playbackReader, _ := service.providers.PlaybackInventoryReader(connection.Kind)
	accesses, prepIssues := service.prepareAccountAccesses(ctx, connection, mappedAccounts)
	scan.issues = append(scan.issues, prepIssues...)
	for _, library := range connection.Libraries {
		if !library.Enabled || !library.Supported {
			continue
		}
		readers, excluded := splitLibraryAccesses(accesses, library)
		libResult := scanLibrary(ctx, connection, library, reader, playbackReader, readers, now)
		// An account the library is not shared with keeps no items in it.
		for _, access := range excluded {
			libResult.snapshots = append(libResult.snapshots, AccountSnapshot{AccountID: access.remote.ID, LibraryID: library.ID})
		}
		scan.providerDuration += libResult.providerDuration
		scan.providerItems += libResult.providerItems
		scan.issues = append(scan.issues, libResult.issues...)
		if len(libResult.snapshots) > 0 {
			persistenceStartedAt := time.Now()
			changed, err := service.saveInventorySnapshots(ctx, libResult.snapshots)
			if err != nil {
				return scan, fmt.Errorf("save inventory: %w", err)
			}
			scan.persistenceDuration += time.Since(persistenceStartedAt)
			scan.snapshots += len(libResult.snapshots)
			scan.serverChanged = scan.serverChanged || changed
		}
	}
	return scan, nil
}

func scanLibrary(
	ctx context.Context,
	connection connections.Connection,
	library connections.Library,
	reader providers.InventoryReader,
	playbackReader providers.PlaybackInventoryReader,
	accesses []accountAccess,
	now time.Time,
) libraryScan {
	var out libraryScan
	if len(accesses) == 0 {
		return out
	}
	semaphore := make(chan struct{}, providers.MaximumConcurrentInventoryRequestsPerServer)
	if len(accesses) > 1 && playbackReader != nil {
		return scanLibrarySharedMetadata(ctx, connection, library, reader, playbackReader, accesses, semaphore, now)
	}

	type accountResult struct {
		snapshot         AccountSnapshot
		providerItems    int
		providerDuration time.Duration
		err              error
	}
	results := make([]accountResult, len(accesses))
	var waitGroup sync.WaitGroup
	for index := range accesses {
		waitGroup.Go(func() {
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				results[index].err = ctx.Err()
				return
			}
			access := accesses[index]
			requestStartedAt := time.Now()
			providerItems, err := reader.ReadInventory(ctx, providers.InventoryRequest{
				Endpoint: access.endpoint, AccountRemoteID: access.remote.RemoteID,
				LibraryRemoteID: library.RemoteID, CollectionType: library.CollectionType,
			})
			results[index].providerDuration = time.Since(requestStartedAt)
			if err != nil {
				results[index].err = err
				return
			}
			results[index].providerItems = len(providerItems)
			results[index].snapshot = buildAccountSnapshot(connection, library, access, providerItems, now)
		})
	}
	waitGroup.Wait()
	out.snapshots = make([]AccountSnapshot, 0, len(results))
	for index, result := range results {
		out.providerDuration += result.providerDuration
		out.providerItems += result.providerItems
		access := accesses[index]
		if result.err != nil {
			out.issues = append(out.issues, ScanIssue{
				ConnectionID: connection.ID, ConnectionName: connection.Name,
				AccountID: access.remote.ID, AccountName: access.remote.Name,
				LibraryID: library.ID, LibraryName: library.Name,
				Message: fmt.Sprintf("read %s library: %v", connection.Kind, result.err),
			})
			continue
		}
		out.snapshots = append(out.snapshots, result.snapshot)
	}
	return out
}

// scanLibrarySharedMetadata reads full item metadata once (preferring an
// administrator account) and reads lightweight playback records for additional
// accounts on the same server, falling back to a full read for any account that
// observes items absent from the primary metadata set.
func scanLibrarySharedMetadata(
	ctx context.Context,
	connection connections.Connection,
	library connections.Library,
	reader providers.InventoryReader,
	playbackReader providers.PlaybackInventoryReader,
	accesses []accountAccess,
	semaphore chan struct{},
	now time.Time,
) libraryScan {
	var out libraryScan
	primaryIndex := 0
	for index, access := range accesses {
		if access.remote.IsAdministrator {
			primaryIndex = index
			break
		}
	}

	type accountRead struct {
		fullItems        []providers.InventoryItem
		playbackRecords  []providers.PlaybackRecord
		providerDuration time.Duration
		err              error
	}
	reads := make([]accountRead, len(accesses))
	var waitGroup sync.WaitGroup
	for index := range accesses {
		waitGroup.Go(func() {
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				reads[index].err = ctx.Err()
				return
			}
			access := accesses[index]
			request := providers.InventoryRequest{
				Endpoint: access.endpoint, AccountRemoteID: access.remote.RemoteID,
				LibraryRemoteID: library.RemoteID, CollectionType: library.CollectionType,
			}
			started := time.Now()
			if index == primaryIndex {
				reads[index].fullItems, reads[index].err = reader.ReadInventory(ctx, request)
			} else {
				reads[index].playbackRecords, reads[index].err = playbackReader.ReadAccountPlayback(ctx, request)
			}
			reads[index].providerDuration = time.Since(started)
		})
	}
	waitGroup.Wait()

	metaByRemoteID := make(map[string]providers.InventoryItem)
	addMetadata := func(items []providers.InventoryItem) {
		for _, item := range items {
			if item.RemoteID != "" {
				metaByRemoteID[item.RemoteID] = item
			}
		}
	}
	if reads[primaryIndex].err == nil {
		addMetadata(reads[primaryIndex].fullItems)
	}

	// If the primary read failed, promote the first healthy secondary account to
	// supply library metadata before falling back on any remaining accounts.
	if len(metaByRemoteID) == 0 && reads[primaryIndex].err != nil {
		for index := range accesses {
			if index == primaryIndex || reads[index].err != nil {
				continue
			}
			access := accesses[index]
			started := time.Now()
			fullItems, err := reader.ReadInventory(ctx, providers.InventoryRequest{
				Endpoint: access.endpoint, AccountRemoteID: access.remote.RemoteID,
				LibraryRemoteID: library.RemoteID, CollectionType: library.CollectionType,
			})
			reads[index].providerDuration += time.Since(started)
			if err != nil {
				reads[index].err = err
				continue
			}
			reads[index].fullItems = fullItems
			reads[index].playbackRecords = nil
			addMetadata(fullItems)
			break
		}
	}

	// Reconstruct secondary snapshots from shared metadata, falling back to a full
	// read for any account that sees an item missing from the shared metadata map.
	var fallbackIndices []int
	reconstructed := make([][]providers.InventoryItem, len(accesses))
	for index := range accesses {
		if reads[index].err != nil {
			continue
		}
		if reads[index].fullItems != nil {
			reconstructed[index] = reads[index].fullItems
			continue
		}
		records := reads[index].playbackRecords
		items := make([]providers.InventoryItem, 0, len(records))
		missingMeta := false
		for _, record := range records {
			if record.RemoteID == "" {
				continue
			}
			meta, ok := metaByRemoteID[record.RemoteID]
			if !ok {
				missingMeta = true
				break
			}
			playback := record.Playback
			if playback.DurationMS == 0 {
				playback.DurationMS = meta.DurationMS
			}
			meta.Playback = playback
			items = append(items, meta)
		}
		if missingMeta {
			fallbackIndices = append(fallbackIndices, index)
			continue
		}
		reconstructed[index] = items
	}

	if len(fallbackIndices) > 0 {
		var fallbackGroup sync.WaitGroup
		for _, index := range fallbackIndices {
			fallbackGroup.Go(func() {
				select {
				case semaphore <- struct{}{}:
					defer func() { <-semaphore }()
				case <-ctx.Done():
					reads[index].err = ctx.Err()
					return
				}
				access := accesses[index]
				started := time.Now()
				fullItems, err := reader.ReadInventory(ctx, providers.InventoryRequest{
					Endpoint: access.endpoint, AccountRemoteID: access.remote.RemoteID,
					LibraryRemoteID: library.RemoteID, CollectionType: library.CollectionType,
				})
				reads[index].providerDuration += time.Since(started)
				if err != nil {
					reads[index].err = err
					return
				}
				reconstructed[index] = fullItems
			})
		}
		fallbackGroup.Wait()
	}

	out.snapshots = make([]AccountSnapshot, 0, len(accesses))
	for index, read := range reads {
		out.providerDuration += read.providerDuration
		access := accesses[index]
		if read.err != nil {
			out.issues = append(out.issues, ScanIssue{
				ConnectionID: connection.ID, ConnectionName: connection.Name,
				AccountID: access.remote.ID, AccountName: access.remote.Name,
				LibraryID: library.ID, LibraryName: library.Name,
				Message: fmt.Sprintf("read %s library: %v", connection.Kind, read.err),
			})
			continue
		}
		out.providerItems += len(reconstructed[index])
		out.snapshots = append(out.snapshots, buildAccountSnapshot(connection, library, access, reconstructed[index], now))
	}
	return out
}

func buildAccountSnapshot(
	connection connections.Connection,
	library connections.Library,
	access accountAccess,
	providerItems []providers.InventoryItem,
	now time.Time,
) AccountSnapshot {
	items := make([]AccountItem, 0, len(providerItems))
	for _, item := range providerItems {
		if item.RemoteID == "" || item.Title == "" {
			continue
		}
		if item.Playback.DurationMS == 0 {
			item.Playback.DurationMS = item.DurationMS
		}
		items = append(items, AccountItem{
			ID:           id.Derive("source-item", access.remote.ID, item.RemoteID),
			ServerItemID: id.Derive("server-item", connection.ID, item.RemoteID), PersonID: access.personID,
			RemoteAccountID: access.remote.ID, LibraryID: library.ID, ConnectionID: connection.ID,
			ProviderKind: connection.Kind, RemoteID: item.RemoteID, MediaType: item.Type,
			Title: item.Title, NormalizedTitle: normalizeTitle(item.Title), Year: item.Year,
			SeriesTitle: item.SeriesTitle, SeasonNumber: item.SeasonNumber, EpisodeNumber: item.EpisodeNumber,
			DurationMS: item.DurationMS, Path: item.Path, NormalizedPath: normalizePath(item.Path),
			DirectIDs: item.DirectIDs, SeriesIDs: item.SeriesIDs, Playback: item.Playback, ScannedAt: now,
		})
	}
	return AccountSnapshot{AccountID: access.remote.ID, LibraryID: library.ID, ScannedAt: now, Items: items}
}
