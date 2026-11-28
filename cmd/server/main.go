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
	"syscall"
	"time"

	"shoplist-server/internal/api"
	"shoplist-server/internal/notify"
	"shoplist-server/internal/recipes"
	"shoplist-server/internal/store"
	"shoplist-server/internal/sync"
)

var Version = "0.0.1"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 && (args[0] == "version" || args[0] == "--version" || args[0] == "-v") {
		fmt.Printf("shoplist-server %s\n", Version)
		return nil
	}
	if len(args) > 0 && args[0] == "invite" {
		return runInviteCLI(args[1:])
	}
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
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
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create db dir: %w", err)
			}
		}
	}
	return store.Open(dbPath)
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
		Logger: logger,
	})
	defer wsHub.Close()

	syncSvc := sync.NewService(st, wsHub)

	if fcmNotifier := initFCMNotifier(st, wsHub, logger); fcmNotifier != nil {
		defer fcmNotifier.Close()
		syncSvc.AddObserver(fcmNotifier)
	}

	recipeHandler := api.NewRecipeHandler(recipes.NewFetcher(), syncSvc)

	router := api.NewRouter(api.RouterDeps{
		Store:       st,
		SyncService: syncSvc,
		Logger:      logger,
		WSHandler: func(w http.ResponseWriter, r *http.Request) {
			auth, _ := api.AuthFromContext(r.Context())
			wsHub.ServeConn(w, r, auth.User.ID, auth.Device.ID)
		},
		RecipeImport:    recipeHandler.ImportRecipe,
		ItemsFromRecipe: recipeHandler.AddItemsFromRecipe,
	})

	srv := &http.Server{
		Addr:              *addr,
		Handler:           router,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("server_starting", "addr", *addr, "db", *dbPath)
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
		role := fs.String("role", "", "Role for new_user: admin or member (defaults to admin if no users exist, else member)")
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
