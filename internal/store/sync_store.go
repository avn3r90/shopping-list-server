package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

const (
	MaxClockSkewClamp  = 5 * time.Minute
	MaxClockSkewReject = 24 * time.Hour

	MaxListsPerUser   = 100
	MaxItemsPerList   = 500
	MaxQuantityRunes  = 80
	MaxMutationsBatch = 200
)

type SyncDelta struct {
	Since          int64           `json:"since"`
	NextSince      int64           `json:"next_since"`
	CurrentVersion int64           `json:"current_version"`
	HasMore        bool            `json:"has_more"`
	ServerTime     string          `json:"server_time"`
	Members        []MemberSummary `json:"members"`
	Lists          []ShoppingList  `json:"lists"`
	Items          []ShoppingItem  `json:"items"`
}

type MutationInput struct {
	MutationID string          `json:"mutation_id"`
	Type       string          `json:"type"`
	EntityID   string          `json:"entity_id"`
	UpdatedAt  string          `json:"updated_at"`
	Payload    json.RawMessage `json:"payload"`
}

type ListUpsertPayload struct {
	Name      string `json:"name"`
	SortOrder int    `json:"sort_order"`
	IsPrivate *bool  `json:"is_private"`
	IsPinned  *bool  `json:"is_pinned"`
}

type ItemUpsertPayload struct {
	ListID   string  `json:"list_id"`
	Name     string  `json:"name"`
	Quantity *string `json:"quantity"`
	Checked  bool    `json:"checked"`
}

type ItemDeletePayload struct {
	ListID string `json:"list_id"`
}

type MutationError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type MutationResult struct {
	MutationID string         `json:"mutation_id"`
	EntityID   string         `json:"entity_id"`
	Status     string         `json:"status"`
	Version    int64          `json:"version,omitempty"`
	Record     any            `json:"record,omitempty"`
	Error      *MutationError `json:"error,omitempty"`
}

type ApplyMutationsOutput struct {
	CurrentVersion int64
	Results        []MutationResult
	Changed        bool
	ChangedListIDs []string
}

type RecipeItemInput struct {
	Name     string
	Quantity *string
}

type FromRecipeOutput struct {
	ListID         string         `json:"list_id"`
	CurrentVersion int64          `json:"current_version"`
	CreatedItems   []ShoppingItem `json:"created_items"`
	Replayed       bool           `json:"-"`
}

type ExpiredListsResult struct {
	CurrentVersion int64
	ExpiredListIDs []string
}

type DatabasePruneResult struct {
	DeletedItems       int64
	DeletedLists       int64
	DeletedIdempotency int64
	DeletedInvites     int64
	DeletedWSTickets   int64
	MinAvailableVer    int64
	Vacuumed           bool
}

