package app

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func testMemberCenter(t *testing.T) *memberCenter {
	t.Helper()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "cookie.key")
	if err := os.WriteFile(keyPath, []byte("0123456789abcdef0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MEMBER_PORTAL_DATA", filepath.Join(dir, "member"))
	t.Setenv("MEMBER_COOKIE_DIR", filepath.Join(dir, "cookies"))
	t.Setenv("MEMBER_GY_DIR", filepath.Join(dir, "gy"))
	t.Setenv("MEMBER_COOKIE_KEY_FILE", keyPath)
	return memberFromEnv()
}

func callMember(t *testing.T, fn func(http.ResponseWriter, *http.Request), method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var r *http.Request
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = httptest.NewRequest(method, target, bytes.NewReader(raw))
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	r.Header.Set("Content-Type", "application/json")
	r.RemoteAddr = "127.0.0.1:12345"
	w := httptest.NewRecorder()
	fn(w, r)
	return w
}

func memberUser(t *testing.T, a *App, name string) User {
	t.Helper()
	var u User
	if e := a.db.QueryRow("SELECT id,name,hash,admin,first_admin,max_devices FROM users WHERE name=?", name).Scan(&u.ID, &u.Name, &u.Hash, &u.Admin, &u.First, &u.Max); e != nil {
		t.Fatalf("user %s: %v", name, e)
	}
	return u
}

func createMemberUser(t *testing.T, a *App, name, password string) User {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(password), 10)
	if err != nil {
		t.Fatal(err)
	}
	uid := "u-" + name
	if _, e := a.db.Exec("INSERT INTO users(id,name,hash,admin,first_admin,max_devices) VALUES(?,?,?,0,0,2)", uid, name, string(h)); e != nil {
		t.Fatalf("create user %s: %v", name, e)
	}
	return memberUser(t, a, name)
}

