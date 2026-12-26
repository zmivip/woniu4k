package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func openTestSQLite(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { closeQuietly(db) })
	if err := db.Ping(); err != nil {
		t.Fatal(err)
	}
	return db
}

func testKey() []byte {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	return key
}

func TestPortalSession(t *testing.T) {
	key := testKey()
	now := time.Now()
	token := makePortalSession(key, 42, now.Add(time.Hour))
	id, ok := parsePortalSession(key, token, now)
	if !ok || id != 42 {
		t.Fatalf("parsePortalSession = %d, %v", id, ok)
	}
	if _, ok := parsePortalSession(key, makePortalSession(key, 42, now.Add(-time.Second)), now); ok {
		t.Fatal("expired session accepted")
	}
	if _, ok := parsePortalSession(testKey2(), token, now); ok {
		t.Fatal("session accepted with wrong key")
	}
	tampered := token[:len(token)-1] + "0"
	if tampered == token {
		tampered = token[:len(token)-1] + "1"
	}
	if _, ok := parsePortalSession(key, tampered, now); ok {
		t.Fatal("tampered session accepted")
	}
	for _, bad := range []string{"", "abc", "a.b", token + "x", "."} {
		if _, ok := parsePortalSession(key, bad, now); ok {
			t.Fatalf("malformed session %q accepted", bad)
		}
	}
	if _, ok := parsePortalSession(nil, token, now); ok {
		t.Fatal("session accepted without key")
	}
}

func testKey2() []byte {
	key := testKey()
	key[0]++
	return key
}

func TestRegistrationAndPortalLogin(t *testing.T) {
	db := openTestSQLite(t)
	if _, err := db.Exec(`CREATE TABLE users(
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT UNIQUE NOT NULL,
		salt TEXT NOT NULL,
		pw TEXT NOT NULL,
		role TEXT NOT NULL,
		status TEXT NOT NULL,
		qq TEXT,
		created REAL)`); err != nil {
		t.Fatal(err)
	}
	key := testKey()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	reg := registration(db, key, next)

	w := httptest.NewRecorder()
	reg.ServeHTTP(w, httptest.NewRequest("GET", "/other", nil))
	if w.Code != 204 {
		t.Fatalf("passthrough status = %d", w.Code)
	}

	post := func(h http.Handler, path string, values url.Values) *httptest.ResponseRecorder {
		req := httptest.NewRequest("POST", path, strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	// Weak passwords and invalid names are rejected.
	for _, values := range []url.Values{
		{"name": {"ab"}, "pw": {"123"}},
		{"name": {"a"}, "pw": {"123456"}},
		{"name": {"alice"}, "pw": {"12345"}},
		{"name": {"alice!"}, "pw": {"123456"}},
	} {
		w := post(reg, "/register", values)
		if w.Code != 400 {
			t.Errorf("invalid registration %v status=%d, want 400", values, w.Code)
		}
	}
	w = post(reg, "/register", url.Values{"name": {"alice"}, "pw": {"secret1"}, "qq": {"123"}})
	if w.Code != 302 || w.Header().Get("Location") != "/dashboard" {
		t.Fatalf("register status=%d location=%q body=%s", w.Code, w.Header().Get("Location"), w.Body.String())
	}
	sid := w.Result().Cookies()
	if len(sid) != 1 || sid[0].Name != "sid" || !sid[0].HttpOnly || sid[0].Value == "" {
		t.Fatalf("registration cookie = %+v", sid)
	}
	w = post(reg, "/register", url.Values{"name": {"alice"}, "pw": {"secret1"}})
	if w.Code != 409 {
		t.Fatalf("duplicate registration status=%d, want 409", w.Code)
	}

	// The registered credentials work against the portal login flow.
	portal := newPortal(db, key)
	w = httptest.NewRecorder()
	portal.ServeHTTP(w, httptest.NewRequest("GET", "/login", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "<form") {
		t.Fatalf("login page status=%d body=%s", w.Code, w.Body.String())
	}
	w = post(portal, "/login", url.Values{"name": {"alice"}, "pw": {"wrong"}})
	if w.Code != 401 {
		t.Fatalf("wrong password status=%d, want 401", w.Code)
	}
	w = post(portal, "/login", url.Values{"name": {"alice"}, "pw": {"secret1"}})
	if w.Code != 302 {
		t.Fatalf("login status=%d body=%s", w.Code, w.Body.String())
	}
	var session *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == "sid" {
			session = c
		}
	}
	if session == nil {
		t.Fatal("login did not set sid cookie")
	}
	req := httptest.NewRequest("GET", "/dashboard", nil)
	req.AddCookie(session)
	w = httptest.NewRecorder()
	portal.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "alice") {
		t.Fatalf("dashboard status=%d body=%s", w.Code, w.Body.String())
	}
	// Without a session the portal redirects to login.
	w = httptest.NewRecorder()
	portal.ServeHTTP(w, httptest.NewRequest("GET", "/dashboard", nil))
	if w.Code != 302 || w.Header().Get("Location") != "/login" {
		t.Fatalf("anonymous dashboard status=%d location=%q", w.Code, w.Header().Get("Location"))
	}
	// A disabled member loses access even with a valid session.
	if _, err := db.Exec("UPDATE users SET status='disabled' WHERE name='alice'"); err != nil {
		t.Fatal(err)
	}
	req = httptest.NewRequest("GET", "/dashboard", nil)
	req.AddCookie(session)
	w = httptest.NewRecorder()
	portal.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatalf("disabled dashboard status=%d, want 403", w.Code)
	}
}

