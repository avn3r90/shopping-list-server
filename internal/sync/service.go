package sync

import (
	"context"
	"time"

	"shoplist-server/internal/store"
)

// ChangeObserver is notified after accepted state mutations change the global version.
type ChangeObserver interface {
	NotifyChange(version int64, originDeviceID string, listIDs []string)
}

// Service coordinates delta sync and mutation application.
type Service struct {
	store     *store.Store
	observers []ChangeObserver
	now       func() time.Time
}

// NewService creates a sync Service.
func NewService(st *store.Store, observers ...ChangeObserver) *Service {
	return &Service{
		store:     st,
		observers: observers,
		now:       time.Now,
	}
}

// AddObserver registers an additional ChangeObserver.
func (s *Service) AddObserver(obs ChangeObserver) {
	if obs != nil {
		s.observers = append(s.observers, obs)
	}
}

// GetDelta returns changes since the given version up to limit records visible to userID.
func (s *Service) GetDelta(ctx context.Context, userID string, since int64, limit int) (*store.SyncDelta, error) {
	return s.store.GetSyncDelta(ctx, userID, since, limit, s.now())
}

// ApplyChanges applies a batch of client mutations and notifies observers if version advanced.
func (s *Service) ApplyChanges(ctx context.Context, userID, deviceID string, mutations []store.MutationInput) (*store.ApplyMutationsOutput, error) {
	out, err := s.store.ApplyMutations(ctx, userID, deviceID, s.now(), mutations)
	if err != nil {
		return nil, err
	}
	if out.Changed {
		for _, obs := range s.observers {
			obs.NotifyChange(out.CurrentVersion, deviceID, out.ChangedListIDs)
		}
	}
	return out, nil
}

// AddItemsFromRecipe atomically creates list items from a recipe and notifies observers on new writes.
func (s *Service) AddItemsFromRecipe(
	ctx context.Context,
	listID, userID, deviceID, mutationID string,
	items []store.RecipeItemInput,
) (*store.FromRecipeOutput, error) {
	out, err := s.store.AddItemsFromRecipe(ctx, listID, userID, deviceID, mutationID, s.now(), items)
	if err != nil {
		return nil, err
	}
	if !out.Replayed && len(out.CreatedItems) > 0 {
		for _, obs := range s.observers {
			obs.NotifyChange(out.CurrentVersion, deviceID, []string{listID})
		}
	}
	return out, nil
}

// AddListMember grants targetUserID access to listID, bumps versions for late sync, and notifies observers.
func (s *Service) AddListMember(ctx context.Context, listID, actorUserID, actorDeviceID, targetUserID string) error {
	newVer, added, err := s.store.AddListMember(ctx, listID, actorUserID, targetUserID, false, s.now())
	if err != nil {
		return err
	}
	if added && newVer > 0 {
		for _, obs := range s.observers {
			obs.NotifyChange(newVer, actorDeviceID, []string{listID})
		}
	}
	return nil
}

// PruneExpiredLists soft-deletes expired inactive lists and notifies observers (WS only, empty originDeviceID).
func (s *Service) PruneExpiredLists(ctx context.Context, ttl time.Duration) (store.ExpiredListsResult, error) {
	res, err := s.store.PruneExpiredLists(ctx, ttl, s.now())
	if err != nil {
		return res, err
	}
	if len(res.ExpiredListIDs) > 0 {
		for _, obs := range s.observers {
			obs.NotifyChange(res.CurrentVersion, "", res.ExpiredListIDs)
		}
	}
	return res, nil
}
