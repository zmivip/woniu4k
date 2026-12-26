package main

import (
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"log"
	_ "modernc.org/sqlite"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	mode := os.Getenv("SERVICE_MODE")
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:19200"
	}
	key, err := os.ReadFile(os.Getenv("KEY_FILE"))
	if err != nil || len(key) < 16 {
		log.Fatal("valid KEY_FILE required")
	}
	var handler http.Handler
	switch mode {
	case "front":
		upstream, public := os.Getenv("EMBY_UPSTREAM"), os.Getenv("PUBLIC_STREAM_BASE")
		if upstream == "" || public == "" {
			log.Fatal("upstream and public stream base required")
		}
		handler = newFrontWithPlaybackTTL(upstream, public, key, 10*time.Second, localStreamResolver(public, os.Getenv("P115_LOCAL_URL"), os.Getenv("GY_LOCAL_URL")))
	case "p115":
		dir := os.Getenv("COOKIE_DIR")
		if dir == "" {
			log.Fatal("COOKIE_DIR required")
		}
		cookieKey, e := os.ReadFile(os.Getenv("COOKIE_KEY_FILE"))
		if e != nil || len(cookieKey) < 16 {
			log.Fatal("COOKIE_KEY_FILE required")
		}
		client := legacyShareHTTPClient()
		keepLegacy115Warm(client, legacy115API)
		handler = newP115(key, newLegacyShareResolver(cookieKey, dir, legacy115API, client))
		gate, err := playbackBridgeFromEnv("115")
		if err != nil {
			log.Fatal(err)
		}
		handler = bridgeMemberGate(gate, handler)
	case "gy":
		gate, err := playbackBridgeFromEnv("guangya")
		if err != nil {
			log.Fatal(err)
		}
		g := newGY(nil, os.Getenv("GY_DIR"), &http.Client{Timeout: 90 * time.Second}).(*gyBackend)
		g.memberAuth = gate
		handler = g
	case "portal":
		path := os.Getenv("PORTAL_DB")
		if path == "" {
			log.Fatal("PORTAL_DB required")
		}
		db, e := sql.Open("sqlite", path)
		if e != nil {
			log.Fatal("database unavailable")
		}
		defer closeQuietly(db)
		db.SetMaxOpenConns(1)
		if db.Ping() != nil {
			log.Fatal("database unavailable")
		}
		handler = registration(db, key, portalRoutes(db, key, newPortal(db, key)))
		cookieKey, e := os.ReadFile(os.Getenv("COOKIE_KEY_FILE"))
		if e != nil || len(cookieKey) == 0 {
			log.Fatal("COOKIE_KEY_FILE required")
		}
		handler = cookieRoutes(db, key, os.Getenv("COOKIE_DIR"), cookieKey, validate115Cookie, handler)
	default:
		log.Fatal("SERVICE_MODE must be front, p115 or portal")
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	mux.HandleFunc("/stats", statsHandler())
	mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Forwarded-Proto") == "https" && (r.RemoteAddr[:min(len(r.RemoteAddr), 10)] == "127.0.0.1:") {
			r.TLS = &tls.ConnectionState{}
		}
		handler.ServeHTTP(w, r)
	}))
	server := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 65536}
	done := make(chan os.Signal, 1)
	signal.Notify(done, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-done
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		logErr("shutdown http server", server.Shutdown(ctx))
	}()
	log.Printf("service=%s listening=%s", mode, addr)
	if e := server.ListenAndServe(); e != nil && !errors.Is(e, http.ErrServerClosed) {
		log.Fatal("listener failed")
	}
}
