package store

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

const SystemCreatorID = "00000000-0000-0000-0000-000000000000"

type CreateInviteInput struct {
	InviteType   string
	TargetUserID *string
	Role         string
	CreatedBy    string
	TTL          time.Duration
}

type RedeemInviteInput struct {
	InviteToken string
	DisplayName string
	DeviceName  string
	Platform    string
	FCMToken    *string
}

type RedeemResult struct {
	User        User
	Device      Device
	DeviceToken string
}

type DeviceInfo struct {
	Device
	UserDisplayName string
	UserRole        string
}

type PruneResult struct {
	DeletedDevices int
	DeletedUsers   int
}

// CreateInvite creates a new single-use invite (192-bit CSPRNG token) and returns the stored Invite plus raw token.
func (s *Store) CreateInvite(ctx context.Context, in CreateInviteInput, now time.Time) (Invite, string, error) {
	id, err := NewUUID()
	if err != nil {
		return Invite{}, "", err
	}
	rawToken, tokenHash, preview, err := GenerateToken("inv_live_", 24)
	if err != nil {
		return Invite{}, "", err
	}
	expiresAt := now.UTC().Truncate(time.Millisecond).Add(in.TTL)

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO invites (id, invite_type, target_user_id, role, token_hash, token_preview, created_by, expires_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, id, in.InviteType, in.TargetUserID, in.Role, tokenHash, preview, in.CreatedBy, FormatTime(expiresAt))
	if err != nil {
		return Invite{}, "", fmt.Errorf("insert invite: %w", err)
	}

	return Invite{
		ID:           id,
		InviteType:   in.InviteType,
		TargetUserID: in.TargetUserID,
		Role:         in.Role,
		TokenPreview: preview,
		CreatedBy:    in.CreatedBy,
		ExpiresAt:    expiresAt,
	}, rawToken, nil
}

