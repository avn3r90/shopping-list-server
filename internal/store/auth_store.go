package store

import (
	"context"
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

// CreateInvite creates a new single-use invite and returns the stored Invite plus raw token.
func (s *Store) CreateInvite(ctx context.Context, in CreateInviteInput, now time.Time) (Invite, string, error) {
	id, err := NewUUID()
	if err != nil {
		return Invite{}, "", err
	}
	rawToken, tokenHash, preview, err := GenerateToken("inv_live_")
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

// ListActiveInvites lists unredeemed and unexpired invites.
func (s *Store) ListActiveInvites(ctx context.Context, requesterUserID string, isAdmin bool, now time.Time) ([]Invite, error) {
	query := `
		SELECT id, invite_type, target_user_id, role, token_preview, created_by, expires_at
		FROM invites
		WHERE redeemed_at IS NULL AND expires_at > ?
	`
	args := []any{FormatTime(now)}
	if !isAdmin {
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

// DeleteInvite revokes/deletes an invite. Non-admins may only delete invites they created.
func (s *Store) DeleteInvite(ctx context.Context, inviteID string, requesterUserID string, isAdmin bool) error {
	var createdBy string
	err := s.db.QueryRowContext(ctx, `SELECT created_by FROM invites WHERE id = ? AND redeemed_at IS NULL`, inviteID).Scan(&createdBy)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lookup invite: %w", err)
	}
	if !isAdmin && createdBy != requesterUserID {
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

// RedeemInvite atomically redeems a single-use invite token, creates user (if new_user) and device, and returns a raw device token.
func (s *Store) RedeemInvite(ctx context.Context, in RedeemInviteInput, now time.Time) (*RedeemResult, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	tokenHash := HashToken(in.InviteToken)
	var invID, inviteType, role, expiresAtStr string
	var targetUserID, redeemedAt sql.NullString
	err = tx.QueryRowContext(ctx, `
		SELECT id, invite_type, target_user_id, role, expires_at, redeemed_at
		FROM invites
		WHERE token_hash = ?
	`, tokenHash).Scan(&invID, &inviteType, &targetUserID, &role, &expiresAtStr, &redeemedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrInvalidInviteToken
	}
	if err != nil {
		return nil, fmt.Errorf("query invite: %w", err)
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
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrInvalidInviteToken
		}
		if err != nil {
			return nil, fmt.Errorf("query target user: %w", err)
		}
		user.Disabled = disabledInt != 0
		if user.Disabled {
			return nil, ErrUserDisabled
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
	rawDevToken, devTokenHash, _, err := GenerateToken("dev_live_")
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

// AuthenticateDevice resolves a raw Bearer token to its Device and User.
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

// TouchDeviceLastSeen updates last_seen_at for a device.
func (s *Store) TouchDeviceLastSeen(ctx context.Context, deviceID string, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE devices SET last_seen_at = ? WHERE id = ?`, FormatTime(now), deviceID)
	return err
}

// ListMembers returns all non-disabled household members.
func (s *Store) ListMembers(ctx context.Context, includeRole bool) ([]MemberSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, display_name, role
		FROM users
		WHERE disabled = 0
		ORDER BY created_at ASC
	`)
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

// ListDevices returns active (non-revoked) devices for the user, or all devices if isAdmin.
func (s *Store) ListDevices(ctx context.Context, userID string, isAdmin bool) ([]Device, error) {
	query := `
		SELECT id, user_id, name, platform, fcm_token, last_seen_at
		FROM devices
		WHERE revoked_at IS NULL
	`
	var args []any
	if !isAdmin {
		query += ` AND user_id = ?`
		args = append(args, userID)
	}
	query += ` ORDER BY last_seen_at DESC`

	rows, err := s.db.QueryContext(ctx, query, args...)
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
			t, err := ParseTime(lastSeenStr.String)
			if err == nil {
				d.LastSeenAt = &t
			}
		}
		devices = append(devices, d)
	}
	return devices, rows.Err()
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
func (s *Store) RevokeDevice(ctx context.Context, requesterUserID string, isAdmin bool, targetDeviceID string, now time.Time) error {
	var ownerID string
	var revokedStr sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT user_id, revoked_at FROM devices WHERE id = ?`, targetDeviceID).Scan(&ownerID, &revokedStr)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("lookup device: %w", err)
	}
	if !isAdmin && ownerID != requesterUserID {
		return ErrForbidden
	}
	if revokedStr.Valid {
		return nil
	}
	_, err = s.db.ExecContext(ctx, `UPDATE devices SET revoked_at = ?, fcm_token = NULL WHERE id = ?`, FormatTime(now), targetDeviceID)
	return err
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
