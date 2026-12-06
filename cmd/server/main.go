package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"shoplist-server/internal/api"
	"shoplist-server/internal/notify"
	"shoplist-server/internal/recipes"
	"shoplist-server/internal/store"
	"shoplist-server/internal/sync"
)

var Version = "0.2.3"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-v":
			fmt.Printf("shoplist-server %s\n", Version)
			return nil
		case "invite":
			return runInviteCLI(args[1:])
		case "device":
			return runDeviceCLI(args[1:])
		case "user":
			return runUserCLI(args[1:])
		case "list":
			return runListCLI(args[1:])
		case "prune":
			return runPruneCLI(args[1:])
		case "prune-lists":
			return runPruneListsCLI(args[1:])
		case "prune-db":
			return runPruneDBCLI(args[1:])
		case "serve":
			args = args[1:]
		}
	}
	return runServe(args)
}

func defaultDBPath() string {
	if v := os.Getenv("DB_PATH"); v != "" {
		return v
	}
	return "./data/shoplist.db"
}

func openStore(dbPath string) (*store.Store, error) {
	if dbPath != ":memory:" {
		if dir := filepath.Dir(dbPath); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return nil, fmt.Errorf("create db dir: %w", err)
			}
		}
	}
	shared := true
	if raw := strings.TrimSpace(strings.ToLower(os.Getenv("HOUSEHOLD_SHARED"))); raw == "false" || raw == "0" || raw == "no" {
		shared = false
	}
	return store.OpenWithConfig(dbPath, store.Config{SharedHousehold: shared})
}

func splitCSV(raw string) []string {
	var out []string
	for _, part := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(part); s != "" {
			out = append(out, s)
		}
	}
	return out
}

const (
	lowRAMThresholdBytes = 1024 * 1024 * 1024 // 1 GiB
	lowRAMGoMemLimit     = 96 * 1024 * 1024   // 96 MiB
)

func configureAutoMemoryLimit(logger *slog.Logger) {
	if strings.TrimSpace(os.Getenv("GOMEMLIMIT")) != "" {
		return
	}
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return
	}
	totalBytes, ok := parseProcMemTotalBytes(string(raw))
	if !ok || totalBytes <= 0 || totalBytes >= lowRAMThresholdBytes {
		return
	}
	debug.SetMemoryLimit(lowRAMGoMemLimit)
	logger.Info("low_ram_memory_limit_enabled",
		"total_ram_mib", totalBytes/(1024*1024),
		"gomemlimit_mib", lowRAMGoMemLimit/(1024*1024),
	)
}