func writeMemberBinding(t *testing.T, m *memberCenter, member string, providers ...string) {
	t.Helper()
	rec := bindingRecord{Member: member, Providers: map[string]bindingProvider{}}
	for _, p := range providers {
		rec.Providers[p] = bindingProvider{BoundAt: time.Now().Unix()}
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicPrivateFile(m.bindingPath(member), raw); err != nil {
		t.Fatal(err)
	}
}

func writeMember115Credential(t *testing.T, m *memberCenter, member, cookie string) {
	t.Helper()
	enc, err := encode115Cookie(m.cookieKey, cookie)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicPrivateFile(m.cookie115Path(member), enc); err != nil {
		t.Fatal(err)
	}
}

func writeMemberGYCredential(t *testing.T, m *memberCenter, member string) {
	t.Helper()
	body := `{"generation":"1","state":{"client_id":"test","token_endpoint":"https://example.invalid/token"},"tokens":{"access_token":"tok-1","refresh_token":"ref-1"}}`
	if err := atomicPrivateFile(m.gyCredentialPath(member), []byte(body)); err != nil {
		t.Fatal(err)
	}
}

func TestReadBindingAcceptsFloatBoundAt(t *testing.T) {
	m := testMemberCenter(t)
	dir := filepath.Join(m.dataDir, "bindings")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	raw := `{"member":"alice","providers":{"115":{"bound_at":1798172029.1704006,"account":"cookie"},"guangya":{"bound_at":1798171464,"account":"qr"}}}`
	if err := os.WriteFile(filepath.Join(dir, "alice.json"), []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	rec, err := m.readBinding("alice")
	if err != nil {
		t.Fatalf("readBinding rejected float bound_at: %v", err)
	}
	if rec.Providers["115"].BoundAt != 1798172029 || rec.Providers["guangya"].BoundAt != 1798171464 {
		t.Fatalf("bound_at parsed wrong: %+v", rec.Providers)
	}
}

func TestMemberCookieCryptoRoundTrip(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	cookie := "UID=123; CID=abc; SEID=def"
	enc, err := encode115Cookie(key, cookie)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := decode115Cookie(key, enc)
	if err != nil || dec != cookie {
		t.Fatalf("roundtrip failed: %q %v", dec, err)
	}
	if wrong, _ := decode115Cookie([]byte("another-key-0123456789abcdef0000"), enc); wrong == cookie {
		t.Fatal("wrong key decrypted cookie")
	}
	raw, err := base64.StdEncoding.DecodeString(string(enc))
	if err != nil || len(raw) < 9 {
		t.Fatalf("invalid encoding: %v %d", err, len(raw))
	}
	// Independent check of the nonce/XOR contract shared with go-playback.
	if got := string(memberCookieXOR(key, raw[:8], raw[8:])); got != cookie {
		t.Fatalf("xor contract mismatch: %q", got)
	}
	for _, bad := range []string{"", "UID=1; CID=2", "UID=1; CID=2; SEID=3\r\nX: y", "UID=; CID=2; SEID=3"} {
		if validate115CookieFormat(bad) == nil {
			t.Fatalf("accepted invalid cookie %q", bad)
		}
	}
	if validate115CookieFormat(cookie) != nil {
		t.Fatal("rejected valid cookie")
	}
}

func TestMemberPlaybackCredentialsAndDisable(t *testing.T) {
	a := testApp(t)
	a.member = testMemberCenter(t)
	p := testPlaybackFront(t, "")
	p.memberDataDir = a.member.dataDir
	p.cookieDir = a.member.cookieDir
	p.gyUsersDir = a.member.gyDir
	a.playFront = p

	alice := createMemberUser(t, a, "alice", "secret12345")
	writeMemberBinding(t, a.member, "alice", "115", "guangya")
	writeMember115Credential(t, a.member, "alice", "UID=1; CID=2; SEID=3")
	writeMemberGYCredential(t, a.member, "alice")

	if !p.authorizeMember(a, "alice", "115") || !p.authorizeMember(a, "alice", "guangya") {
		t.Fatal("bound member not authorized")
	}
	if _, err := os.Stat(a.member.cookie115Path("alice")); err != nil {
		t.Fatalf("cookie file missing: %v", err)
	}
	if st, err := os.Lstat(a.member.cookie115Path("alice")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("cookie file mode: %v %v", st, err)
	}

	// Disabled accounts are blocked everywhere: login, token auth, playback
	// authorization and library visibility.
	if err := a.setMemberDisabled(alice.ID, true); err != nil {
		t.Fatal(err)
	}
	if reason := a.memberBlocked(alice); reason != "账号已被禁用" {
		t.Fatalf("blocked reason=%q", reason)
	}
	if a.canPlay(alice.ID) || p.authorizeMember(a, "alice", "115") || p.authorizeMember(a, "alice", "guangya") {
		t.Fatal("disabled member still allowed to play")
	}
	if w := callMember(t, a.login, http.MethodPost, "/Users/authenticatebyname", M{"Username": "alice", "Pw": "secret12345"}); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "禁用") {
		t.Fatalf("disabled login: %d %s", w.Code, w.Body.String())
	}
	if set, restricted := a.memberAllowedLibrarySet(alice); !restricted || len(set) != 0 {
		t.Fatalf("disabled allowed=%v restricted=%v", set, restricted)
	}

	// Restoring clears the block.
	if err := a.setMemberDisabled(alice.ID, false); err != nil {
		t.Fatal(err)
	}
	if a.memberBlocked(alice) != "" || !a.canPlay(alice.ID) || !p.authorizeMember(a, "alice", "guangya") {
		t.Fatal("restored member still blocked")
	}
	w := callMember(t, a.login, http.MethodPost, "/Users/authenticatebyname", M{"Username": "alice", "Pw": "secret12345"})
	if w.Code != http.StatusOK {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	var session struct {
		AccessToken string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &session); err != nil || session.AccessToken == "" {
		t.Fatalf("missing token: %s", w.Body.String())
	}
	r := httptest.NewRequest(http.MethodGet, "/Users/me", nil)
	r.Header.Set("X-Emby-Token", session.AccessToken)
	if _, err := a.auth(r); err != nil {
		t.Fatalf("token auth failed: %v", err)
	}

	// Renaming moves credential and binding files.
	a.memberRename("alice", "alice2")
	if _, err := os.Stat(a.member.cookie115Path("alice")); !os.IsNotExist(err) {
		t.Fatal("old cookie path remained after rename")
	}
	if _, err := os.Stat(a.member.gyCredentialPath("alice2")); err != nil {
		t.Fatalf("gy credential not moved: %v", err)
	}
	rec, err := a.member.readBinding("alice2")
	if err != nil || rec.Member != "alice2" || rec.Providers["115"].BoundAt == 0 || rec.Providers["guangya"].BoundAt == 0 {
		t.Fatalf("binding not moved: %+v %v", rec, err)
	}

	// Deleting a user removes all credential files, including member portal
	// QR sessions, lock files and encrypted credential history.
	for _, p := range []string{
		filepath.Join(a.member.dataDir, "qr-115", "alice2.json"),
		filepath.Join(a.member.dataDir, "qr-guangya", "alice2.json"),
		filepath.Join(a.member.dataDir, "locks", "alice2.lock"),
		filepath.Join(a.member.dataDir, "history", "alice2", "123-abc.json"),
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(`{"encrypted":true}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	a.deleteMemberFiles("alice2")
	for _, path := range []string{a.member.bindingPath("alice2"), a.member.cookie115Path("alice2"), a.member.gyCredentialPath("alice2")} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("credential remained after delete: %s %v", path, err)
		}
	}
	for _, path := range []string{
		filepath.Join(a.member.dataDir, "qr-115", "alice2.json"),
		filepath.Join(a.member.dataDir, "qr-guangya", "alice2.json"),
		filepath.Join(a.member.dataDir, "locks", "alice2.lock"),
		filepath.Join(a.member.dataDir, "history", "alice2"),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("member portal file remained after delete: %s %v", path, err)
		}
	}
}

func TestMemberDisabledTokenRejected(t *testing.T) {
	a := testApp(t)
	a.member = testMemberCenter(t)
	bob := createMemberUser(t, a, "bob", "secret12345")
	w := callMember(t, a.login, http.MethodPost, "/Users/authenticatebyname", M{"Username": "bob", "Pw": "secret12345"})
	if w.Code != http.StatusOK {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	var session struct {
		AccessToken string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &session); err != nil || session.AccessToken == "" {
		t.Fatalf("missing token: %s", w.Body.String())
	}
	if err := a.setMemberDisabled(bob.ID, true); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/Users/me", nil)
	r.Header.Set("X-Emby-Token", session.AccessToken)
	if _, err := a.auth(r); err == nil {
		t.Fatal("disabled token still authenticated")
	}
	if w := callMember(t, a.login, http.MethodPost, "/Users/authenticatebyname", M{"Username": "bob", "Pw": "secret12345"}); w.Code != http.StatusForbidden {
		t.Fatalf("disabled login: %d %s", w.Code, w.Body.String())
	}
}

func TestPlaybackStatusAndHealth(t *testing.T) {
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.Write([]byte(`{"ok":true}`))
		case "/stats":
			w.Write([]byte(`{"P115":{"CacheHits":3,"CacheMisses":1,"HitRate":0.75}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer adapter.Close()
	a := testApp(t)
	p := testPlaybackFront(t, "")
	p.p115Local = adapter.URL
	p.gyLocal = "http://127.0.0.1:1"
	a.playFront = p
	st := a.playbackStatus(context.Background())
	if st["Enabled"] != true {
		t.Fatalf("not enabled: %v", st)
	}
	if m := st["P115"].(M); m["Configured"] != true || m["Healthy"] != true {
		t.Fatalf("p115 status: %v", m)
	} else if stats, ok := m["Stats"].(M); !ok || stats["P115"] == nil {
		t.Fatalf("p115 stats missing: %v", m)
	}
	if m := st["Guangya"].(M); m["Configured"] != true || m["Healthy"] != false {
		t.Fatalf("gy status: %v", m)
	}
	if pw, ok := st["Prewarm"].(M); !ok || pw["Concurrency"] != prewarmConcurrency || pw["Triggered"] != int64(0) {
		t.Fatalf("prewarm status: %v", st["Prewarm"])
	}
	w := httptest.NewRecorder()
	a.serve(w, httptest.NewRequest(http.MethodGet, "/health", nil))
	if body := w.Body.String(); w.Code != http.StatusOK || !strings.Contains(body, `"status":"ok"`) || strings.Contains(body, `"P115"`) || strings.Contains(body, `"MemberDataDir"`) {
		t.Fatalf("health: %d %s", w.Code, body)
	}
	a.playFront = nil
	if st := a.playbackStatus(context.Background()); st["Enabled"] != false {
		t.Fatalf("disabled status: %v", st)
	}
}

func TestStreamMediaSourceIdResolvesVersion(t *testing.T) {
	a := testApp(t)
	libID, first, second := id(), id(), id()
	if _, err := a.db.Exec("INSERT INTO libraries(id,name,path,kind) VALUES(?,?,?,?)", libID, "Movies", "/media/Movies", "movies"); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ id, path, url string }{
		{first, "/media/Movies/Film (2020) {tmdb-42}/1080p.mkv", "http://cdn.example/1080.mkv"},
		{second, "/media/Movies/Film (2020) {tmdb-42}/2160p.mkv", "http://cdn.example/2160.mkv"},
	} {
		if _, err := a.db.Exec("INSERT INTO items(id,lib,parent,name,kind,path,url,seen) VALUES(?,?,?,?,?,?,?,?)", row.id, libID, "", "Film", "Movie", row.path, row.url, "x"); err != nil {
			t.Fatal(err)
		}
	}
	x, err := a.item(first)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/Videos/"+first+"/stream?MediaSourceId="+second, nil)
	if got := a.streamItem(x, r); got.ID != second || got.URL != "http://cdn.example/2160.mkv" {
		t.Fatalf("MediaSourceId not resolved: %+v", got)
	}
	r = httptest.NewRequest(http.MethodGet, "/Videos/"+first+"/stream?MediaSourceId=unknown", nil)
	if got := a.streamItem(x, r); got.ID != first {
		t.Fatalf("unknown MediaSourceId should fall back: %+v", got)
	}
}

func TestAdminCreateUserDisabledState(t *testing.T) {
	a := testApp(t)
	call := func(body M) *httptest.ResponseRecorder {
		return callMember(t, func(w http.ResponseWriter, r *http.Request) { a.admin(w, r, User{Admin: true}, "/admin/users") }, http.MethodPost, "/admin/users", body)
	}
	if w := call(M{"Name": "disablednew", "Password": "secret12345", "MaxDevices": 2, "Disabled": true}); w.Code != http.StatusOK {
		t.Fatalf("create disabled user: %d %s", w.Code, w.Body.String())
	}
	u := memberUser(t, a, "disablednew")
	if reason := a.memberBlocked(u); reason != "账号已被禁用" {
		t.Fatalf("created disabled user not blocked: %q", reason)
	}
	if dto := a.userDTO(u); dto["Disabled"] != true || dto["Policy"].(M)["IsDisabled"] != true {
		t.Fatalf("created disabled dto=%v", dto)
	}
	if w := call(M{"Name": "activenew", "Password": "secret12345", "MaxDevices": 2}); w.Code != http.StatusOK {
		t.Fatalf("create active user: %d %s", w.Code, w.Body.String())
	}
	active := memberUser(t, a, "activenew")
	if reason := a.memberBlocked(active); reason != "" {
		t.Fatalf("active user blocked: %q", reason)
	}
	if dto := a.userDTO(active); dto["Disabled"] != false {
		t.Fatalf("active dto=%v", dto)
	}
}