func TestCookieBindingFlow(t *testing.T) {
	db := openTestSQLite(t)
	for _, stmt := range []string{
		"CREATE TABLE users(id INTEGER PRIMARY KEY, name TEXT, status TEXT)",
		"INSERT INTO users(id, name, status) VALUES(1, 'alice', 'active'), (2, 'bob', 'disabled')",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	key, cookieKey := testKey(), testKey2()
	dir := t.TempDir()
	accept := false
	validateCalls := 0
	validate := func(cookie string) bool {
		validateCalls++
		return accept && strings.Contains(cookie, "UID=")
	}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h := cookieRoutes(db, key, dir, cookieKey, validate, next)

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/bind/cookie", nil))
	if w.Code != 302 || w.Header().Get("Location") != "/login" {
		t.Fatalf("anonymous bind status=%d location=%q", w.Code, w.Header().Get("Location"))
	}

	bobCookie := &http.Cookie{Name: "sid", Value: makePortalSession(key, 2, time.Now().Add(time.Hour))}
	req := httptest.NewRequest("GET", "/bind/cookie", nil)
	req.AddCookie(bobCookie)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatalf("disabled member bind status=%d, want 403", w.Code)
	}

	aliceCookie := &http.Cookie{Name: "sid", Value: makePortalSession(key, 1, time.Now().Add(time.Hour))}
	req = httptest.NewRequest("GET", "/bind/cookie", nil)
	req.AddCookie(aliceCookie)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("bind form status=%d body=%s", w.Code, w.Body.String())
	}
	match := regexp.MustCompile(`name=csrf value="([0-9a-f]+)"`).FindStringSubmatch(w.Body.String())
	if len(match) != 2 {
		t.Fatalf("csrf missing from form: %s", w.Body.String())
	}
	csrf := match[1]

	post := func(csrf, cookie string) *httptest.ResponseRecorder {
		form := url.Values{"csrf": {csrf}, "cookie": {cookie}}
		req := httptest.NewRequest("POST", "/bind/cookie", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(aliceCookie)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	// Bad CSRF is rejected before validation.
	w = post("deadbeef", "UID=1; CID=2; SEID=3")
	if w.Code != 403 || validateCalls != 0 {
		t.Fatalf("bad csrf status=%d validateCalls=%d", w.Code, validateCalls)
	}
	// Failed provider validation must not create a binding file.
	w = post(csrf, "UID=1; CID=2; SEID=3")
	if w.Code != 400 || validateCalls != 1 {
		t.Fatalf("rejected cookie status=%d validateCalls=%d", w.Code, validateCalls)
	}
	if _, err := os.Stat(filepath.Join(dir, "alice.ck.enc")); err == nil {
		t.Fatal("rejected cookie wrote a binding")
	}
	// Valid binding persists the encrypted cookie.
	accept = true
	w = post(csrf, "UID=1; CID=2; SEID=3")
	if w.Code != 302 || w.Header().Get("Location") != "/dashboard?bound=115" {
		t.Fatalf("bind status=%d location=%q body=%s", w.Code, w.Header().Get("Location"), w.Body.String())
	}
	plain, err := decodeCookie(cookieKey, mustReadFile(t, filepath.Join(dir, "alice.ck.enc")))
	if err != nil || string(plain) != "UID=1; CID=2; SEID=3" {
		t.Fatalf("stored cookie = %q, err=%v", plain, err)
	}
	// Unrelated paths pass through.
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/other", nil))
	if w.Code != 204 {
		t.Fatalf("passthrough status=%d", w.Code)
	}
}

func TestPortalAdminRoutes(t *testing.T) {
	db := openTestSQLite(t)
	for _, stmt := range []string{
		"CREATE TABLE users(id INTEGER PRIMARY KEY, name TEXT, status TEXT, role TEXT)",
		"INSERT INTO users(id, name, status, role) VALUES(1, 'root', 'active', 'admin'), (2, 'alice', 'active', 'user')",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	key := testKey()
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })
	h := portalRoutes(db, key, next)
	admin := &http.Cookie{Name: "sid", Value: makePortalSession(key, 1, time.Now().Add(time.Hour))}
	user := &http.Cookie{Name: "sid", Value: makePortalSession(key, 2, time.Now().Add(time.Hour))}

	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/admin", nil))
	if w.Code != 302 {
		t.Fatalf("anonymous admin status=%d", w.Code)
	}
	req := httptest.NewRequest("GET", "/admin", nil)
	req.AddCookie(user)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatalf("non-admin admin status=%d", w.Code)
	}
	req = httptest.NewRequest("GET", "/admin", nil)
	req.AddCookie(admin)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "alice") {
		t.Fatalf("admin page status=%d body=%s", w.Code, w.Body.String())
	}
	req = httptest.NewRequest("GET", "/logout", nil)
	w = httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 302 || w.Header().Get("Location") != "/login" {
		t.Fatalf("logout status=%d location=%q", w.Code, w.Header().Get("Location"))
	}
	w = httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/other", nil))
	if w.Code != 204 {
		t.Fatalf("passthrough status=%d", w.Code)
	}
}