func parseProcMemTotalBytes(meminfo string) (int64, bool) {
	for _, line := range strings.Split(meminfo, "\n") {
		if !strings.HasPrefix(line, "MemTotal:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "MemTotal:"))
		if len(fields) == 0 {
			return 0, false
		}
		kb, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil || kb <= 0 {
			return 0, false
		}
		return kb * 1024, true
	}
	return 0, false
}

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", envOrDefault("LISTEN_ADDR", ":11987"), "HTTP listen address")
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	configureAutoMemoryLimit(logger)
	st, err := openStore(*dbPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = st.Close() }()

	wsHub := notify.NewWSHub(notify.WSHubConfig{
		Authorizer:     st,
		AllowedOrigins: splitCSV(os.Getenv("WS_ALLOWED_ORIGINS")),
		Logger:         logger,
	})
	defer wsHub.Close()

	syncSvc := sync.NewService(st, wsHub)

	if fcmNotifier := initFCMNotifier(st, wsHub, logger); fcmNotifier != nil {
		defer fcmNotifier.Close()
		syncSvc.AddObserver(fcmNotifier)
	}

	recipeHandler := api.NewRecipeHandler(recipes.NewFetcher(), syncSvc, logger)
	trustedProxies := api.ParseTrustedProxies(os.Getenv("TRUSTED_PROXIES"))

	router := api.NewRouter(api.RouterDeps{
		Store:          st,
		SyncService:    syncSvc,
		Logger:         logger,
		TrustedProxies: trustedProxies,
		WSHandler:      wsHub.ServeConn,
		RecipeImport:   recipeHandler.ImportRecipe,
		ItemsFromRecipe: recipeHandler.AddItemsFromRecipe,
	})

	srv := &http.Server{
		Addr:              *addr,
		Handler:           router,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    16 << 10,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("server_starting", "version", Version, "addr", *addr, "db", *dbPath)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	startInactivityPruner(sigCtx, st, logger)
	startExpiredListPruner(sigCtx, syncSvc, logger)
	startDatabaseMaintainer(sigCtx, st, logger)

	select {
	case err := <-errCh:
		return err
	case <-sigCtx.Done():
		logger.Info("server_shutting_down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

func runInviteCLI(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: server invite <create|list|revoke> [flags]")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "create":
		fs := flag.NewFlagSet("invite create", flag.ContinueOnError)
		dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
		invType := fs.String("type", "new_user", "Invite type: new_user or link_device")
		role := fs.String("role", "", "Role for new_user: admin or member")
		userID := fs.String("user-id", "", "Target user UUID for link_device")
		ttl := fs.Duration("ttl", 24*time.Hour, "Invite TTL (e.g. 24h)")
		if err := fs.Parse(rest); err != nil {
			return err
		}

		st, err := openStore(*dbPath)
		if err != nil {
			return fmt.Errorf("open store: %w", err)
		}
		defer func() { _ = st.Close() }()

		ctx := context.Background()
		chosenRole := *role
		var targetUser *string

		if *invType == "new_user" {
			if chosenRole == "" {
				n, err := st.CountUsers(ctx)
				if err != nil {
					return err
				}
				if n == 0 {
					chosenRole = "admin"
				} else {
					chosenRole = "member"
				}
			}
			if chosenRole != "admin" && chosenRole != "member" {
				return errors.New("role must be 'admin' or 'member'")
			}
		} else if *invType == "link_device" {
			if !store.IsValidUUID(*userID) {
				return errors.New("--user-id must be a valid UUID for link_device")
			}
			u, err := st.GetUser(ctx, *userID)
			if err != nil {
				return fmt.Errorf("target user lookup: %w", err)
			}
			targetUser = &u.ID
			chosenRole = u.Role
		} else {
			return errors.New("type must be 'new_user' or 'link_device'")
		}

		inv, rawToken, err := st.CreateInvite(ctx, store.CreateInviteInput{
			InviteType:   *invType,
			TargetUserID: targetUser,
			Role:         chosenRole,
			CreatedBy:    store.SystemCreatorID,
			TTL:          *ttl,
		}, time.Now())
		if err != nil {
			return err
		}

		fmt.Printf("Invite created:\n")
		fmt.Printf("  ID:           %s\n", inv.ID)
		fmt.Printf("  Type:         %s\n", inv.InviteType)
		fmt.Printf("  Role:         %s\n", inv.Role)
		fmt.Printf("  Expires At:   %s\n", store.FormatTime(inv.ExpiresAt))
		fmt.Printf("  Invite Token: %s\n", rawToken)
		fmt.Printf("  Invite URI:   shoplist://invite?token=%s\n", rawToken)
		return nil

	case "list":
		fs := flag.NewFlagSet("invite list", flag.ContinueOnError)
		dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		st, err := openStore(*dbPath)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		invites, err := st.ListActiveInvites(context.Background(), "", true, time.Now())
		if err != nil {
			return err
		}
		if len(invites) == 0 {
			fmt.Println("No active invites.")
			return nil
		}
		for _, inv := range invites {
			fmt.Printf("%s\t%s\trole=%s\tpreview=%s\texpires=%s\n",
				inv.ID, inv.InviteType, inv.Role, inv.TokenPreview, store.FormatTime(inv.ExpiresAt))
		}
		return nil

	case "revoke":
		fs := flag.NewFlagSet("invite revoke", flag.ContinueOnError)
		dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return errors.New("usage: server invite revoke [--db path] <invite_id>")
		}
		inviteID := fs.Arg(0)
		if !store.IsValidUUID(inviteID) {
			return errors.New("invalid invite_id UUID")
		}
		st, err := openStore(*dbPath)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		if err := st.DeleteInvite(context.Background(), inviteID, "", true); err != nil {
			return err
		}
		fmt.Printf("Invite %s revoked.\n", inviteID)
		return nil

	default:
		return fmt.Errorf("unknown invite subcommand %q", sub)
	}
}

func runDeviceCLI(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: server device <list|revoke|delete> [flags]")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		fs := flag.NewFlagSet("device list", flag.ContinueOnError)
		dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		st, err := openStore(*dbPath)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		devices, err := st.ListAllDevices(context.Background())
		if err != nil {
			return err
		}
		if len(devices) == 0 {
			fmt.Println("No devices registered.")
			return nil
		}
		for _, d := range devices {
			lastSeen := "never"
			if d.LastSeenAt != nil {
				lastSeen = store.FormatTime(*d.LastSeenAt)
			}
			status := "active"
			if d.RevokedAt != nil {
				status = "revoked(" + store.FormatTime(*d.RevokedAt) + ")"
			}
			fmt.Printf("%s\tuser=%s (%s)\tname=%q\tplatform=%s\tlast_seen=%s\tstatus=%s\n",
				d.ID, d.UserDisplayName, d.UserID, d.Name, d.Platform, lastSeen, status)
		}
		return nil

	case "revoke":
		fs := flag.NewFlagSet("device revoke", flag.ContinueOnError)
		dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return errors.New("usage: server device revoke [--db path] <device_id>")
		}
		deviceID := fs.Arg(0)
		if !store.IsValidUUID(deviceID) {
			return errors.New("invalid device_id UUID")
		}
		st, err := openStore(*dbPath)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		if err := st.RevokeDevice(context.Background(), "", true, deviceID, time.Now()); err != nil {
			return err
		}
		fmt.Printf("Device %s revoked.\n", deviceID)
		return nil

	case "delete":
		fs := flag.NewFlagSet("device delete", flag.ContinueOnError)
		dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return errors.New("usage: server device delete [--db path] <device_id>")
		}
		deviceID := fs.Arg(0)
		if !store.IsValidUUID(deviceID) {
			return errors.New("invalid device_id UUID")
		}
		st, err := openStore(*dbPath)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		if err := st.DeleteDevice(context.Background(), deviceID); err != nil {
			return err
		}
		fmt.Printf("Device %s permanently deleted.\n", deviceID)
		return nil

	default:
		return fmt.Errorf("unknown device subcommand %q", sub)
	}
}

