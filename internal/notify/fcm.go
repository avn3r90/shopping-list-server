package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	firebase "firebase.google.com/go/v4"
	"firebase.google.com/go/v4/messaging"
	"google.golang.org/api/option"

	"shoplist-server/internal/store"
)

const DefaultFCMWindow = 7 * time.Second

// ErrUnregisteredToken can be returned by test/mock senders to trigger token cleanup.
var ErrUnregisteredToken = errors.New("unregistered fcm token")

// FCMSender abstracts Firebase Messaging Send for testability.
type FCMSender interface {
	Send(ctx context.Context, msg *messaging.Message) (string, error)
}

// WSPresenceChecker reports whether a device has an active WebSocket connection.
type WSPresenceChecker interface {
	IsDeviceConnected(deviceID string) bool
}

type FirebaseSender struct {
	client *messaging.Client
}

// NewFirebaseSender initializes a Firebase Messaging client from credentials JSON or file path.
func NewFirebaseSender(ctx context.Context, credFile, credJSON string) (*FirebaseSender, error) {
	var opts []option.ClientOption
	switch {
	case strings.TrimSpace(credJSON) != "":
		opts = append(opts, option.WithCredentialsJSON([]byte(credJSON)))
	case strings.TrimSpace(credFile) != "":
		opts = append(opts, option.WithCredentialsFile(credFile))
	}

	app, err := firebase.NewApp(ctx, nil, opts...)
	if err != nil {
		return nil, fmt.Errorf("firebase.NewApp: %w", err)
	}
	client, err := app.Messaging(ctx)
	if err != nil {
		return nil, fmt.Errorf("app.Messaging: %w", err)
	}
	return &FirebaseSender{client: client}, nil
}

func (s *FirebaseSender) Send(ctx context.Context, msg *messaging.Message) (string, error) {
	return s.client.Send(ctx, msg)
}

type FCMNotifierConfig struct {
	Store      *store.Store
	Sender     FCMSender
	WSPresence WSPresenceChecker
	Window     time.Duration
	Logger     *slog.Logger
}

// FCMNotifier batches version updates over a short debounce window and sends data-only FCM pushes
// containing only sync signal metadata (list_ids, version, origin_device_ids) — never list/item contents.
type FCMNotifier struct {
	store      *store.Store
	sender     FCMSender
	wsPresence WSPresenceChecker
	window     time.Duration
	logger     *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	closed  bool
	timer   *time.Timer
	pending *fcmBatch
}

type fcmBatch struct {
	version   int64
	originDev map[string]struct{}
	listIDs   map[string]struct{}
}

func NewFCMNotifier(cfg FCMNotifierConfig) *FCMNotifier {
	window := cfg.Window
	if window <= 0 {
		window = DefaultFCMWindow
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &FCMNotifier{
		store:      cfg.Store,
		sender:     cfg.Sender,
		wsPresence: cfg.WSPresence,
		window:     window,
		logger:     logger,
		ctx:        ctx,
		cancel:     cancel,
	}
}

// NotifyChange implements sync.ChangeObserver, coalescing changes into a single push per window.
// System-originated maintenance changes (originDeviceID == "") do not trigger high-priority FCM pushes.
func (n *FCMNotifier) NotifyChange(version int64, originDeviceID string, listIDs []string) {
	if n.sender == nil || originDeviceID == "" {
		return
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		return
	}

	if n.pending == nil {
		n.pending = &fcmBatch{
			version:   version,
			originDev: make(map[string]struct{}),
			listIDs:   make(map[string]struct{}),
		}
		n.timer = time.AfterFunc(n.window, n.flush)
	}
	if version > n.pending.version {
		n.pending.version = version
	}
	if originDeviceID != "" {
		n.pending.originDev[originDeviceID] = struct{}{}
	}
	for _, id := range listIDs {
		if id != "" {
			n.pending.listIDs[id] = struct{}{}
		}
	}
}

func (n *FCMNotifier) flush() {
	n.mu.Lock()
	batch := n.pending
	n.pending = nil
	n.timer = nil
	closed := n.closed
	n.mu.Unlock()

	if closed || batch == nil {
		return
	}

	origins := make([]string, 0, len(batch.originDev))
	for id := range batch.originDev {
		origins = append(origins, id)
	}
	sort.Strings(origins)

	listIDs := make([]string, 0, len(batch.listIDs))
	for id := range batch.listIDs {
		listIDs = append(listIDs, id)
	}
	sort.Strings(listIDs)

	if len(listIDs) == 0 {
		return
	}

	allowedByUser, err := n.store.ListAuthorizedUsersByLists(n.ctx, listIDs)
	if err != nil {
		n.logger.Error("fcm_authorize_users_failed", "err", err)
		return
	}

	soleAuthor := ""
	if len(origins) == 1 {
		soleAuthor = origins[0]
	}

	devices, err := n.store.ListDevicesWithFCM(n.ctx)
	if err != nil {
		n.logger.Error("fcm_list_devices_failed", "err", err)
		return
	}

	ttl := 24 * time.Hour
	serverTime := store.FormatTime(time.Now())
	originList := strings.Join(origins, ",")
	verStr := strconv.FormatInt(batch.version, 10)

	for _, dev := range devices {
		if dev.FCMToken == nil || *dev.FCMToken == "" {
			continue
		}
		userLists := allowedByUser[dev.UserID]
		if len(userLists) == 0 {
			continue
		}
		if soleAuthor != "" && dev.ID == soleAuthor {
			continue
		}
		if n.wsPresence != nil && n.wsPresence.IsDeviceConnected(dev.ID) {
			continue
		}

		// Filter list_ids per recipient user so private list UUIDs never leak in coalesced batches.
		devListIDs := make([]string, 0, len(listIDs))
		for _, id := range listIDs {
			if userLists[id] {
				devListIDs = append(devListIDs, id)
			}
		}
		if len(devListIDs) == 0 {
			continue
		}

		msg := &messaging.Message{
			Token: *dev.FCMToken,
			Android: &messaging.AndroidConfig{
				Priority:    "high",
				CollapseKey: "sync_available",
				TTL:         &ttl,
			},
			Data: map[string]string{
				"type":              "sync_available",
				"version":           verStr,
				"list_ids":          strings.Join(devListIDs, ","),
				"origin_device_ids": originList,
				"server_time":       serverTime,
			},
		}

		sendCtx, cancel := context.WithTimeout(n.ctx, 10*time.Second)
		_, sendErr := n.sender.Send(sendCtx, msg)
		cancel()

		if sendErr != nil {
			n.logger.Warn("fcm_send_failed", "device_id", dev.ID, "err", sendErr)
			if isTokenInvalid(sendErr) {
				if clrErr := n.store.ClearFCMTokenByValue(n.ctx, *dev.FCMToken); clrErr != nil {
					n.logger.Error("fcm_clear_token_failed", "device_id", dev.ID, "err", clrErr)
				}
			}
		}
	}
}

func isTokenInvalid(err error) bool {
	return errors.Is(err, ErrUnregisteredToken) ||
		messaging.IsUnregistered(err) ||
		messaging.IsRegistrationTokenNotRegistered(err)
}

// Close cancels pending timers and stops the notifier.
func (n *FCMNotifier) Close() {
	n.mu.Lock()
	n.closed = true
	if n.timer != nil {
		n.timer.Stop()
		n.timer = nil
	}
	n.pending = nil
	n.mu.Unlock()
	n.cancel()
}
