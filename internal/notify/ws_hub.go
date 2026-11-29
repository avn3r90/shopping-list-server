package notify

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"shoplist-server/internal/store"
)

const (
	DefaultWSPingInterval = 30 * time.Second
	DefaultWSPongTimeout  = 15 * time.Second
	DefaultWSWriteTimeout = 10 * time.Second
	DefaultWSDebounce     = 300 * time.Millisecond
	DefaultWSReadLimit    = 4096
	DefaultMaxWSPerUser   = 5
	DefaultMaxWSPerIP     = 20
)

// SyncAvailableMessage is the WebSocket server->client notification payload per API.md 5.1.
type SyncAvailableMessage struct {
	Type            string   `json:"type"`
	Version         int64    `json:"version"`
	OriginDeviceIDs []string `json:"origin_device_ids"`
	ServerTime      string   `json:"server_time"`
}

type clientIncomingMsg struct {
	Type    string   `json:"type"`
	ListIDs []string `json:"list_ids,omitempty"`
}

// ListAuthorizer resolves which user IDs have membership in any of listIDs.
type ListAuthorizer interface {
	ListAuthorizedUserIDsForLists(ctx context.Context, listIDs []string) (map[string]bool, error)
}

type wsClient struct {
	deviceID        string
	userID          string
	clientIP        string
	conn            *websocket.Conn
	send            chan []byte
	mu              sync.RWMutex
	subscribedLists map[string]struct{}
	cancel          context.CancelFunc
}

func (c *wsClient) matchesLists(listIDs []string) bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if len(c.subscribedLists) == 0 || len(listIDs) == 0 {
		return true
	}
	for _, id := range listIDs {
		if _, ok := c.subscribedLists[id]; ok {
			return true
		}
	}
	return false
}

func (c *wsClient) setSubscribedLists(listIDs []string) bool {
	m := make(map[string]struct{}, len(listIDs))
	for _, id := range listIDs {
		if !store.IsValidUUID(id) {
			return false
		}
		m[id] = struct{}{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(m) == 0 {
		c.subscribedLists = nil
	} else {
		c.subscribedLists = m
	}
	return true
}

type WSHubConfig struct {
	PingInterval   time.Duration
	PongTimeout    time.Duration
	WriteTimeout   time.Duration
	Debounce       time.Duration
	MaxPerUser     int
	MaxPerIP       int
	AllowedOrigins []string
	Authorizer     ListAuthorizer
	Logger         *slog.Logger
}

// WSHub manages active WebSocket connections and broadcasts list-authorized sync_available signals.
type WSHub struct {
	cfg    WSHubConfig
	logger *slog.Logger

	mu      sync.RWMutex
	clients map[*wsClient]struct{}
	byDev   map[string]map[*wsClient]struct{}
	byUser  map[string]int
	byIP    map[string]int
	closed  bool

	batchMu    sync.Mutex
	pending    *wsPendingBatch
	batchTimer *time.Timer
}

type wsPendingBatch struct {
	version   int64
	originDev map[string]struct{}
	listIDs   map[string]struct{}
}

// NewWSHub creates a new WebSocket hub.
func NewWSHub(cfg WSHubConfig) *WSHub {
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = DefaultWSPingInterval
	}
	if cfg.PongTimeout <= 0 {
		cfg.PongTimeout = DefaultWSPongTimeout
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = DefaultWSWriteTimeout
	}
	if cfg.Debounce < 0 {
		cfg.Debounce = DefaultWSDebounce
	}
	if cfg.MaxPerUser <= 0 {
		cfg.MaxPerUser = DefaultMaxWSPerUser
	}
	if cfg.MaxPerIP <= 0 {
		cfg.MaxPerIP = DefaultMaxWSPerIP
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &WSHub{
		cfg:     cfg,
		logger:  logger,
		clients: make(map[*wsClient]struct{}),
		byDev:   make(map[string]map[*wsClient]struct{}),
		byUser:  make(map[string]int),
		byIP:    make(map[string]int),
	}
}

// IsDeviceConnected reports whether a device currently has at least one live WS connection.
func (h *WSHub) IsDeviceConnected(deviceID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.byDev[deviceID]) > 0
}

// ConnectedCount returns total active WebSocket connections.
func (h *WSHub) ConnectedCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// IsOriginAllowed checks Origin when present (empty Origin from native mobile clients is permitted).
func (h *WSHub) IsOriginAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	if len(h.cfg.AllowedOrigins) > 0 {
		for _, allowed := range h.cfg.AllowedOrigins {
			if strings.EqualFold(strings.TrimSpace(allowed), origin) || strings.EqualFold(strings.TrimSpace(allowed), u.Host) {
				return true
			}
		}
		return false
	}
	return strings.EqualFold(u.Host, r.Host)
}

