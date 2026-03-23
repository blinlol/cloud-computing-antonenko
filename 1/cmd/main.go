package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "github.com/lib/pq"
)

type config struct {
	httpPort       int
	dbHost         string
	dbPort         int
	dbUser         string
	dbPassword     string
	dbName         string
	dbSSLMode      string
	dbMaxRetries   int
	dbRetryDelayMS int
}

func parseConfig() config {
	var cfg config

	flag.IntVar(&cfg.httpPort, "http-port", 8080, "HTTP server port")
	flag.StringVar(&cfg.dbHost, "db-host", "127.0.0.1", "PostgreSQL host")
	flag.IntVar(&cfg.dbPort, "db-port", 5432, "PostgreSQL port")
	flag.StringVar(&cfg.dbUser, "db-user", "postgres", "PostgreSQL user")
	flag.StringVar(&cfg.dbPassword, "db-password", "postgres", "PostgreSQL password")
	flag.StringVar(&cfg.dbName, "db-name", "postgres", "PostgreSQL database name")
	flag.StringVar(&cfg.dbSSLMode, "db-sslmode", "disable", "PostgreSQL sslmode")
	flag.IntVar(&cfg.dbMaxRetries, "db-max-retries", 30, "Maximum number of PostgreSQL connection retries")
	flag.IntVar(&cfg.dbRetryDelayMS, "db-retry-delay-ms", 1000, "Delay between PostgreSQL connection retries in milliseconds")

	flag.Parse()
	return cfg
}

func (cfg config) dsn() string {
	return fmt.Sprintf(
		"host=%s port=%d user=%s password=%s dbname=%s sslmode=%s",
		cfg.dbHost,
		cfg.dbPort,
		cfg.dbUser,
		cfg.dbPassword,
		cfg.dbName,
		cfg.dbSSLMode,
	)
}

type server struct {
	db *sql.DB
}

func (s *server) changeCounter(w http.ResponseWriter, r *http.Request, delta int) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var value int64
	err := s.db.QueryRowContext(
		r.Context(),
		"UPDATE counter SET value = value + $1 WHERE id = 1 RETURNING value",
		delta,
	).Scan(&value)
	if err != nil {
		http.Error(w, "failed to update counter", http.StatusInternalServerError)
		log.Printf("counter update failed: %v", err)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int64{"value": value})
}

func connectWithRetry(ctx context.Context, dsn string, retries int, delay time.Duration) (*sql.DB, error) {
	if retries < 1 {
		retries = 1
	}

	var lastErr error
	for attempt := 1; attempt <= retries; attempt++ {
		db, err := sql.Open("postgres", dsn)
		if err == nil {
			pingCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			err = db.PingContext(pingCtx)
			cancel()
			if err == nil {
				return db, nil
			}
			_ = db.Close()
		}

		lastErr = err
		log.Printf("waiting for PostgreSQL (%d/%d): %v", attempt, retries, lastErr)

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}

	return nil, fmt.Errorf("could not connect to PostgreSQL after %d attempts: %w", retries, lastErr)
}

func main() {
	cfg := parseConfig()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := connectWithRetry(ctx, cfg.dsn(), cfg.dbMaxRetries, time.Duration(cfg.dbRetryDelayMS)*time.Millisecond)
	if err != nil {
		log.Fatalf("database connection failed: %v", err)
	}
	defer func() {
		_ = db.Close()
	}()

	s := &server{db: db}
	mux := http.NewServeMux()
	mux.HandleFunc("/inc", func(w http.ResponseWriter, r *http.Request) {
		s.changeCounter(w, r, 1)
	})
	mux.HandleFunc("/dec", func(w http.ResponseWriter, r *http.Request) {
		s.changeCounter(w, r, -1)
	})

	httpServer := &http.Server{
		Addr:    fmt.Sprintf(":%d", cfg.httpPort),
		Handler: mux,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	}()

	log.Printf("API server started on :%d", cfg.httpPort)
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("HTTP server error: %v", err)
	}
}
