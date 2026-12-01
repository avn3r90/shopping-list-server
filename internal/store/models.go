package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"time"
)

const (
	TimestampFormat       = "2006-01-02T15:04:05.000Z"
	DefaultShoppingListID = "00000000-0000-4000-8000-000000000100"
)

var uuidRegex = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Sentinel errors returned by the store layer.
var (
	ErrUnauthorized       = errors.New("unauthorized")
	ErrTokenRevoked       = errors.New("token revoked")
	ErrUserDisabled       = errors.New("user disabled")
	ErrInvalidInviteToken = errors.New("invalid invite token")
	ErrValidation         = errors.New("validation error")
	ErrForbidden          = errors.New("forbidden")
	ErrNotFound           = errors.New("not found")
	ErrSyncResetRequired  = errors.New("sync reset required")
	ErrListNotFound       = errors.New("list not found")
	ErrListDeleted        = errors.New("list deleted")
	ErrLimitExceeded      = errors.New("limit exceeded")
	ErrInvalidWSTicket    = errors.New("invalid ws ticket")
)

type User struct {
	ID          string    `json:"id"`
	DisplayName string    `json:"display_name"`
	Role        string    `json:"role"`
	CreatedAt   time.Time `json:"created_at"`
	Disabled    bool      `json:"disabled"`
}

type MemberSummary struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role,omitempty"`
}

type Device struct {
	ID         string     `json:"id"`
	UserID     string     `json:"user_id"`
	Name       string     `json:"name"`
	Platform   string     `json:"platform"`
	TokenHash  string     `json:"-"`
	FCMToken   *string    `json:"-"`
	LastSeenAt *time.Time `json:"last_seen_at"`
	RevokedAt  *time.Time `json:"revoked_at,omitempty"`
}

type Invite struct {
	ID           string     `json:"id"`
	InviteType   string     `json:"invite_type"`
	TargetUserID *string    `json:"target_user_id"`
	Role         string     `json:"role"`
	TokenPreview string     `json:"token_preview"`
	CreatedBy    string     `json:"created_by"`
	ExpiresAt    time.Time  `json:"expires_at"`
	RedeemedAt   *time.Time `json:"redeemed_at,omitempty"`
}

type ShoppingList struct {
	ID                string    `json:"id"`
	Name              string    `json:"name"`
	SortOrder         int       `json:"sort_order"`
	IsPrivate         bool      `json:"is_private"`
	IsPinned          bool      `json:"is_pinned"`
	Deleted           bool      `json:"deleted"`
	UpdatedAt         time.Time `json:"updated_at"`
	UpdatedByUserID   string    `json:"updated_by_user_id"`
	UpdatedByDeviceID string    `json:"updated_by_device_id"`
	Version           int64     `json:"version"`
}

type ShoppingItem struct {
	ID                string    `json:"id"`
	ListID            string    `json:"list_id"`
	Name              string    `json:"name"`
	Quantity          *string   `json:"quantity"`
	Checked           bool      `json:"checked"`
	Deleted           bool      `json:"deleted"`
	UpdatedAt         time.Time `json:"updated_at"`
	UpdatedByUserID   string    `json:"updated_by_user_id"`
	UpdatedByDeviceID string    `json:"updated_by_device_id"`
	Version           int64     `json:"version"`
}

// NewUUID generates a canonical lowercase UUID v4 using crypto/rand.
func NewUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("rand.Read: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// IsValidUUID checks canonical lowercase UUID format.
func IsValidUUID(s string) bool {
	return uuidRegex.MatchString(s)
}

// GenerateToken creates a random opaque token with prefix and numBytes of CSPRNG entropy,
// returning the raw token, its SHA-256 hex hash, and a safe non-secret preview.
func GenerateToken(prefix string, numBytes int) (raw string, hash string, preview string, err error) {
	if numBytes < 16 {
		numBytes = 16
	}
	b := make([]byte, numBytes)
	if _, err = rand.Read(b); err != nil {
		return "", "", "", fmt.Errorf("rand.Read: %w", err)
	}
	hexStr := hex.EncodeToString(b)
	raw = prefix + hexStr
	hash = HashToken(raw)
	if len(raw) > 16 {
		preview = raw[:13] + "..." + raw[len(raw)-4:]
	} else {
		preview = raw
	}
	return raw, hash, preview, nil
}

// HashToken computes the SHA-256 hex digest of a token.
func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// FormatTime formats a time in UTC with millisecond precision per API.md.
func FormatTime(t time.Time) string {
	return t.UTC().Truncate(time.Millisecond).Format(TimestampFormat)
}

// ParseTime parses an RFC3339/RFC3339Nano timestamp and normalizes it to UTC millisecond precision.
func ParseTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, err
	}
	return t.UTC().Truncate(time.Millisecond), nil
}
