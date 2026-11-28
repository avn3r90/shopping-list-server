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
	"strings"
	"syscall"
	"time"

	"shoplist-server/internal/api"
	"shoplist-server/internal/notify"
	"shoplist-server/internal/recipes"
	"shoplist-server/internal/store"
	"shoplist-server/internal/sync"
)

var Version = "0.0.2"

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
	return store.Open(dbPath)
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

func runServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	addr := fs.String("addr", envOrDefault("LISTEN_ADDR", ":8080"), "HTTP listen address")
	dbPath := fs.String("db", defaultDBPath(), "SQLite database path")
	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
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
		return errors.New("usage: server device <list|revoke> [flags]")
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

	default:
		return fmt.Errorf("unknown device subcommand %q", sub)
	}
}

func runUserCLI(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: server user <list|disable> [flags]")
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

	default:
		return fmt.Errorf("unknown user subcommand %q", sub)
	}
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
	if err := st.AddListMember(context.Background(), listID, "", userID, true, time.Now()); err != nil {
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
