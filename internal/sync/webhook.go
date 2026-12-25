package sync

import (
	"context"
	"strings"

	"github.com/nuxencs/seigo/internal/connections"
)

// WebhookEligible skips known accounts without initial sync and items in
// libraries that are not synchronized. Unknown or ambiguous identities keep
// the normal fallback.
func (service *Service) WebhookEligible(ctx context.Context, hint PlaybackRefreshHint) (bool, error) {
	servers, err := service.connections.List(ctx)
	if err != nil {
		return false, err
	}
	var selected *connections.RemoteAccount
	for _, server := range servers {
		if server.ID != hint.ConnectionID {
			continue
		}
		if hint.LibraryRemoteID != "" {
			for _, library := range server.Libraries {
				// The item is not in the inventory on purpose; looking for it would
				// only end in a full scan that cannot find it either.
				if library.RemoteID == hint.LibraryRemoteID && (!library.Enabled || !library.Supported) {
					return false, nil
				}
			}
		}
		for _, account := range server.Accounts {
			matches := hint.AccountRemoteID != "" && account.RemoteID == hint.AccountRemoteID
			if hint.AccountRemoteID == "" {
				matches = hint.AccountName != "" && strings.EqualFold(account.Name, hint.AccountName)
			}
			if !matches {
				continue
			}
			if selected != nil {
				return true, nil
			}
			selected = &account
		}
	}
	if selected == nil {
		return true, nil
	}
	people, err := service.people.List(ctx)
	if err != nil {
		return false, err
	}
	for _, person := range people {
		for _, mapping := range person.Mappings {
			if mapping.Account.ID == selected.ID {
				return person.InitializedAt != nil && len(person.Mappings) >= 2, nil
			}
		}
	}
	return false, nil
}
