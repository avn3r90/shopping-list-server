package notify

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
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

type wsClient struct {
	deviceID        string
	userID          string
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

func (c *wsClient) setSubscribedLists(listIDs []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(listIDs) == 0 {
		c.subscribedLists = nil
		return
	}
	m := make(map[string]struct{}, len(listIDs))
	for _, id := range listIDs {
		if id != "" {
			m[id] = struct{}{}
		}
	}
	c.subscribedLists = m
}

type WSHubConfig struct {
	PingInterval time.Duration
	PongTimeout  time.Duration
	WriteTimeout time.Duration
	Debounce     time.Duration
	Logger       *slog.Logger
}

// WSHub manages active WebSocket connections and broadcasts sync_available signals.
type WSHub struct {
	cfg    WSHubConfig
	logger *slog.Logger

	mu      sync.RWMutex
	clients map[*wsClient]struct{}
	byDev   map[string]map[*wsClient]struct{}
	closed  bool

	batchMu     sync.Mutex
	pending     *wsPendingBatch
	batchTimer  *time.Timer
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
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	return &WSHub{
		cfg:     cfg,
		logger:  logger,
		clients: make(map[*wsClient]struct{}),
		byDev:   make(map[string]map[*wsClient]struct{}),
	}
}

// IsDeviceConnected reports whether a device currently has at least one live WS connection.
func (h *WSHub) IsDeviceConnected(deviceID string) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	set := h.byDev[deviceID]
	return len(set) > 0
}

// ConnectedCount returns total active WebSocket connections.
func (h *WSHub) ConnectedCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// NotifyChange implements sync.ChangeObserver, coalescing bursts within Debounce before broadcasting.
func (h *WSHub) NotifyChange(version int64, originDeviceID string, listIDs []string) {
	if h.cfg.Debounce == 0 {
		h.broadcast(version, []string{originDeviceID}, listIDs)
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
			// Slow consumer: drop connection so it reconnects and pulls /sync.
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

func (h *WSHub) register(c *wsClient) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.clients[c] = struct{}{}
	if h.byDev[c.deviceID] == nil {
		h.byDev[c.deviceID] = make(map[*wsClient]struct{})
	}
	h.byDev[c.deviceID][c] = struct{}{}
	return true
}

func (h *WSHub) unregister(c *wsClient) {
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

// ServeConn upgrades an authenticated HTTP request to WebSocket and manages its lifecycle.
func (h *WSHub) ServeConn(w http.ResponseWriter, r *http.Request, userID, deviceID string) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		h.logger.Warn("ws_accept_failed", "err", err)
		return
	}
	conn.SetReadLimit(16 * 1024)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	client := &wsClient{
		deviceID: deviceID,
		userID:   userID,
		conn:     conn,
		send:     make(chan []byte, 32),
		cancel:   cancel,
	}

	if listID := r.URL.Query().Get("list_id"); listID != "" {
		client.setSubscribedLists([]string{listID})
	}

	if !h.register(client) {
		_ = conn.Close(websocket.StatusGoingAway, "server shutting down")
		return
	}
	defer h.unregister(client)

	// One reader goroutine is required by coder/websocket so control frames (Pong/Close) are processed.
	readErrCh := make(chan error, 1)
	go func() {
		defer close(readErrCh)
		for {
			msgType, data, err := conn.Read(ctx)
			if err != nil {
				readErrCh <- err
				return
			}
			if msgType == websocket.MessageText {
				var msg clientIncomingMsg
				if json.Unmarshal(data, &msg) == nil && msg.Type == "subscribe" {
					client.setSubscribedLists(msg.ListIDs)
				}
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