// NotifyChange implements sync.ChangeObserver, coalescing bursts within Debounce before broadcasting.
func (h *WSHub) NotifyChange(version int64, originDeviceID string, listIDs []string) {
	if h.cfg.Debounce == 0 {
		origins := []string{}
		if originDeviceID != "" {
			origins = []string{originDeviceID}
		}
		h.broadcast(version, origins, listIDs)
		return
	}

	h.batchMu.Lock()
	defer h.batchMu.Unlock()

	if h.pending == nil {
		h.pending = &wsPendingBatch{
			version:   version,
			originDev: make(map[string]struct{}),
			listIDs:   make(map[string]struct{}),
		}
		h.batchTimer = time.AfterFunc(h.cfg.Debounce, h.flushBatch)
	}
	if version > h.pending.version {
		h.pending.version = version
	}
	if originDeviceID != "" {
		h.pending.originDev[originDeviceID] = struct{}{}
	}
	for _, id := range listIDs {
		if id != "" {
			h.pending.listIDs[id] = struct{}{}
		}
	}
}

func (h *WSHub) flushBatch() {
	h.batchMu.Lock()
	b := h.pending
	h.pending = nil
	h.batchTimer = nil
	h.batchMu.Unlock()

	if b == nil {
		return
	}
	origins := make([]string, 0, len(b.originDev))
	for id := range b.originDev {
		origins = append(origins, id)
	}
	lists := make([]string, 0, len(b.listIDs))
	for id := range b.listIDs {
		lists = append(lists, id)
	}
	h.broadcast(b.version, origins, lists)
}

func (h *WSHub) broadcast(version int64, originDeviceIDs []string, listIDs []string) {
	var allowedUsers map[string]bool
	if h.cfg.Authorizer != nil {
		if len(listIDs) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		m, err := h.cfg.Authorizer.ListAuthorizedUserIDsForLists(ctx, listIDs)
		cancel()
		if err != nil {
			h.logger.Error("ws_authorize_failed", "err", err)
			return
		}
		allowedUsers = m
	}

	msg := SyncAvailableMessage{
		Type:            "sync_available",
		Version:         version,
		OriginDeviceIDs: originDeviceIDs,
		ServerTime:      store.FormatTime(time.Now()),
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		h.logger.Error("ws_marshal_error", "err", err)
		return
	}

	soleAuthor := ""
	if len(originDeviceIDs) == 1 {
		soleAuthor = originDeviceIDs[0]
	}

	h.mu.RLock()
	targets := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		if soleAuthor != "" && c.deviceID == soleAuthor {
			continue
		}
		if allowedUsers != nil && !allowedUsers[c.userID] {
			continue
		}
		if !c.matchesLists(listIDs) {
			continue
		}
		targets = append(targets, c)
	}
	h.mu.RUnlock()

	for _, c := range targets {
		select {
		case c.send <- payload:
		default:
			h.logger.Warn("ws_slow_client_dropping", "device_id", c.deviceID)
			c.cancel()
		}
	}
}

// Close shuts down the hub and closes all active WebSocket connections gracefully.
func (h *WSHub) Close() {
	h.batchMu.Lock()
	if h.batchTimer != nil {
		h.batchTimer.Stop()
		h.batchTimer = nil
	}
	h.pending = nil
	h.batchMu.Unlock()

	h.mu.Lock()
	h.closed = true
	clients := make([]*wsClient, 0, len(h.clients))
	for c := range h.clients {
		clients = append(clients, c)
	}
	h.mu.Unlock()

	for _, c := range clients {
		_ = c.conn.Close(websocket.StatusGoingAway, "server shutting down")
		c.cancel()
	}
}

var errTooManyConns = errors.New("too many websocket connections")

func (h *WSHub) reserveSlot(userID, clientIP string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errors.New("hub closed")
	}
	if h.byUser[userID] >= h.cfg.MaxPerUser {
		return errTooManyConns
	}
	if clientIP != "" && h.byIP[clientIP] >= h.cfg.MaxPerIP {
		return errTooManyConns
	}
	h.byUser[userID]++
	if clientIP != "" {
		h.byIP[clientIP]++
	}
	return nil
}

func (h *WSHub) releaseSlot(userID, clientIP string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.byUser[userID] <= 1 {
		delete(h.byUser, userID)
	} else {
		h.byUser[userID]--
	}
	if clientIP != "" {
		if h.byIP[clientIP] <= 1 {
			delete(h.byIP, clientIP)
		} else {
			h.byIP[clientIP]--
		}
	}
}