func runUserCLI(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: server user <list|disable|delete> [flags]")
	}
	sub := args[0]
	rest := args[1:]

	switch sub {
	case "list":
		fs := flag.NewFlagSet("user list", flag.ContinueOnError)
		dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		st, err := openStore(*dbPath)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		users, err := st.ListAllUsers(context.Background())
		if err != nil {
			return err
		}
		if len(users) == 0 {
			fmt.Println("No users registered.")
			return nil
		}
		for _, u := range users {
			fmt.Printf("%s\t%q\trole=%s\tdisabled=%v\tcreated=%s\n",
				u.ID, u.DisplayName, u.Role, u.Disabled, store.FormatTime(u.CreatedAt))
		}
		return nil

	case "disable":
		fs := flag.NewFlagSet("user disable", flag.ContinueOnError)
		dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return errors.New("usage: server user disable [--db path] <user_id>")
		}
		userID := fs.Arg(0)
		if !store.IsValidUUID(userID) {
			return errors.New("invalid user_id UUID")
		}
		st, err := openStore(*dbPath)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		if err := st.DisableUser(context.Background(), userID, time.Now()); err != nil {
			return err
		}
		fmt.Printf("User %s disabled and all devices revoked.\n", userID)
		return nil

	case "delete":
		fs := flag.NewFlagSet("user delete", flag.ContinueOnError)
		dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() < 1 {
			return errors.New("usage: server user delete [--db path] <user_id>")
		}
		userID := fs.Arg(0)
		if !store.IsValidUUID(userID) {
			return errors.New("invalid user_id UUID")
		}
		st, err := openStore(*dbPath)
		if err != nil {
			return err
		}
		defer func() { _ = st.Close() }()
		if err := st.DeleteUser(context.Background(), userID); err != nil {
			return err
		}
		fmt.Printf("User %s permanently deleted.\n", userID)
		return nil

	default:
		return fmt.Errorf("unknown user subcommand %q", sub)
	}
}