// ListActiveInvites lists unredeemed and unexpired invites belonging to requester (or all if includeAll for CLI).
func (s *Store) ListActiveInvites(ctx context.Context, requesterUserID string, includeAll bool, now time.Time) ([]Invite, error) {
	query := `
		SELECT id, invite_type, target_user_id, role, token_preview, created_by, expires_at
		FROM invites
		WHERE redeemed_at IS NULL AND expires_at > ?
	`
	args := []any{FormatTime(now)}
	if !includeAll {
		query += ` AND created_by = ?`
		args = append(args, requesterUserID)
	}
	query += ` ORDER BY expires_at ASC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query invites: %w", err)
	}
	defer rows.Close()

	invites := make([]Invite, 0)
	for rows.Next() {
		var inv Invite
		var targetUserID sql.NullString
		var expiresAtStr string
		if err := rows.Scan(&inv.ID, &inv.InviteType, &targetUserID, &inv.Role, &inv.TokenPreview, &inv.CreatedBy, &expiresAtStr); err != nil {
			return nil, fmt.Errorf("scan invite: %w", err)
		}
		if targetUserID.Valid {
			v := targetUserID.String
			inv.TargetUserID = &v
		}
		t, err := ParseTime(expiresAtStr)
		if err != nil {
			return nil, fmt.Errorf("parse invite expires_at: %w", err)
		}
		inv.ExpiresAt = t
		invites = append(invites, inv)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate invites: %w", err)
	}
	return invites, nil
}

// DeleteInvite revokes/deletes an invite owned by requester (or any if bypassOwnership for CLI).
func (s *Store) DeleteInvite(ctx context.Context, inviteID string, requesterUserID string, bypassOwnership bool) error {
	var createdBy string
	err := s.db.QueryRowContext(ctx, `SELECT created_by FROM invites WHERE id = ? AND redeemed_at IS NULL`, inviteID).Scan(&createdBy)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lookup invite: %w", err)
	}
	if !bypassOwnership && createdBy != requesterUserID {
		return ErrForbidden
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM invites WHERE id = ?`, inviteID)
	if err != nil {
		return fmt.Errorf("delete invite: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// RedeemInvite atomically redeems a single-use invite token and issues a 256-bit device token.
// All invalid/expired/redeemed/disabled invite failures map uniformly to ErrInvalidInviteToken to prevent enumeration.
func (s *Store) RedeemInvite(ctx context.Context, in RedeemInviteInput, now time.Time) (*RedeemResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	tokenHash := HashToken(in.InviteToken)
	var invID, storedHash, inviteType, role, expiresAtStr string
	var targetUserID, redeemedAt sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT id, token_hash, invite_type, target_user_id, role, expires_at, redeemed_at
		FROM invites
		WHERE token_hash = ?
	`, tokenHash).Scan(&invID, &storedHash, &inviteType, &targetUserID, &role, &expiresAtStr, &redeemedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidInviteToken
	}
	if err != nil {
		return nil, fmt.Errorf("query invite: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(tokenHash)) != 1 {
		return nil, ErrInvalidInviteToken
	}
	if redeemedAt.Valid {
		return nil, ErrInvalidInviteToken
	}
	expiresAt, err := ParseTime(expiresAtStr)
	if err != nil {
		return nil, fmt.Errorf("parse expires_at: %w", err)
	}
	if !expiresAt.After(now.UTC()) {
		return nil, ErrInvalidInviteToken
	}

	var user User
	nowUTC := now.UTC().Truncate(time.Millisecond)
	nowStr := FormatTime(nowUTC)

	switch inviteType {
	case "new_user":
		displayName := strings.TrimSpace(in.DisplayName)
		if n := len([]rune(displayName)); n < 1 || n > 40 {
			return nil, fmt.Errorf("%w: display_name must be 1..40 characters", ErrValidation)
		}
		userID, err := NewUUID()
		if err != nil {
			return nil, err
		}
		user = User{
			ID:          userID,
			DisplayName: displayName,
			Role:        role,
			CreatedAt:   nowUTC,
			Disabled:    false,
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO users (id, display_name, role, created_at, disabled)
			VALUES (?, ?, ?, ?, 0)
		`, user.ID, user.DisplayName, user.Role, nowStr); err != nil {
			return nil, fmt.Errorf("insert user: %w", err)
		}
		if s.sharedHousehold {
			if _, err := tx.ExecContext(ctx, `
				INSERT OR IGNORE INTO list_members (list_id, user_id, role, added_at)
				SELECT id, ?, 'member', ? FROM shopping_lists WHERE is_private = 0
			`, user.ID, nowStr); err != nil {
				return nil, fmt.Errorf("share existing lists with new user: %w", err)
			}
		}
	case "link_device":
		if !targetUserID.Valid || targetUserID.String == "" {
			return nil, ErrInvalidInviteToken
		}
		var createdAtStr string
		var disabledInt int
		err := tx.QueryRowContext(ctx, `
			SELECT id, display_name, role, created_at, disabled
			FROM users
			WHERE id = ?
		`, targetUserID.String).Scan(&user.ID, &user.DisplayName, &user.Role, &createdAtStr, &disabledInt)
		if errors.Is(err, sql.ErrNoRows) || disabledInt != 0 {
			return nil, ErrInvalidInviteToken
		}
		if err != nil {
			return nil, fmt.Errorf("query target user: %w", err)
		}
		createdAt, err := ParseTime(createdAtStr)
		if err != nil {
			return nil, fmt.Errorf("parse user created_at: %w", err)
		}
		user.CreatedAt = createdAt
	default:
		return nil, ErrInvalidInviteToken
	}

	deviceID, err := NewUUID()
	if err != nil {
		return nil, err
	}
	// 256-bit device token
	rawDevToken, devTokenHash, _, err := GenerateToken("dev_live_", 32)
	if err != nil {
		return nil, err
	}

	var fcmArg sql.NullString
	if in.FCMToken != nil && *in.FCMToken != "" {
		fcmArg = sql.NullString{String: *in.FCMToken, Valid: true}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO devices (id, user_id, name, platform, token_hash, fcm_token, last_seen_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
	`, deviceID, user.ID, in.DeviceName, in.Platform, devTokenHash, fcmArg, nowStr); err != nil {
		return nil, fmt.Errorf("insert device: %w", err)
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE invites SET redeemed_at = ? WHERE id = ? AND redeemed_at IS NULL
	`, nowStr, invID)
	if err != nil {
		return nil, fmt.Errorf("mark invite redeemed: %w", err)
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		return nil, ErrInvalidInviteToken
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit redeem: %w", err)
	}

	lastSeen := nowUTC
	var fcmOut *string
	if fcmArg.Valid {
		v := fcmArg.String
		fcmOut = &v
	}

	return &RedeemResult{
		User: user,
		Device: Device{
			ID:         deviceID,
			UserID:     user.ID,
			Name:       in.DeviceName,
			Platform:   in.Platform,
			TokenHash:  devTokenHash,
			FCMToken:   fcmOut,
			LastSeenAt: &lastSeen,
		},
		DeviceToken: rawDevToken,
	}, nil
}

// AuthenticateDevice resolves a raw Bearer token to its Device and User with constant-time hash verification.
func (s *Store) AuthenticateDevice(ctx context.Context, rawToken string) (*User, *Device, error) {
	tokenHash := HashToken(rawToken)
	var u User
	var d Device
	var createdAtStr string
	var disabledInt int
	var fcmToken, lastSeenStr, revokedStr sql.NullString

	err := s.db.QueryRowContext(ctx, `
		SELECT d.id, d.user_id, d.name, d.platform, d.token_hash, d.fcm_token, d.last_seen_at, d.revoked_at,
		       u.id, u.display_name, u.role, u.created_at, u.disabled
		FROM devices d
		JOIN users u ON u.id = d.user_id
		WHERE d.token_hash = ?
	`, tokenHash).Scan(
		&d.ID, &d.UserID, &d.Name, &d.Platform, &d.TokenHash, &fcmToken, &lastSeenStr, &revokedStr,
		&u.ID, &u.DisplayName, &u.Role, &createdAtStr, &disabledInt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrUnauthorized
	}
	if err != nil {
		return nil, nil, fmt.Errorf("auth query: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(d.TokenHash), []byte(tokenHash)) != 1 {
		return nil, nil, ErrUnauthorized
	}
	if revokedStr.Valid && revokedStr.String != "" {
		return nil, nil, ErrTokenRevoked
	}
	u.Disabled = disabledInt != 0
	if u.Disabled {
		return nil, nil, ErrUserDisabled
	}

	if fcmToken.Valid {
		v := fcmToken.String
		d.FCMToken = &v
	}
	if lastSeenStr.Valid {
		t, err := ParseTime(lastSeenStr.String)
		if err == nil {
			d.LastSeenAt = &t
		}
	}
	if createdAt, err := ParseTime(createdAtStr); err == nil {
		u.CreatedAt = createdAt
	}
	return &u, &d, nil
}

// CreateWSTicket creates a short-lived single-use WebSocket ticket (256-bit) bound to a device.
func (s *Store) CreateWSTicket(ctx context.Context, userID, deviceID string, ttl time.Duration, now time.Time) (string, time.Time, error) {
	rawTicket, tokenHash, _, err := GenerateToken("wst_", 32)
	if err != nil {
		return "", time.Time{}, err
	}
	expiresAt := now.UTC().Truncate(time.Millisecond).Add(ttl)

	// Best-effort purge of old expired tickets.
	_, _ = s.db.ExecContext(ctx, `DELETE FROM ws_tickets WHERE expires_at <= ?`, FormatTime(now.UTC()))

	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO ws_tickets (token_hash, user_id, device_id, expires_at)
		VALUES (?, ?, ?, ?)
	`, tokenHash, userID, deviceID, FormatTime(expiresAt)); err != nil {
		return "", time.Time{}, fmt.Errorf("insert ws ticket: %w", err)
	}
	return rawTicket, expiresAt, nil
}

// RedeemWSTicket atomically consumes a single-use WebSocket ticket and returns its active User and Device.
func (s *Store) RedeemWSTicket(ctx context.Context, rawTicket string, now time.Time) (*User, *Device, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	tokenHash := HashToken(rawTicket)
	var storedHash, expiresAtStr string
	var usedAt sql.NullString
	var u User
	var d Device
	var createdAtStr string
	var disabledInt int
	var fcmToken, lastSeenStr, revokedStr sql.NullString

	err = tx.QueryRowContext(ctx, `
		SELECT t.token_hash, t.expires_at, t.used_at,
		       d.id, d.user_id, d.name, d.platform, d.token_hash, d.fcm_token, d.last_seen_at, d.revoked_at,
		       u.id, u.display_name, u.role, u.created_at, u.disabled
		FROM ws_tickets t
		JOIN devices d ON d.id = t.device_id
		JOIN users u ON u.id = t.user_id
		WHERE t.token_hash = ?
	`, tokenHash).Scan(
		&storedHash, &expiresAtStr, &usedAt,
		&d.ID, &d.UserID, &d.Name, &d.Platform, &d.TokenHash, &fcmToken, &lastSeenStr, &revokedStr,
		&u.ID, &u.DisplayName, &u.Role, &createdAtStr, &disabledInt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrInvalidWSTicket
	}
	if err != nil {
		return nil, nil, fmt.Errorf("query ws ticket: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(storedHash), []byte(tokenHash)) != 1 {
		return nil, nil, ErrInvalidWSTicket
	}
	if usedAt.Valid {
		return nil, nil, ErrInvalidWSTicket
	}
	expiresAt, err := ParseTime(expiresAtStr)
	if err != nil || !expiresAt.After(now.UTC()) {
		return nil, nil, ErrInvalidWSTicket
	}
	if revokedStr.Valid && revokedStr.String != "" {
		return nil, nil, ErrTokenRevoked
	}
	if disabledInt != 0 {
		return nil, nil, ErrUserDisabled
	}

	res, err := tx.ExecContext(ctx, `
		UPDATE ws_tickets SET used_at = ? WHERE token_hash = ? AND used_at IS NULL
	`, FormatTime(now), tokenHash)
	if err != nil {
		return nil, nil, fmt.Errorf("mark ws ticket used: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, nil, ErrInvalidWSTicket
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit ws ticket: %w", err)
	}

	if fcmToken.Valid {
		v := fcmToken.String
		d.FCMToken = &v
	}
	if lastSeenStr.Valid {
		if t, err := ParseTime(lastSeenStr.String); err == nil {
			d.LastSeenAt = &t
		}
	}
	if createdAt, err := ParseTime(createdAtStr); err == nil {
		u.CreatedAt = createdAt
	}
	return &u, &d, nil
}

// TouchDeviceLastSeen updates last_seen_at for a device.
func (s *Store) TouchDeviceLastSeen(ctx context.Context, deviceID string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET last_seen_at = ? WHERE id = ?`, FormatTime(now), deviceID)
	return err
}

// ListMembersForUser returns all active household members in shared mode,
// or only self + users sharing at least one list in isolated mode.
func (s *Store) ListMembersForUser(ctx context.Context, userID string, includeRole bool) ([]MemberSummary, error) {
	var rows *sql.Rows
	var err error
	if s.sharedHousehold {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, display_name, role
			FROM users
			WHERE disabled = 0
			ORDER BY created_at ASC
		`)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT DISTINCT u.id, u.display_name, u.role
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
		return nil, fmt.Errorf("list members: %w", err)
	}
	defer rows.Close()

	members := make([]MemberSummary, 0)
	for rows.Next() {
		var m MemberSummary
		var role string
		if err := rows.Scan(&m.ID, &m.DisplayName, &role); err != nil {
			return nil, fmt.Errorf("scan member: %w", err)
		}
		if includeRole {
			m.Role = role
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

// ListDevices returns active (non-revoked) devices belonging to the given user.
func (s *Store) ListDevices(ctx context.Context, userID string) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, user_id, name, platform, fcm_token, last_seen_at
		FROM devices
		WHERE revoked_at IS NULL AND user_id = ?
		ORDER BY last_seen_at DESC
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("list devices: %w", err)
	}
	defer rows.Close()

	devices := make([]Device, 0)
	for rows.Next() {
		var d Device
		var fcmToken, lastSeenStr sql.NullString
		if err := rows.Scan(&d.ID, &d.UserID, &d.Name, &d.Platform, &fcmToken, &lastSeenStr); err != nil {
			return nil, fmt.Errorf("scan device: %w", err)
		}
		if fcmToken.Valid && fcmToken.String != "" {
			v := fcmToken.String
			d.FCMToken = &v
		}
		if lastSeenStr.Valid {
			if t, err := ParseTime(lastSeenStr.String); err == nil {
				d.LastSeenAt = &t
			}
		}
		devices = append(devices, d)
	}
	return devices, rows.Err()
}

// ListAllDevices returns all devices with owner metadata (for CLI administration).
func (s *Store) ListAllDevices(ctx context.Context) ([]DeviceInfo, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT d.id, d.user_id, d.name, d.platform, d.fcm_token, d.last_seen_at, d.revoked_at,
		       u.display_name, u.role
		FROM devices d
		JOIN users u ON u.id = d.user_id
		ORDER BY d.last_seen_at DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("list all devices: %w", err)
	}
	defer rows.Close()

	var out []DeviceInfo
	for rows.Next() {
		var di DeviceInfo
		var fcm, lastSeenStr, revokedStr sql.NullString
		if err := rows.Scan(&di.ID, &di.UserID, &di.Name, &di.Platform, &fcm, &lastSeenStr, &revokedStr, &di.UserDisplayName, &di.UserRole); err != nil {
			return nil, err
		}
		if fcm.Valid && fcm.String != "" {
			v := fcm.String
			di.FCMToken = &v
		}
		if lastSeenStr.Valid {
			if t, err := ParseTime(lastSeenStr.String); err == nil {
				di.LastSeenAt = &t
			}
		}
		if revokedStr.Valid {
			if t, err := ParseTime(revokedStr.String); err == nil {
				di.RevokedAt = &t
			}
		}
		out = append(out, di)
	}
	return out, rows.Err()
}

// ListAllUsers returns all users (for CLI administration).
func (s *Store) ListAllUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, display_name, role, created_at, disabled FROM users ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		var u User
		var createdAtStr string
		var disabledInt int
		if err := rows.Scan(&u.ID, &u.DisplayName, &u.Role, &createdAtStr, &disabledInt); err != nil {
			return nil, err
		}
		u.Disabled = disabledInt != 0
		if t, err := ParseTime(createdAtStr); err == nil {
			u.CreatedAt = t
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

// SetFCMToken registers or updates the FCM token for a device.
func (s *Store) SetFCMToken(ctx context.Context, deviceID, fcmToken string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE devices SET fcm_token = ? WHERE id = ? AND revoked_at IS NULL`, fcmToken, deviceID)
	if err != nil {
		return fmt.Errorf("set fcm token: %w", err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClearFCMToken removes the FCM token from a device.
func (s *Store) ClearFCMToken(ctx context.Context, deviceID string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET fcm_token = NULL WHERE id = ?`, deviceID)
	return err
}

// ClearFCMTokenByValue clears an invalid/unregistered FCM token across devices.
func (s *Store) ClearFCMTokenByValue(ctx context.Context, fcmToken string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET fcm_token = NULL WHERE fcm_token = ?`, fcmToken)
	return err
}

// ListDevicesWithFCM returns all active (non-revoked, non-disabled user) devices with a registered FCM token.
func (s *Store) ListDevicesWithFCM(ctx context.Context) ([]Device, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT d.id, d.user_id, d.name, d.platform, d.fcm_token
		FROM devices d
		JOIN users u ON u.id = d.user_id
		WHERE d.revoked_at IS NULL AND u.disabled = 0 AND d.fcm_token IS NOT NULL AND d.fcm_token != ''
	`)
	if err != nil {
		return nil, fmt.Errorf("list fcm devices: %w", err)
	}
	defer rows.Close()

	var devices []Device
	for rows.Next() {
		var d Device
		var fcm string
		if err := rows.Scan(&d.ID, &d.UserID, &d.Name, &d.Platform, &fcm); err != nil {
			return nil, fmt.Errorf("scan fcm device: %w", err)
		}
		d.FCMToken = &fcm
		devices = append(devices, d)
	}
	return devices, rows.Err()
}

// RevokeDevice sets revoked_at and clears fcm_token on the target device.
// Non-CLI callers can only revoke their own devices (anti-IDOR).
func (s *Store) RevokeDevice(ctx context.Context, requesterUserID string, bypassOwnership bool, targetDeviceID string, now time.Time) error {
	var ownerID string
	var revokedStr sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT user_id, revoked_at FROM devices WHERE id = ?`, targetDeviceID).Scan(&ownerID, &revokedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lookup device: %w", err)
	}
	if !bypassOwnership && ownerID != requesterUserID {
		return ErrForbidden
	}
	if revokedStr.Valid {
		return nil
	}
	_, err = s.db.ExecContext(ctx, `UPDATE devices SET revoked_at = ?, fcm_token = NULL WHERE id = ?`, FormatTime(now), targetDeviceID)
	return err
}

// DisableUser disables a user account and revokes all of their active devices.
func (s *Store) DisableUser(ctx context.Context, userID string, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx, `UPDATE users SET disabled = 1 WHERE id = ?`, userID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	nowStr := FormatTime(now)
	if _, err := tx.ExecContext(ctx, `
		UPDATE devices SET revoked_at = COALESCE(revoked_at, ?), fcm_token = NULL WHERE user_id = ?
	`, nowStr, userID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
}

// CountUsers returns total user count (used by CLI bootstrap).
func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&count)
	return count, err
}

// GetUser returns a user by ID.
func (s *Store) GetUser(ctx context.Context, userID string) (*User, error) {
	var u User
	var createdAtStr string
	var disabledInt int
	err := s.db.QueryRowContext(ctx, `SELECT id, display_name, role, created_at, disabled FROM users WHERE id = ?`, userID).
		Scan(&u.ID, &u.DisplayName, &u.Role, &createdAtStr, &disabledInt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	u.Disabled = disabledInt != 0
	t, err := ParseTime(createdAtStr)
	if err != nil {
		return nil, err
	}
	u.CreatedAt = t
	return &u, nil
}

// DeleteDevice permanently deletes a device and its idempotency/ticket records.
func (s *Store) DeleteDevice(ctx context.Context, deviceID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM idempotency_records WHERE device_id = ?`, deviceID); err != nil {
		return fmt.Errorf("delete device idempotency: %w", err)
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM devices WHERE id = ?`, deviceID)
	if err != nil {
		return fmt.Errorf("delete device: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

// DeleteUser permanently deletes a user, their devices, created invites, and any private lists
// that have no other members (shared lists remain intact for other members).
func (s *Store) DeleteUser(ctx context.Context, userID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if err := deleteUserTx(ctx, tx, userID); err != nil {
		return err
	}
	return tx.Commit()
}

func deleteUserTx(ctx context.Context, tx *sql.Tx, userID string) error {
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM users WHERE id = ?`, userID).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	} else if err != nil {
		return err
	}

	// Collect private lists owned solely by this user before cascading list_members (never delete default list).
	rows, err := tx.QueryContext(ctx, `
		SELECT list_id
		FROM list_members
		WHERE list_id IN (SELECT list_id FROM list_members WHERE user_id = ?)
		  AND list_id != ?
		GROUP BY list_id
		HAVING COUNT(*) = 1
	`, userID, DefaultShoppingListID)
	if err != nil {
		return fmt.Errorf("find private lists: %w", err)
	}
	var privateListIDs []string
	for rows.Next() {
		var lid string
		if err := rows.Scan(&lid); err != nil {
			_ = rows.Close()
			return err
		}
		privateListIDs = append(privateListIDs, lid)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	if _, err := tx.ExecContext(ctx, `
		DELETE FROM idempotency_records WHERE device_id IN (SELECT id FROM devices WHERE user_id = ?)
	`, userID); err != nil {
		return fmt.Errorf("delete user idempotency: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM invites WHERE created_by = ?`, userID); err != nil {
		return fmt.Errorf("delete user invites: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, userID); err != nil {
		return fmt.Errorf("delete user: %w", err)
	}

	for _, lid := range privateListIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM shopping_items WHERE list_id = ?`, lid); err != nil {
			return fmt.Errorf("delete private list items: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM shopping_lists WHERE id = ?`, lid); err != nil {
			return fmt.Errorf("delete private list: %w", err)
		}
	}
	return nil
}

// PruneInactive removes devices inactive longer than ttl and users with no remaining active devices
// whose accounts are older than ttl (default 60 days).
func (s *Store) PruneInactive(ctx context.Context, ttl time.Duration, now time.Time) (PruneResult, error) {
	var res PruneResult
	cutoff := FormatTime(now.UTC().Add(-ttl))

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }()

	// 1. Prune stale devices.
	devRows, err := tx.QueryContext(ctx, `
		SELECT d.id
		FROM devices d
		JOIN users u ON u.id = d.user_id
		WHERE COALESCE(d.last_seen_at, u.created_at) < ?
	`, cutoff)
	if err != nil {
		return res, fmt.Errorf("query stale devices: %w", err)
	}
	var staleDeviceIDs []string
	for devRows.Next() {
		var id string
		if err := devRows.Scan(&id); err != nil {
			_ = devRows.Close()
			return res, err
		}
		staleDeviceIDs = append(staleDeviceIDs, id)
	}
	if err := devRows.Err(); err != nil {
		_ = devRows.Close()
		return res, err
	}
	_ = devRows.Close()

	for _, devID := range staleDeviceIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM idempotency_records WHERE device_id = ?`, devID); err != nil {
			return res, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM devices WHERE id = ?`, devID); err != nil {
			return res, err
		}
		res.DeletedDevices++
	}

	// 2. Prune users who are older than cutoff and have no remaining devices.
	userRows, err := tx.QueryContext(ctx, `
		SELECT u.id
		FROM users u
		WHERE u.created_at < ?
		  AND NOT EXISTS (SELECT 1 FROM devices d WHERE d.user_id = u.id)
	`, cutoff)
	if err != nil {
		return res, fmt.Errorf("query stale users: %w", err)
	}
	var staleUserIDs []string
	for userRows.Next() {
		var id string
		if err := userRows.Scan(&id); err != nil {
			_ = userRows.Close()
			return res, err
		}
		staleUserIDs = append(staleUserIDs, id)
	}
	if err := userRows.Err(); err != nil {
		_ = userRows.Close()
		return res, err
	}
	_ = userRows.Close()

	for _, uid := range staleUserIDs {
		if err := deleteUserTx(ctx, tx, uid); err != nil {
			return res, err
		}
		res.DeletedUsers++
	}

	// 3. Clean expired WS tickets as well.
	_, _ = tx.ExecContext(ctx, `DELETE FROM ws_tickets WHERE expires_at <= ?`, FormatTime(now.UTC()))

	if err := tx.Commit(); err != nil {
		return res, err
	}
	return res, nil
}