// GetSyncDelta returns changes strictly newer than since for lists the user is a member of.
func (s *Store) GetSyncDelta(ctx context.Context, userID string, since int64, limit int, now time.Time) (*SyncDelta, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("begin read tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var currentVersion, minAvailable int64
	if err := tx.QueryRowContext(ctx, `SELECT current_version, min_available_version FROM sync_state WHERE id = 1`).
		Scan(&currentVersion, &minAvailable); err != nil {
		return nil, fmt.Errorf("read sync_state: %w", err)
	}

	if since < minAvailable || since > currentVersion {
		return nil, ErrSyncResetRequired
	}

	fetchLimit := limit + 1
	listRows, err := tx.QueryContext(ctx, `
		SELECT sl.id, sl.name, sl.sort_order, sl.is_private, sl.is_pinned, sl.deleted, sl.updated_at, sl.updated_by_user_id, sl.updated_by_device_id, sl.version
		FROM shopping_lists sl
		JOIN list_members lm ON lm.list_id = sl.id
		WHERE lm.user_id = ? AND sl.version > ? AND sl.version <= ?
		ORDER BY sl.version ASC
		LIMIT ?
	`, userID, since, currentVersion, fetchLimit)
	if err != nil {
		return nil, fmt.Errorf("query lists delta: %w", err)
	}
	var allLists []ShoppingList
	for listRows.Next() {
		var l ShoppingList
		var privInt, pinInt, delInt int
		var updStr string
		if err := listRows.Scan(&l.ID, &l.Name, &l.SortOrder, &privInt, &pinInt, &delInt, &updStr, &l.UpdatedByUserID, &l.UpdatedByDeviceID, &l.Version); err != nil {
			_ = listRows.Close()
			return nil, fmt.Errorf("scan list delta: %w", err)
		}
		l.IsPrivate = privInt != 0
		l.IsPinned = pinInt != 0
		l.Deleted = delInt != 0
		t, err := ParseTime(updStr)
		if err != nil {
			_ = listRows.Close()
			return nil, fmt.Errorf("parse list updated_at: %w", err)
		}
		l.UpdatedAt = t
		allLists = append(allLists, l)
	}
	if err := listRows.Err(); err != nil {
		_ = listRows.Close()
		return nil, err
	}
	_ = listRows.Close()

	itemRows, err := tx.QueryContext(ctx, `
		SELECT si.id, si.list_id, si.name, si.quantity, si.checked, si.deleted, si.updated_at, si.updated_by_user_id, si.updated_by_device_id, si.version
		FROM shopping_items si
		JOIN list_members lm ON lm.list_id = si.list_id
		WHERE lm.user_id = ? AND si.version > ? AND si.version <= ?
		ORDER BY si.version ASC
		LIMIT ?
	`, userID, since, currentVersion, fetchLimit)
	if err != nil {
		return nil, fmt.Errorf("query items delta: %w", err)
	}
	var allItems []ShoppingItem
	for itemRows.Next() {
		var it ShoppingItem
		var qty sql.NullString
		var chkInt, delInt int
		var updStr string
		if err := itemRows.Scan(&it.ID, &it.ListID, &it.Name, &qty, &chkInt, &delInt, &updStr, &it.UpdatedByUserID, &it.UpdatedByDeviceID, &it.Version); err != nil {
			_ = itemRows.Close()
			return nil, fmt.Errorf("scan item delta: %w", err)
		}
		if qty.Valid {
			v := qty.String
			it.Quantity = &v
		}
		it.Checked = chkInt != 0
		it.Deleted = delInt != 0
		t, err := ParseTime(updStr)
		if err != nil {
			_ = itemRows.Close()
			return nil, fmt.Errorf("parse item updated_at: %w", err)
		}
		it.UpdatedAt = t
		allItems = append(allItems, it)
	}
	if err := itemRows.Err(); err != nil {
		_ = itemRows.Close()
		return nil, err
	}
	_ = itemRows.Close()

	// Merge-sort lists and items by strictly ascending version up to limit.
	listsOut := make([]ShoppingList, 0)
	itemsOut := make([]ShoppingItem, 0)
	li, ii := 0, 0
	taken := 0
	var maxReturnedVersion int64
	for taken < limit && (li < len(allLists) || ii < len(allItems)) {
		takeList := false
		if ii >= len(allItems) {
			takeList = true
		} else if li < len(allLists) && allLists[li].Version < allItems[ii].Version {
			takeList = true
		}
		if takeList {
			l := allLists[li]
			listsOut = append(listsOut, l)
			maxReturnedVersion = l.Version
			li++
		} else {
			it := allItems[ii]
			itemsOut = append(itemsOut, it)
			maxReturnedVersion = it.Version
			ii++
		}
		taken++
	}

	hasMore := (li < len(allLists)) || (ii < len(allItems))
	nextSince := currentVersion
	if hasMore {
		nextSince = maxReturnedVersion
	}

	// Query members: all active household users in shared mode, or users sharing a list in isolated mode.
	var memberRows *sql.Rows
	if s.sharedHousehold {
		memberRows, err = tx.QueryContext(ctx, `
			SELECT id, display_name
			FROM users
			WHERE disabled = 0
			ORDER BY created_at ASC
		`)
	} else {
		memberRows, err = tx.QueryContext(ctx, `
			SELECT DISTINCT u.id, u.display_name
			FROM users u
			WHERE u.disabled = 0
			  AND (
			    u.id = ?
			    OR EXISTS (
			      SELECT 1
			      FROM list_members lm1
			      JOIN list_members lm2 ON lm1.list_id = lm2.list_id
			      WHERE lm1.user_id = ? AND lm2.user_id = u.id
			    )
			  )
			ORDER BY u.created_at ASC
		`, userID, userID)
	}
	if err != nil {
		return nil, fmt.Errorf("query members: %w", err)
	}
	members := make([]MemberSummary, 0)
	for memberRows.Next() {
		var m MemberSummary
		if err := memberRows.Scan(&m.ID, &m.DisplayName); err != nil {
			_ = memberRows.Close()
			return nil, fmt.Errorf("scan member: %w", err)
		}
		members = append(members, m)
	}
	if err := memberRows.Err(); err != nil {
		_ = memberRows.Close()
		return nil, err
	}
	_ = memberRows.Close()

	return &SyncDelta{
		Since:          since,
		NextSince:      nextSince,
		CurrentVersion: currentVersion,
		HasMore:        hasMore,
		ServerTime:     FormatTime(now),
		Members:        members,
		Lists:          listsOut,
		Items:          itemsOut,
	}, nil
}

// ApplyMutations processes client mutations sequentially with idempotency, membership checks, limits, and LWW.
func (s *Store) ApplyMutations(ctx context.Context, userID, deviceID string, now time.Time, mutations []MutationInput) (*ApplyMutationsOutput, error) {
	nowUTC := now.UTC().Truncate(time.Millisecond)
	nowStr := FormatTime(nowUTC)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin write tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var currentVersion int64
	if err := tx.QueryRowContext(ctx, `SELECT current_version FROM sync_state WHERE id = 1`).Scan(&currentVersion); err != nil {
		return nil, fmt.Errorf("read sync_state: %w", err)
	}

	results := make([]MutationResult, 0, len(mutations))
	changed := false
	changedListSet := make(map[string]struct{})

	for _, m := range mutations {
		if IsValidUUID(m.MutationID) {
			var storedJSON string
			err := tx.QueryRowContext(ctx, `
				SELECT result_json FROM idempotency_records WHERE device_id = ? AND mutation_id = ?
			`, deviceID, m.MutationID).Scan(&storedJSON)
			if err == nil {
				var prev MutationResult
				if uErr := json.Unmarshal([]byte(storedJSON), &prev); uErr == nil {
					prev.Status = "already_applied"
					results = append(results, prev)
					continue
				}
			} else if !errors.Is(err, sql.ErrNoRows) {
				return nil, fmt.Errorf("idempotency lookup: %w", err)
			}
		}

		res, listIDChanged, applied, err := s.processSingleMutation(ctx, tx, userID, deviceID, nowUTC, m, &currentVersion)
		if err != nil {
			return nil, err
		}
		if applied {
			changed = true
			if listIDChanged != "" {
				changedListSet[listIDChanged] = struct{}{}
			}
		}

		if IsValidUUID(m.MutationID) {
			rawJSON, err := json.Marshal(res)
			if err != nil {
				return nil, fmt.Errorf("marshal idempotency result: %w", err)
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO idempotency_records (device_id, mutation_id, result_json, created_at)
				VALUES (?, ?, ?, ?)
			`, deviceID, m.MutationID, string(rawJSON), nowStr); err != nil {
				return nil, fmt.Errorf("insert idempotency record: %w", err)
			}
		}

		results = append(results, res)
	}

	if changed {
		if _, err := tx.ExecContext(ctx, `UPDATE sync_state SET current_version = ? WHERE id = 1`, currentVersion); err != nil {
			return nil, fmt.Errorf("update sync_state: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit mutations: %w", err)
	}

	changedListIDs := make([]string, 0, len(changedListSet))
	for id := range changedListSet {
		changedListIDs = append(changedListIDs, id)
	}

	return &ApplyMutationsOutput{
		CurrentVersion: currentVersion,
		Results:        results,
		Changed:        changed,
		ChangedListIDs: changedListIDs,
	}, nil
}

// AddItemsFromRecipe atomically inserts shopping items derived from a recipe after checking membership & limits.
func (s *Store) AddItemsFromRecipe(
	ctx context.Context,
	listID, userID, deviceID string,
	mutationID string,
	now time.Time,
	items []RecipeItemInput,
) (*FromRecipeOutput, error) {
	nowUTC := now.UTC().Truncate(time.Millisecond)
	nowStr := FormatTime(nowUTC)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if mutationID != "" && IsValidUUID(mutationID) {
		var storedJSON string
		err := tx.QueryRowContext(ctx, `
			SELECT result_json FROM idempotency_records WHERE device_id = ? AND mutation_id = ?
		`, deviceID, mutationID).Scan(&storedJSON)
		if err == nil {
			var prev FromRecipeOutput
			if uErr := json.Unmarshal([]byte(storedJSON), &prev); uErr == nil {
				prev.Replayed = true
				return &prev, nil
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("idempotency lookup: %w", err)
		}
	}

	parentList, found, err := getListTx(ctx, tx, listID)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, ErrListNotFound
	}
	isMember, err := isListMemberTx(ctx, tx, listID, userID)
	if err != nil {
		return nil, err
	}
	if !isMember {
		return nil, ErrForbidden
	}
	if parentList.Deleted {
		return nil, ErrListDeleted
	}

	activeItems, err := countActiveItemsInListTx(ctx, tx, listID)
	if err != nil {
		return nil, err
	}
	if activeItems+len(items) > MaxItemsPerList {
		return nil, fmt.Errorf("%w: list item limit (%d) exceeded", ErrLimitExceeded, MaxItemsPerList)
	}

	var currentVersion int64
	if err := tx.QueryRowContext(ctx, `SELECT current_version FROM sync_state WHERE id = 1`).Scan(&currentVersion); err != nil {
		return nil, fmt.Errorf("read sync_state: %w", err)
	}

	created := make([]ShoppingItem, 0, len(items))
	for _, in := range items {
		itemID, err := NewUUID()
		if err != nil {
			return nil, err
		}
		currentVersion++
		rec := ShoppingItem{
			ID:                itemID,
			ListID:            listID,
			Name:              in.Name,
			Quantity:          in.Quantity,
			Checked:           false,
			Deleted:           false,
			UpdatedAt:         nowUTC,
			UpdatedByUserID:   userID,
			UpdatedByDeviceID: deviceID,
			Version:           currentVersion,
		}
		if err := upsertItemTx(ctx, tx, rec); err != nil {
			return nil, fmt.Errorf("insert recipe item: %w", err)
		}
		created = append(created, rec)
	}

	if len(created) > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE sync_state SET current_version = ? WHERE id = 1`, currentVersion); err != nil {
			return nil, fmt.Errorf("update sync_state: %w", err)
		}
	}

	out := &FromRecipeOutput{
		ListID:         listID,
		CurrentVersion: currentVersion,
		CreatedItems:   created,
	}

	if mutationID != "" && IsValidUUID(mutationID) {
		rawJSON, err := json.Marshal(out)
		if err != nil {
			return nil, fmt.Errorf("marshal recipe idempotency: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO idempotency_records (device_id, mutation_id, result_json, created_at)
			VALUES (?, ?, ?, ?)
		`, deviceID, mutationID, string(rawJSON), nowStr); err != nil {
			return nil, fmt.Errorf("insert recipe idempotency: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit recipe items: %w", err)
	}
	return out, nil
}

// AddListMember grants userID membership on listID if actorUserID is already a member (or bypassOwnership for CLI).
// When a new member is added, it bumps the version of the list and its items (without altering LWW timestamps)
// so an existing user with since > 0 receives the list and items on their next /sync.
func (s *Store) AddListMember(ctx context.Context, listID, actorUserID, targetUserID string, bypassOwnership bool, now time.Time) (int64, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()

	list, found, err := getListTx(ctx, tx, listID)
	if err != nil {
		return 0, false, err
	} else if !found {
		return 0, false, ErrNotFound
	}
	if list.IsPrivate {
		return 0, false, ErrForbidden
	}

	if !bypassOwnership {
		ok, err := isListMemberTx(ctx, tx, listID, actorUserID)
		if err != nil {
			return 0, false, err
		}
		if !ok {
			return 0, false, ErrForbidden
		}
	}

	var disabledInt int
	err = tx.QueryRowContext(ctx, `SELECT disabled FROM users WHERE id = ?`, targetUserID).Scan(&disabledInt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, ErrNotFound
	}
	if err != nil {
		return 0, false, err
	}
	if disabledInt != 0 {
		return 0, false, ErrUserDisabled
	}

	res, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO list_members (list_id, user_id, role, added_at)
		VALUES (?, ?, 'member', ?)
	`, listID, targetUserID, FormatTime(now))
	if err != nil {
		return 0, false, err
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		if err := tx.Commit(); err != nil {
			return 0, false, err
		}
		return 0, false, nil
	}

	var currentVersion int64
	if err := tx.QueryRowContext(ctx, `SELECT current_version FROM sync_state WHERE id = 1`).Scan(&currentVersion); err != nil {
		return 0, false, fmt.Errorf("read sync_state: %w", err)
	}

	currentVersion++
	if _, err := tx.ExecContext(ctx, `UPDATE shopping_lists SET version = ? WHERE id = ?`, currentVersion, listID); err != nil {
		return 0, false, fmt.Errorf("bump list version: %w", err)
	}

	itemRows, err := tx.QueryContext(ctx, `SELECT id FROM shopping_items WHERE list_id = ? ORDER BY version ASC`, listID)
	if err != nil {
		return 0, false, fmt.Errorf("query list items for version bump: %w", err)
	}
	var itemIDs []string
	for itemRows.Next() {
		var iid string
		if err := itemRows.Scan(&iid); err != nil {
			_ = itemRows.Close()
			return 0, false, err
		}
		itemIDs = append(itemIDs, iid)
	}
	if err := itemRows.Err(); err != nil {
		_ = itemRows.Close()
		return 0, false, err
	}
	_ = itemRows.Close()

	for _, iid := range itemIDs {
		currentVersion++
		if _, err := tx.ExecContext(ctx, `UPDATE shopping_items SET version = ? WHERE id = ?`, currentVersion, iid); err != nil {
			return 0, false, fmt.Errorf("bump item version: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx, `UPDATE sync_state SET current_version = ? WHERE id = 1`, currentVersion); err != nil {
		return 0, false, fmt.Errorf("update sync_state: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return currentVersion, true, nil
}

// RemoveListMember revokes targetUserID's membership from listID.
func (s *Store) RemoveListMember(ctx context.Context, listID, actorUserID, targetUserID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, found, err := getListTx(ctx, tx, listID); err != nil {
		return err
	} else if !found {
		return ErrNotFound
	}

	ok, err := isListMemberTx(ctx, tx, listID, actorUserID)
	if err != nil {
		return err
	}
	if !ok {
		return ErrForbidden
	}

	res, err := tx.ExecContext(ctx, `DELETE FROM list_members WHERE list_id = ? AND user_id = ? AND role != 'owner'`, listID, targetUserID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// ListAuthorizedUserIDsForLists returns the set of user IDs that belong to at least one list in listIDs.
func (s *Store) ListAuthorizedUserIDsForLists(ctx context.Context, listIDs []string) (map[string]bool, error) {
	byUser, err := s.ListAuthorizedUsersByLists(ctx, listIDs)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool, len(byUser))
	for uid := range byUser {
		allowed[uid] = true
	}
	return allowed, nil
}

// ListAuthorizedUsersByLists returns map[userID]map[listID]bool for memberships on any list in listIDs.
func (s *Store) ListAuthorizedUsersByLists(ctx context.Context, listIDs []string) (map[string]map[string]bool, error) {
	if len(listIDs) == 0 {
		return map[string]map[string]bool{}, nil
	}
	placeholders := make([]string, len(listIDs))
	args := make([]any, len(listIDs))
	for i, id := range listIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	query := fmt.Sprintf(`SELECT list_id, user_id FROM list_members WHERE list_id IN (%s)`, strings.Join(placeholders, ","))
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	allowed := make(map[string]map[string]bool)
	for rows.Next() {
		var lid, uid string
		if err := rows.Scan(&lid, &uid); err != nil {
			return nil, err
		}
		if allowed[uid] == nil {
			allowed[uid] = make(map[string]bool)
		}
		allowed[uid][lid] = true
	}
	return allowed, rows.Err()
}

// PruneExpiredLists soft-deletes non-default lists that have zero active unchecked items
// and whose last activity (list or any item update, including deleted items) is older than ttl.
func (s *Store) PruneExpiredLists(ctx context.Context, ttl time.Duration, now time.Time) (ExpiredListsResult, error) {
	var out ExpiredListsResult
	nowUTC := now.UTC().Truncate(time.Millisecond)
	nowStr := FormatTime(nowUTC)
	cutoff := nowUTC.Add(-ttl)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return out, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
		SELECT sl.id,
		       sl.updated_at,
		       COALESCE((SELECT MAX(si.updated_at) FROM shopping_items si WHERE si.list_id = sl.id), sl.updated_at) AS max_item_upd
		FROM shopping_lists sl
		WHERE sl.deleted = 0
		  AND sl.is_pinned = 0
		  AND sl.id != ?
		  AND NOT EXISTS (
		      SELECT 1
		      FROM shopping_items si
		      WHERE si.list_id = sl.id
		        AND si.deleted = 0
		        AND si.checked = 0
		  )
	`, DefaultShoppingListID)
	if err != nil {
		return out, fmt.Errorf("query candidate expired lists: %w", err)
	}

	var toExpire []string
	for rows.Next() {
		var listID, listUpdStr, itemMaxStr string
		if err := rows.Scan(&listID, &listUpdStr, &itemMaxStr); err != nil {
			_ = rows.Close()
			return out, err
		}
		listUpd, err := ParseTime(listUpdStr)
		if err != nil {
			_ = rows.Close()
			return out, fmt.Errorf("parse list updated_at: %w", err)
		}
		itemMax, err := ParseTime(itemMaxStr)
		if err != nil {
			_ = rows.Close()
			return out, fmt.Errorf("parse item max updated_at: %w", err)
		}
		lastActivity := listUpd
		if itemMax.After(lastActivity) {
			lastActivity = itemMax
		}
		if !lastActivity.After(cutoff) {
			toExpire = append(toExpire, listID)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return out, err
	}
	_ = rows.Close()

	if len(toExpire) == 0 {
		return out, nil
	}

	var currentVersion int64
	if err := tx.QueryRowContext(ctx, `SELECT current_version FROM sync_state WHERE id = 1`).Scan(&currentVersion); err != nil {
		return out, fmt.Errorf("read sync_state: %w", err)
	}

	for _, listID := range toExpire {
		currentVersion++
		if _, err := tx.ExecContext(ctx, `
			UPDATE shopping_lists
			SET deleted = 1,
			    updated_at = ?,
			    updated_by_user_id = ?,
			    updated_by_device_id = ?,
			    version = ?
			WHERE id = ?
		`, nowStr, SystemCreatorID, SystemCreatorID, currentVersion, listID); err != nil {
			return out, fmt.Errorf("expire list %s: %w", listID, err)
		}
	}

	if _, err := tx.ExecContext(ctx, `UPDATE sync_state SET current_version = ? WHERE id = 1`, currentVersion); err != nil {
		return out, fmt.Errorf("update sync_state: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return out, fmt.Errorf("commit expired lists: %w", err)
	}

	out.CurrentVersion = currentVersion
	out.ExpiredListIDs = toExpire
	return out, nil
}

// PruneDatabase removes old soft-deleted tombstones (advancing min_available_version so
// stale clients receive 410 SYNC_RESET_REQUIRED), expired idempotency records, old invites,
// and expired/used WebSocket tickets, then checkpoints WAL and vacuums free pages.
func (s *Store) PruneDatabase(ctx context.Context, tombstoneRetention, idempotencyRetention time.Duration, now time.Time) (DatabasePruneResult, error) {
	var res DatabasePruneResult
	nowUTC := now.UTC().Truncate(time.Millisecond)
	nowStr := FormatTime(nowUTC)
	tombstoneCutoff := FormatTime(nowUTC.Add(-tombstoneRetention))
	idempotencyCutoff := FormatTime(nowUTC.Add(-idempotencyRetention))

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var maxPurgedVer int64
	var maxItemVer int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(version), 0)
		FROM shopping_items
		WHERE deleted = 1 AND updated_at <= ?
	`, tombstoneCutoff).Scan(&maxItemVer); err != nil {
		return res, fmt.Errorf("query max purged item version: %w", err)
	}
	if maxItemVer > maxPurgedVer {
		maxPurgedVer = maxItemVer
	}

	delItemsRes, err := tx.ExecContext(ctx, `
		DELETE FROM shopping_items
		WHERE deleted = 1 AND updated_at <= ?
	`, tombstoneCutoff)
	if err != nil {
		return res, fmt.Errorf("delete old item tombstones: %w", err)
	}
	res.DeletedItems, _ = delItemsRes.RowsAffected()

	listRows, err := tx.QueryContext(ctx, `
		SELECT sl.id, sl.version
		FROM shopping_lists sl
		WHERE sl.deleted = 1
		  AND sl.id != ?
		  AND sl.updated_at <= ?
		  AND NOT EXISTS (
		      SELECT 1 FROM shopping_items si
		      WHERE si.list_id = sl.id AND si.updated_at > ?
		  )
	`, DefaultShoppingListID, tombstoneCutoff, tombstoneCutoff)
	if err != nil {
		return res, fmt.Errorf("query old list tombstones: %w", err)
	}
	type purgedList struct {
		id  string
		ver int64
	}
	var toPurge []purgedList
	for listRows.Next() {
		var pl purgedList
		if err := listRows.Scan(&pl.id, &pl.ver); err != nil {
			_ = listRows.Close()
			return res, err
		}
		toPurge = append(toPurge, pl)
		if pl.ver > maxPurgedVer {
			maxPurgedVer = pl.ver
		}
	}
	if err := listRows.Err(); err != nil {
		_ = listRows.Close()
		return res, err
	}
	_ = listRows.Close()

	for _, pl := range toPurge {
		var maxRemItemVer int64
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM shopping_items WHERE list_id = ?`, pl.id).Scan(&maxRemItemVer); err != nil {
			return res, fmt.Errorf("query remaining item version for list %s: %w", pl.id, err)
		}
		if maxRemItemVer > maxPurgedVer {
			maxPurgedVer = maxRemItemVer
		}
		remRes, err := tx.ExecContext(ctx, `DELETE FROM shopping_items WHERE list_id = ?`, pl.id)
		if err != nil {
			return res, fmt.Errorf("delete items of purged list %s: %w", pl.id, err)
		}
		if n, _ := remRes.RowsAffected(); n > 0 {
			res.DeletedItems += n
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM list_members WHERE list_id = ?`, pl.id); err != nil {
			return res, fmt.Errorf("delete members of purged list %s: %w", pl.id, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM shopping_lists WHERE id = ?`, pl.id); err != nil {
			return res, fmt.Errorf("delete list tombstone %s: %w", pl.id, err)
		}
		res.DeletedLists++
	}

	if maxPurgedVer > 0 {
		if _, err := tx.ExecContext(ctx, `
			UPDATE sync_state
			SET min_available_version = CASE
				WHEN min_available_version < ? THEN ?
				ELSE min_available_version
			END
			WHERE id = 1
		`, maxPurgedVer, maxPurgedVer); err != nil {
			return res, fmt.Errorf("advance min_available_version: %w", err)
		}
	}
	if err := tx.QueryRowContext(ctx, `SELECT min_available_version FROM sync_state WHERE id = 1`).Scan(&res.MinAvailableVer); err != nil {
		return res, fmt.Errorf("read min_available_version: %w", err)
	}

	idemRes, err := tx.ExecContext(ctx, `DELETE FROM idempotency_records WHERE created_at <= ?`, idempotencyCutoff)
	if err != nil {
		return res, fmt.Errorf("delete old idempotency_records: %w", err)
	}
	res.DeletedIdempotency, _ = idemRes.RowsAffected()

	invRes, err := tx.ExecContext(ctx, `
		DELETE FROM invites
		WHERE expires_at <= ? OR (redeemed_at IS NOT NULL AND redeemed_at <= ?)
	`, tombstoneCutoff, tombstoneCutoff)
	if err != nil {
		return res, fmt.Errorf("delete old invites: %w", err)
	}
	res.DeletedInvites, _ = invRes.RowsAffected()

	wsRes, err := tx.ExecContext(ctx, `DELETE FROM ws_tickets WHERE expires_at <= ? OR used_at IS NOT NULL`, nowStr)
	if err != nil {
		return res, fmt.Errorf("delete expired ws_tickets: %w", err)
	}
	res.DeletedWSTickets, _ = wsRes.RowsAffected()

	if err := tx.Commit(); err != nil {
		return res, fmt.Errorf("commit db prune: %w", err)
	}

	_, _ = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	var freePages int64
	if err := s.db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&freePages); err == nil && freePages > 0 {
		if _, err := s.db.ExecContext(ctx, `VACUUM`); err != nil {
			return res, fmt.Errorf("vacuum db: %w", err)
		}
		res.Vacuumed = true
		_, _ = s.db.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
	}

	return res, nil
}

func (s *Store) processSingleMutation(
	ctx context.Context,
	tx *sql.Tx,
	userID, deviceID string,
	nowUTC time.Time,
	m MutationInput,
	currentVersion *int64,
) (res MutationResult, changedListID string, applied bool, err error) {
	reject := func(code, msg string) MutationResult {
		return MutationResult{
			MutationID: m.MutationID,
			EntityID:   m.EntityID,
			Status:     "rejected",
			Error:      &MutationError{Code: code, Message: msg},
		}
	}

	if !IsValidUUID(m.MutationID) || !IsValidUUID(m.EntityID) {
		return reject("VALIDATION_ERROR", "mutation_id and entity_id must be valid canonical UUIDs"), "", false, nil
	}

	updatedAt, err := ParseTime(m.UpdatedAt)
	if err != nil {
		return reject("INVALID_TIMESTAMP", "updated_at must be valid RFC 3339 timestamp"), "", false, nil
	}
	if updatedAt.After(nowUTC.Add(MaxClockSkewReject)) {
		return reject("INVALID_TIMESTAMP", "updated_at is too far in the future"), "", false, nil
	}
	if updatedAt.After(nowUTC.Add(MaxClockSkewClamp)) {
		updatedAt = nowUTC
	}

	switch m.Type {
	case "list_upsert":
		var p ListUpsertPayload
		if err := unmarshalStrictJSON(m.Payload, &p); err != nil {
			return reject("VALIDATION_ERROR", "invalid payload for list_upsert"), "", false, nil
		}
		name := strings.TrimSpace(p.Name)
		if len([]rune(name)) < 1 || len([]rune(name)) > 80 {
			return reject("VALIDATION_ERROR", "list name must be 1..80 characters"), "", false, nil
		}
		if m.EntityID == DefaultShoppingListID && p.IsPrivate != nil && *p.IsPrivate {
			return reject("FORBIDDEN", "default list cannot be private"), "", false, nil
		}

		existing, found, err := getListTx(ctx, tx, m.EntityID)
		if err != nil {
			return MutationResult{}, "", false, err
		}
		isPrivate := false
		isPinned := false
		if found {
			ok, err := isListMemberTx(ctx, tx, m.EntityID, userID)
			if err != nil {
				return MutationResult{}, "", false, err
			}
			if !ok {
				return reject("FORBIDDEN", "access denied for target list"), "", false, nil
			}
			if p.IsPrivate != nil && *p.IsPrivate != existing.IsPrivate {
				return reject("VALIDATION_ERROR", "list privacy cannot be changed after creation"), "", false, nil
			}
			isPrivate = existing.IsPrivate
			isPinned = existing.IsPinned
			if p.IsPinned != nil {
				isPinned = *p.IsPinned
			}
			if !lwwWins(updatedAt, deviceID, existing.UpdatedAt, existing.UpdatedByDeviceID) {
				return MutationResult{
					MutationID: m.MutationID,
					EntityID:   m.EntityID,
					Status:     "conflict_lost",
					Version:    existing.Version,
					Record:     existing,
				}, "", false, nil
			}
		} else {
			if p.IsPrivate != nil && m.EntityID != DefaultShoppingListID {
				isPrivate = *p.IsPrivate
			}
			if p.IsPinned != nil {
				isPinned = *p.IsPinned
			}
			cnt, err := countActiveListsForUserTx(ctx, tx, userID)
			if err != nil {
				return MutationResult{}, "", false, err
			}
			if cnt >= MaxListsPerUser {
				return reject("LIMIT_EXCEEDED", "maximum number of lists per account reached"), "", false, nil
			}
		}

		*currentVersion++
		rec := ShoppingList{
			ID:                m.EntityID,
			Name:              name,
			SortOrder:         p.SortOrder,
			IsPrivate:         isPrivate,
			IsPinned:          isPinned,
			Deleted:           false,
			UpdatedAt:         updatedAt,
			UpdatedByUserID:   userID,
			UpdatedByDeviceID: deviceID,
			Version:           *currentVersion,
		}
		if err := upsertListTx(ctx, tx, rec); err != nil {
			return MutationResult{}, "", false, err
		}
		if !found {
			if err := s.grantInitialListMembersTx(ctx, tx, rec.ID, userID, rec.IsPrivate, nowUTC); err != nil {
				return MutationResult{}, "", false, err
			}
		}
		return MutationResult{
			MutationID: m.MutationID,
			EntityID:   m.EntityID,
			Status:     "applied",
			Version:    rec.Version,
			Record:     rec,
		}, rec.ID, true, nil

	case "list_delete":
		if m.EntityID == DefaultShoppingListID {
			return reject("FORBIDDEN", "default list cannot be deleted"), "", false, nil
		}
		existing, found, err := getListTx(ctx, tx, m.EntityID)
		if err != nil {
			return MutationResult{}, "", false, err
		}
		if found {
			ok, err := isListMemberTx(ctx, tx, m.EntityID, userID)
			if err != nil {
				return MutationResult{}, "", false, err
			}
			if !ok {
				return reject("FORBIDDEN", "access denied for target list"), "", false, nil
			}
			if !lwwWins(updatedAt, deviceID, existing.UpdatedAt, existing.UpdatedByDeviceID) {
				return MutationResult{
					MutationID: m.MutationID,
					EntityID:   m.EntityID,
					Status:     "conflict_lost",
					Version:    existing.Version,
					Record:     existing,
				}, "", false, nil
			}
		}

		name := ""
		sortOrder := 0
		isPrivate := false
		isPinned := false
		if found {
			name = existing.Name
			sortOrder = existing.SortOrder
			isPrivate = existing.IsPrivate
			isPinned = existing.IsPinned
		}
		*currentVersion++
		rec := ShoppingList{
			ID:                m.EntityID,
			Name:              name,
			SortOrder:         sortOrder,
			IsPrivate:         isPrivate,
			IsPinned:          isPinned,
			Deleted:           true,
			UpdatedAt:         updatedAt,
			UpdatedByUserID:   userID,
			UpdatedByDeviceID: deviceID,
			Version:           *currentVersion,
		}
		if err := upsertListTx(ctx, tx, rec); err != nil {
			return MutationResult{}, "", false, err
		}
		if !found {
			if err := s.grantInitialListMembersTx(ctx, tx, rec.ID, userID, rec.IsPrivate, nowUTC); err != nil {
				return MutationResult{}, "", false, err
			}
		}
		return MutationResult{
			MutationID: m.MutationID,
			EntityID:   m.EntityID,
			Status:     "applied",
			Version:    rec.Version,
			Record:     rec,
		}, rec.ID, true, nil

	case "item_upsert":
		var p ItemUpsertPayload
		if err := unmarshalStrictJSON(m.Payload, &p); err != nil {
			return reject("VALIDATION_ERROR", "invalid payload for item_upsert"), "", false, nil
		}
		if !IsValidUUID(p.ListID) {
			return reject("VALIDATION_ERROR", "payload.list_id must be a valid UUID"), "", false, nil
		}
		name := strings.TrimSpace(p.Name)
		if len([]rune(name)) < 1 || len([]rune(name)) > 160 {
			return reject("VALIDATION_ERROR", "item name must be 1..160 characters"), "", false, nil
		}
		var qty *string
		if p.Quantity != nil {
			trimmed := strings.TrimSpace(*p.Quantity)
			if len([]rune(trimmed)) > MaxQuantityRunes {
				return reject("VALIDATION_ERROR", "quantity exceeds maximum length"), "", false, nil
			}
			if trimmed != "" {
				qty = &trimmed
			}
		}

		parentList, listFound, err := getListTx(ctx, tx, p.ListID)
		if err != nil {
			return MutationResult{}, "", false, err
		}
		if !listFound {
			return reject("LIST_NOT_FOUND", "target list does not exist"), "", false, nil
		}
		ok, err := isListMemberTx(ctx, tx, p.ListID, userID)
		if err != nil {
			return MutationResult{}, "", false, err
		}
		if !ok {
			return reject("FORBIDDEN", "access denied for target list"), "", false, nil
		}
		if parentList.Deleted {
			return reject("LIST_DELETED", "target list has been deleted"), "", false, nil
		}

		existing, found, err := getItemTx(ctx, tx, m.EntityID)
		if err != nil {
			return MutationResult{}, "", false, err
		}
		if found {
			if existing.ListID != p.ListID {
				return reject("FORBIDDEN", "cannot move item across lists"), "", false, nil
			}
			if !lwwWins(updatedAt, deviceID, existing.UpdatedAt, existing.UpdatedByDeviceID) {
				return MutationResult{
					MutationID: m.MutationID,
					EntityID:   m.EntityID,
					Status:     "conflict_lost",
					Version:    existing.Version,
					Record:     existing,
				}, "", false, nil
			}
		}
		if !found || existing.Deleted {
			cnt, err := countActiveItemsInListTx(ctx, tx, p.ListID)
			if err != nil {
				return MutationResult{}, "", false, err
			}
			if cnt >= MaxItemsPerList {
				return reject("LIMIT_EXCEEDED", "maximum items per list reached"), "", false, nil
			}
		}

		*currentVersion++
		rec := ShoppingItem{
			ID:                m.EntityID,
			ListID:            p.ListID,
			Name:              name,
			Quantity:          qty,
			Checked:           p.Checked,
			Deleted:           false,
			UpdatedAt:         updatedAt,
			UpdatedByUserID:   userID,
			UpdatedByDeviceID: deviceID,
			Version:           *currentVersion,
		}
		if err := upsertItemTx(ctx, tx, rec); err != nil {
			return MutationResult{}, "", false, err
		}
		return MutationResult{
			MutationID: m.MutationID,
			EntityID:   m.EntityID,
			Status:     "applied",
			Version:    rec.Version,
			Record:     rec,
		}, rec.ListID, true, nil

	case "item_delete":
		var p ItemDeletePayload
		if len(m.Payload) > 0 {
			if err := unmarshalStrictJSON(m.Payload, &p); err != nil {
				return reject("VALIDATION_ERROR", "invalid payload for item_delete"), "", false, nil
			}
		}
		existing, found, err := getItemTx(ctx, tx, m.EntityID)
		if err != nil {
			return MutationResult{}, "", false, err
		}

		listID := p.ListID
		if listID == "" && found {
			listID = existing.ListID
		}
		if !IsValidUUID(listID) {
			return reject("VALIDATION_ERROR", "payload.list_id must be a valid UUID"), "", false, nil
		}

		parentList, listFound, err := getListTx(ctx, tx, listID)
		if err != nil {
			return MutationResult{}, "", false, err
		}
		if !listFound {
			return reject("LIST_NOT_FOUND", "target list does not exist"), "", false, nil
		}
		ok, err := isListMemberTx(ctx, tx, listID, userID)
		if err != nil {
			return MutationResult{}, "", false, err
		}
		if !ok {
			return reject("FORBIDDEN", "access denied for target list"), "", false, nil
		}
		if parentList.Deleted {
			return reject("LIST_DELETED", "target list has been deleted"), "", false, nil
		}

		if found {
			if existing.ListID != listID {
				return reject("FORBIDDEN", "item belongs to a different list"), "", false, nil
			}
			if !lwwWins(updatedAt, deviceID, existing.UpdatedAt, existing.UpdatedByDeviceID) {
				return MutationResult{
					MutationID: m.MutationID,
					EntityID:   m.EntityID,
					Status:     "conflict_lost",
					Version:    existing.Version,
					Record:     existing,
				}, "", false, nil
			}
		}

		name := ""
		var qty *string
		checked := false
		if found {
			name = existing.Name
			qty = existing.Quantity
			checked = existing.Checked
		}

		*currentVersion++
		rec := ShoppingItem{
			ID:                m.EntityID,
			ListID:            listID,
			Name:              name,
			Quantity:          qty,
			Checked:           checked,
			Deleted:           true,
			UpdatedAt:         updatedAt,
			UpdatedByUserID:   userID,
			UpdatedByDeviceID: deviceID,
			Version:           *currentVersion,
		}
		if err := upsertItemTx(ctx, tx, rec); err != nil {
			return MutationResult{}, "", false, err
		}
		return MutationResult{
			MutationID: m.MutationID,
			EntityID:   m.EntityID,
			Status:     "applied",
			Version:    rec.Version,
			Record:     rec,
		}, rec.ListID, true, nil

	default:
		return reject("VALIDATION_ERROR", "unsupported mutation type"), "", false, nil
	}
}

func unmarshalStrictJSON(raw []byte, dst any) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("unexpected trailing tokens")
	}
	return nil
}

func (s *Store) grantInitialListMembersTx(ctx context.Context, tx *sql.Tx, listID, ownerUserID string, isPrivate bool, now time.Time) error {
	nowStr := FormatTime(now)
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO list_members (list_id, user_id, role, added_at)
		VALUES (?, ?, 'owner', ?)
	`, listID, ownerUserID, nowStr); err != nil {
		return err
	}
	if s.sharedHousehold && !isPrivate {
		if _, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO list_members (list_id, user_id, role, added_at)
			SELECT ?, id, 'member', ? FROM users WHERE disabled = 0 AND id != ?
		`, listID, nowStr, ownerUserID); err != nil {
			return err
		}
	}
	return nil
}

func isListMemberTx(ctx context.Context, tx *sql.Tx, listID, userID string) (bool, error) {
	var one int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM list_members WHERE list_id = ? AND user_id = ?`, listID, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func countActiveListsForUserTx(ctx context.Context, tx *sql.Tx, userID string) (int, error) {
	var count int
	err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM shopping_lists sl
		JOIN list_members lm ON lm.list_id = sl.id
		WHERE lm.user_id = ? AND sl.deleted = 0
	`, userID).Scan(&count)
	return count, err
}

func countActiveItemsInListTx(ctx context.Context, tx *sql.Tx, listID string) (int, error) {
	var count int
	err := tx.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM shopping_items WHERE list_id = ? AND deleted = 0
	`, listID).Scan(&count)
	return count, err
}

func lwwWins(inTime time.Time, inDeviceID string, curTime time.Time, curDeviceID string) bool {
	if inTime.After(curTime) {
		return true
	}
	if inTime.Before(curTime) {
		return false
	}
	return inDeviceID >= curDeviceID
}

func getListTx(ctx context.Context, tx *sql.Tx, id string) (ShoppingList, bool, error) {
	var l ShoppingList
	var privInt, pinInt, delInt int
	var updStr string
	err := tx.QueryRowContext(ctx, `
		SELECT id, name, sort_order, is_private, is_pinned, deleted, updated_at, updated_by_user_id, updated_by_device_id, version
		FROM shopping_lists
		WHERE id = ?
	`, id).Scan(&l.ID, &l.Name, &l.SortOrder, &privInt, &pinInt, &delInt, &updStr, &l.UpdatedByUserID, &l.UpdatedByDeviceID, &l.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return ShoppingList{}, false, nil
	}
	if err != nil {
		return ShoppingList{}, false, fmt.Errorf("get list %s: %w", id, err)
	}
	l.IsPrivate = privInt != 0
	l.IsPinned = pinInt != 0
	l.Deleted = delInt != 0
	t, err := ParseTime(updStr)
	if err != nil {
		return ShoppingList{}, false, err
	}
	l.UpdatedAt = t
	return l, true, nil
}

func upsertListTx(ctx context.Context, tx *sql.Tx, l ShoppingList) error {
	privInt, pinInt, delInt := 0, 0, 0
	if l.IsPrivate {
		privInt = 1
	}
	if l.IsPinned {
		pinInt = 1
	}
	if l.Deleted {
		delInt = 1
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO shopping_lists (id, name, sort_order, is_private, is_pinned, deleted, updated_at, updated_by_user_id, updated_by_device_id, version)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			name = excluded.name,
			sort_order = excluded.sort_order,
			is_private = excluded.is_private,
			is_pinned = excluded.is_pinned,
			deleted = excluded.deleted,
			updated_at = excluded.updated_at,
			updated_by_user_id = excluded.updated_by_user_id,
			updated_by_device_id = excluded.updated_by_device_id,
			version = excluded.version
	`, l.ID, l.Name, l.SortOrder, privInt, pinInt, delInt, FormatTime(l.UpdatedAt), l.UpdatedByUserID, l.UpdatedByDeviceID, l.Version)
	return err
}

func getItemTx(ctx context.Context, tx *sql.Tx, id string) (ShoppingItem, bool, error) {
	var it ShoppingItem
	var qty sql.NullString
	var chkInt, delInt int
	var updStr string
	err := tx.QueryRowContext(ctx, `
		SELECT id, list_id, name, quantity, checked, deleted, updated_at, updated_by_user_id, updated_by_device_id, version
		FROM shopping_items
		WHERE id = ?
	`, id).Scan(&it.ID, &it.ListID, &it.Name, &qty, &chkInt, &delInt, &updStr, &it.UpdatedByUserID, &it.UpdatedByDeviceID, &it.Version)
	if errors.Is(err, sql.ErrNoRows) {
		return ShoppingItem{}, false, nil
	}
	if err != nil {
		return ShoppingItem{}, false, fmt.Errorf("get item %s: %w", id, err)
	}
	if qty.Valid {
		v := qty.String
		it.Quantity = &v
	}
	it.Checked = chkInt != 0
	it.Deleted = delInt != 0
	t, err := ParseTime(updStr)
	if err != nil {
		return ShoppingItem{}, false, err
	}
	it.UpdatedAt = t
	return it, true, nil
}

func upsertItemTx(ctx context.Context, tx *sql.Tx, it ShoppingItem) error {
	var qty sql.NullString
	if it.Quantity != nil {
		qty = sql.NullString{String: *it.Quantity, Valid: true}
	}
	chkInt, delInt := 0, 0
	if it.Checked {
		chkInt = 1
	}
	if it.Deleted {
		delInt = 1
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO shopping_items (id, list_id, name, quantity, checked, deleted, updated_at, updated_by_user_id, updated_by_device_id, version)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			list_id = excluded.list_id,
			name = excluded.name,
			quantity = excluded.quantity,
			checked = excluded.checked,
			deleted = excluded.deleted,
			updated_at = excluded.updated_at,
			updated_by_user_id = excluded.updated_by_user_id,
			updated_by_device_id = excluded.updated_by_device_id,
			version = excluded.version
	`, it.ID, it.ListID, it.Name, qty, chkInt, delInt, FormatTime(it.UpdatedAt), it.UpdatedByUserID, it.UpdatedByDeviceID, it.Version)
	return err
}