func runPruneCLI(args []string) error {
	fs := flag.NewFlagSet("prune", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	ttl := fs.Duration("ttl", defaultInactivityTTL(), "Inactivity TTL (default 1440h = 60 days)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := openStore(*dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	res, err := st.PruneInactive(context.Background(), *ttl, time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("Pruned inactive records (ttl=%s): deleted_devices=%d deleted_users=%d\n",
		ttl.String(), res.DeletedDevices, res.DeletedUsers)
	return nil
}

func defaultInactivityTTL() time.Duration {
	if raw := os.Getenv("INACTIVITY_TTL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return 60 * 24 * time.Hour
}

func startInactivityPruner(ctx context.Context, st *store.Store, logger *slog.Logger) {
	ttl := defaultInactivityTTL()
	interval := 6 * time.Hour
	if raw := os.Getenv("INACTIVITY_PRUNE_INTERVAL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			interval = d
		}
	}

	runOnce := func() {
		pruneCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		res, err := st.PruneInactive(pruneCtx, ttl, time.Now())
		if err != nil {
			logger.Error("inactivity_prune_failed", "err", err)
			return
		}
		if res.DeletedDevices > 0 || res.DeletedUsers > 0 {
			logger.Info("audit_inactivity_pruned",
				"ttl", ttl.String(),
				"deleted_devices", res.DeletedDevices,
				"deleted_users", res.DeletedUsers,
			)
		}
	}

	runOnce()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runOnce()
			}
		}
	}()
}

func defaultTombstoneRetention() time.Duration {
	if raw := os.Getenv("DB_TOMBSTONE_RETENTION"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return 720 * time.Hour // 30 days
}

func defaultIdempotencyRetention() time.Duration {
	if raw := os.Getenv("DB_IDEMPOTENCY_RETENTION"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return 168 * time.Hour // 7 days
}

func runPruneDBCLI(args []string) error {
	fs := flag.NewFlagSet("prune-db", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	tombstoneTTL := fs.Duration("tombstone-ttl", defaultTombstoneRetention(), "Tombstone/invite retention (default 720h = 30d)")
	idempotencyTTL := fs.Duration("idempotency-ttl", defaultIdempotencyRetention(), "Idempotency record retention (default 168h = 7d)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := openStore(*dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	res, err := st.PruneDatabase(context.Background(), *tombstoneTTL, *idempotencyTTL, time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("Pruned database: deleted_items=%d deleted_lists=%d deleted_idempotency=%d deleted_invites=%d deleted_ws_tickets=%d min_available_version=%d vacuumed=%v\n",
		res.DeletedItems, res.DeletedLists, res.DeletedIdempotency, res.DeletedInvites, res.DeletedWSTickets, res.MinAvailableVer, res.Vacuumed)
	return nil
}

func startDatabaseMaintainer(ctx context.Context, st *store.Store, logger *slog.Logger) {
	tombstoneTTL := defaultTombstoneRetention()
	idempotencyTTL := defaultIdempotencyRetention()
	interval := 6 * time.Hour
	if raw := os.Getenv("DB_MAINTENANCE_INTERVAL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			interval = d
		}
	}

	runOnce := func() {
		pruneCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		res, err := st.PruneDatabase(pruneCtx, tombstoneTTL, idempotencyTTL, time.Now())
		if err != nil {
			logger.Error("db_maintenance_failed", "err", err)
			return
		}
		if res.DeletedItems > 0 || res.DeletedLists > 0 || res.DeletedIdempotency > 0 || res.DeletedInvites > 0 || res.DeletedWSTickets > 0 || res.Vacuumed {
			logger.Info("audit_db_maintained",
				"deleted_items", res.DeletedItems,
				"deleted_lists", res.DeletedLists,
				"deleted_idempotency", res.DeletedIdempotency,
				"deleted_invites", res.DeletedInvites,
				"deleted_ws_tickets", res.DeletedWSTickets,
				"min_available_version", res.MinAvailableVer,
				"vacuumed", res.Vacuumed,
			)
		}
	}

	runOnce()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runOnce()
			}
		}
	}()
}

