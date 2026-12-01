package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"haystack-store/internal/api"
	"haystack-store/internal/volume"
)

func envOrDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func main() {
	port := envOrDefault("PORT", "8080")
	dataDir := envOrDefault("DATA_DIR", "/data")

	// Rebuild the in-memory offset map from vol_0.dat before accepting HTTP traffic
	st, err := volume.Open(dataDir)
	if err != nil {
		log.Fatalf("failed to open volume store at %s: %v", dataDir, err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			log.Printf("error closing volume store: %v", err)
		}
	}()

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           api.NewRouter(st),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		log.Printf("haystack store listening on :%s (data_dir=%s)", port, dataDir)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http server error: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop

	log.Println("shutting down store gracefully...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(ctx)
}