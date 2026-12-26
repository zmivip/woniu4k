package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestPlaybackBridgeFromEnvMainPath(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	keyFile := filepath.Join(t.TempDir(), "member-auth.key")
	if err := os.WriteFile(keyFile, key, 0o600); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var gotMember, gotProvider, gotAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotMember, gotProvider, gotAuth = r.URL.Query().Get("member"), r.URL.Query().Get("provider"), r.Header.Get("Authorization")
		mu.Unlock()
		if r.URL.Path != "/internal/member/authorize" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("member") == "server-error" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"allowed": r.URL.Query().Get("member") == "alice"})
	}))
	defer server.Close()
	t.Setenv("MEMBER_AUTH_URL", server.URL+"/internal/member/authorize")
	t.Setenv("MEMBER_AUTH_KEY_FILE", keyFile)

	allowed, err := playbackBridgeFromEnv("115")
	if err != nil {
		t.Fatalf("playbackBridgeFromEnv: %v", err)
	}
	if !allowed(t.Context(), "alice") {
		t.Fatal("active member rejected")
	}
	mu.Lock()
	if gotMember != "alice" || gotProvider != "115" || gotAuth != "Bearer "+hex.EncodeToString(key) {
		t.Fatalf("bridge request member=%q provider=%q auth=%q", gotMember, gotProvider, gotAuth)
	}
	mu.Unlock()
	if allowed(t.Context(), "bob") {
		t.Fatal("rejected member allowed")
	}
	if allowed(t.Context(), "server-error") {
		t.Fatal("bridge server error allowed")
	}
	// Invalid and reserved names are rejected before any HTTP call.
	for _, name := range []string{"", "a", "__ME__", "default", "../x"} {
		if allowed(t.Context(), name) {
			t.Fatalf("invalid member %q allowed", name)
		}
	}
}

func TestPlaybackBridgeFromEnvConfigValidation(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "short.key")
	if err := os.WriteFile(keyFile, []byte("too-short"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEMBER_AUTH_KEY_FILE", keyFile)
	for _, raw := range []string{
		"",
		"https://127.0.0.1:9/internal/member/authorize",
		"http://localhost:9/internal/member/authorize",
		"http://127.0.0.1:9/other",
		"http://user@127.0.0.1:9/internal/member/authorize",
		"http://127.0.0.1:9/internal/member/authorize?x=1",
	} {
		t.Setenv("MEMBER_AUTH_URL", raw)
		if _, err := playbackBridgeFromEnv("115"); err == nil {
			t.Errorf("accepted invalid MEMBER_AUTH_URL %q", raw)
		}
	}
	longKey := filepath.Join(t.TempDir(), "long.key")
	if err := os.WriteFile(longKey, make([]byte, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEMBER_AUTH_KEY_FILE", longKey)
	t.Setenv("MEMBER_AUTH_URL", "http://127.0.0.1:9/internal/member/authorize")
	if _, err := playbackBridgeFromEnv("115"); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}

func TestBridgeMemberGate(t *testing.T) {
	gate := bridgeMemberGate(func(_ context.Context, member string) bool {
		return member == "alice"
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(204)
	}))
	cases := []struct {
		query string
		want  int
	}{
		{"u=alice", 204},
		{"u=bob", 403},
		{"", 403},
		{"u=alice&u=bob", 403},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		gate.ServeHTTP(w, httptest.NewRequest("GET", "/s?"+tc.query, nil))
		if w.Code != tc.want {
			t.Errorf("query %q status=%d, want %d", tc.query, w.Code, tc.want)
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("query %q missing no-store", tc.query)
		}
	}
}

func TestMemberGateSQLite(t *testing.T) {
	db := openTestSQLite(t)
	for _, stmt := range []string{
		"CREATE TABLE users(name TEXT PRIMARY KEY, status TEXT NOT NULL)",
		"INSERT INTO users(name, status) VALUES('alice','active'),('bob','disabled')",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	gate := memberGate(db, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(204)
	}))
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"u=alice", 204},
		{"u=bob", 403},
		{"u=carol", 403},
		{"", 403},
	} {
		w := httptest.NewRecorder()
		gate.ServeHTTP(w, httptest.NewRequest("GET", "/s?"+tc.query, nil))
		if w.Code != tc.want {
			t.Errorf("query %q status=%d, want %d", tc.query, w.Code, tc.want)
		}
	}
}