func defaultExpiredListTTL() time.Duration {
	if raw := os.Getenv("EXPIRED_LIST_TTL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			return d
		}
	}
	return 1 * time.Hour
}

func runPruneListsCLI(args []string) error {
	fs := flag.NewFlagSet("prune-lists", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	ttl := fs.Duration("ttl", defaultExpiredListTTL(), "List expiration TTL (default 1h)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, err := openStore(*dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	res, err := st.PruneExpiredLists(context.Background(), *ttl, time.Now())
	if err != nil {
		return err
	}
	fmt.Printf("Pruned expired lists (ttl=%s): expired_count=%d current_version=%d\n",
		ttl.String(), len(res.ExpiredListIDs), res.CurrentVersion)
	return nil
}

func startExpiredListPruner(ctx context.Context, syncSvc *sync.Service, logger *slog.Logger) {
	ttl := defaultExpiredListTTL()
	interval := 5 * time.Minute
	if raw := os.Getenv("EXPIRED_LIST_INTERVAL"); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 {
			interval = d
		}
	}

	runOnce := func() {
		pruneCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		res, err := syncSvc.PruneExpiredLists(pruneCtx, ttl)
		if err != nil {
			logger.Error("expired_list_prune_failed", "err", err)
			return
		}
		if len(res.ExpiredListIDs) > 0 {
			logger.Info("audit_lists_expired",
				"ttl", ttl.String(),
				"expired_count", len(res.ExpiredListIDs),
				"current_version", res.CurrentVersion,
			)
		}
	}

	runOnce()
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				runOnce()
			}
		}
	}()
}

func runListCLI(args []string) error {
	if len(args) == 0 || args[0] != "add-member" {
		return errors.New("usage: server list add-member [--db path] <list_id> <user_id>")
	}
	fs := flag.NewFlagSet("list add-member", flag.ContinueOnError)
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() < 2 {
		return errors.New("usage: server list add-member [--db path] <list_id> <user_id>")
	}
	listID, userID := fs.Arg(0), fs.Arg(1)
	if !store.IsValidUUID(listID) || !store.IsValidUUID(userID) {
		return errors.New("list_id and user_id must be valid UUIDs")
	}
	st, err := openStore(*dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	if _, _, err := st.AddListMember(context.Background(), listID, "", userID, true, time.Now()); err != nil {
		return err
	}
	fmt.Printf("User %s added to list %s.\n", userID, listID)
	return nil
}

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func initFCMNotifier(st *store.Store, wsHub *notify.WSHub, logger *slog.Logger) *notify.FCMNotifier {
	credFile := os.Getenv("FIREBASE_CREDENTIALS_FILE")
	if credFile == "" {
		credFile = os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
	}
	credJSON := os.Getenv("FIREBASE_CREDENTIALS_JSON")
	if credFile == "" && credJSON == "" {
		logger.Info("fcm_disabled", "reason", "no Firebase credentials configured")
		return nil
	}

	window := notify.DefaultFCMWindow
	if rawWin := os.Getenv("FCM_DEBOUNCE_WINDOW"); rawWin != "" {
		if d, err := time.ParseDuration(rawWin); err == nil && d > 0 {
			window = d
		}
	}

	sender, err := notify.NewFirebaseSender(context.Background(), credFile, credJSON)
	if err != nil {
		logger.Error("fcm_init_failed", "err", err)
		return nil
	}
	logger.Info("fcm_enabled", "debounce_window", window.String())
	return notify.NewFCMNotifier(notify.FCMNotifierConfig{
		Store:      st,
		Sender:     sender,
		WSPresence: wsHub,
		Window:     window,
		Logger:     logger,
	})
}
