package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"bookshelf/internal/config"
	"bookshelf/internal/db"
	"bookshelf/internal/mailer"
	"bookshelf/internal/web"
)

func main() {
	cfg := config.Load()

	store, err := db.Open(cfg.DataDir)
	if err != nil {
		log.Fatalf("open db: %v", err)
	}
	defer store.Close()

	m := mailer.New(cfg)
	srv, err := web.NewServer(cfg, store, m)
	if err != nil {
		log.Fatalf("init server: %v", err)
	}

	httpServer := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           srv,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Periodic cleanup of expired sessions & transfer codes
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for range ticker.C {
			store.CleanupExpired()
		}
	}()

	go func() {
		log.Printf("Bookshelf listening on :%s (data=%s, smtp=%v)", cfg.Port, cfg.DataDir, cfg.SMTPConfigured())
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("listen: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(ctx)
	log.Println("Bookshelf stopped.")
}