func (h *WSHub) attachClient(c *wsClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.clients[c] = struct{}{}
	if h.byDev[c.deviceID] == nil {
		h.byDev[c.deviceID] = make(map[*wsClient]struct{})
	}
	h.byDev[c.deviceID][c] = struct{}{}
}

func (h *WSHub) detachClient(c *wsClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.clients, c)
	if set := h.byDev[c.deviceID]; set != nil {
		delete(set, c)
		if len(set) == 0 {
			delete(h.byDev, c.deviceID)
		}
	}
}

// ServeConn validates Origin & connection limits, clears HTTP server deadlines, upgrades to WebSocket, and manages lifecycle.
func (h *WSHub) ServeConn(w http.ResponseWriter, r *http.Request, userID, deviceID, clientIP string) {
	if !h.IsOriginAllowed(r) {
		http.Error(w, `{"error":{"code":"FORBIDDEN","message":"Origin not allowed."}}`, http.StatusForbidden)
		return
	}
	if err := h.reserveSlot(userID, clientIP); err != nil {
		w.Header().Set("Retry-After", "10")
		http.Error(w, `{"error":{"code":"RATE_LIMITED","message":"Too many active WebSocket connections."}}`, http.StatusTooManyRequests)
		return
	}
	defer h.releaseSlot(userID, clientIP)

	// Clear http.Server ReadTimeout/WriteTimeout deadlines before Hijack so long-lived WS connections
	// are governed solely by our ping/pong and write timeouts.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	_ = rc.SetWriteDeadline(time.Time{})

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true, // Origin already verified explicitly above
	})
	if err != nil {
		h.logger.Warn("ws_accept_failed", "err", err)
		return
	}
	conn.SetReadLimit(DefaultWSReadLimit)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	client := &wsClient{
		deviceID: deviceID,
		userID:   userID,
		clientIP: clientIP,
		conn:     conn,
		send:     make(chan []byte, 32),
		cancel:   cancel,
	}

	h.attachClient(client)
	defer h.detachClient(client)

	readErrCh := make(chan error, 1)
	go func() {
		defer close(readErrCh)
		for {
			msgType, data, err := conn.Read(ctx)
			if err != nil {
				readErrCh <- err
				return
			}
			if msgType != websocket.MessageText {
				_ = conn.Close(websocket.StatusUnsupportedData, "text messages only")
				readErrCh <- errors.New("unsupported message type")
				return
			}
			var msg clientIncomingMsg
			dec := json.NewDecoder(strings.NewReader(string(data)))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&msg); err != nil {
				_ = conn.Close(websocket.StatusPolicyViolation, "invalid message payload")
				readErrCh <- err
				return
			}
			switch msg.Type {
			case "subscribe":
				if !client.setSubscribedLists(msg.ListIDs) {
					_ = conn.Close(websocket.StatusPolicyViolation, "invalid list_ids")
					readErrCh <- errors.New("invalid list_ids")
					return
				}
			case "ack":
				// Permitted keepalive/ack message
			default:
				_ = conn.Close(websocket.StatusPolicyViolation, "unknown message type")
				readErrCh <- errors.New("unknown message type")
				return
			}
		}
	}()

	ticker := time.NewTicker(h.cfg.PingInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			_ = conn.Close(websocket.StatusNormalClosure, "closed")
			return
		case err := <-readErrCh:
			var ce websocket.CloseError
			if err != nil && !errors.As(err, &ce) && !errors.Is(err, context.Canceled) {
				h.logger.Debug("ws_read_ended", "device_id", deviceID, "err", err)
			}
			cancel()
			_ = conn.Close(websocket.StatusNormalClosure, "bye")
			return
		case payload := <-client.send:
			writeCtx, writeCancel := context.WithTimeout(ctx, h.cfg.WriteTimeout)
			err := conn.Write(writeCtx, websocket.MessageText, payload)
			writeCancel()
			if err != nil {
				cancel()
				_ = conn.CloseNow()
				return
			}
		case <-ticker.C:
			pingCtx, pingCancel := context.WithTimeout(ctx, h.cfg.PongTimeout)
			err := conn.Ping(pingCtx)
			pingCancel()
			if err != nil {
				h.logger.Debug("ws_ping_timeout", "device_id", deviceID, "err", err)
				cancel()
				_ = conn.Close(websocket.StatusPolicyViolation, "ping timeout")
				return
			}
		}
	}
}
