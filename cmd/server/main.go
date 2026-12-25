package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"northfork-golden-record/internal/api"
	"northfork-golden-record/internal/store"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("exit", "reason", err.Error())
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	keys, err := api.ParseKeys(keyConfig())
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, os.Getenv("DATABASE_URL"))
	if err != nil {
		return err
	}
	defer st.Close()
	for attempt := 1; ; attempt++ { // the database may still be starting
		if err = st.Migrate(ctx); err == nil {
			break
		}
		if attempt == 10 {
			return errors.New("database migration failed after 10 attempts")
		}
		log.Warn("database not ready", "attempt", attempt)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(attempt) * time.Second):
		}
	}
	bypass, err := st.BypassesRLS(ctx)
	if err != nil {
		return errors.New("could not check database role")
	}
	if bypass {
		log.Warn("database role bypasses row-level security; use a non-superuser role")
	}

	srv := api.New(st, keys, log)
	if os.Getenv("SMS_EXPORT_ENABLED") == "true" {
		secret := os.Getenv("EXPORT_TOKEN_SECRET")
		if len(secret) < 24 {
			return errors.New("SMS_EXPORT_ENABLED needs EXPORT_TOKEN_SECRET of 24+ characters")
		}
		srv.EnableSMSExport(secret)
	}
	srv.PublishStatus(os.Getenv("PUBLIC_STATUS_TENANT"))
	if tenant := os.Getenv("SEED_TENANT"); tenant != "" {
		if err := seed(ctx, srv, tenant, os.Getenv("SEED_DIR")); err != nil {
			return err
		}
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	hs := &http.Server{Addr: ":" + port, Handler: srv.Handler(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = hs.Shutdown(c)
	}()
	log.Info("listening", "port", port)
	if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// keyConfig returns API_KEYS or, for hosts that generate one secret per variable,
// builds the same format for two demo tenants.
func keyConfig() string {
	if v := os.Getenv("API_KEYS"); v != "" {
		return v
	}
	keys := "northfork:admin:" + os.Getenv("ADMIN_KEY") + ",northfork:agent:" + os.Getenv("AGENT_KEY") +
		",other-aco:admin:" + os.Getenv("OTHER_TENANT_KEY")
	if k := os.Getenv("EXPORT_KEY"); k != "" {
		keys += ",northfork:export:" + k
	}
	return keys
}

// seed loads the bundled synthetic exports. Every restart replays them, which is a no-op.
func seed(ctx context.Context, srv *api.Server, tenant, dir string) error {
	if dir == "" {
		dir = "data"
	}
	for _, f := range []struct{ name, kind string }{
		{"members_page_1.json", "members"}, {"members_page_2.json", "members"}, {"members_page_3.json", "members"}, {"recent_claims.json", "claims"},
	} {
		body, err := os.ReadFile(filepath.Join(dir, f.name))
		if err != nil {
			return errors.New("seed file missing: " + f.name)
		}
		if _, err := srv.IngestPage(ctx, tenant, "veridian", f.kind, body); err != nil {
			return errors.New("seed failed: " + f.name)
		}
	}
	return nil
}
