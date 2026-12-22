package main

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

func stubMemberValidators(t *testing.T, v115 func(string) error, vgy func(map[string]string, string) error) {
	t.Helper()
	old115, oldGY := validate115CookieRemote, validateGuangyaAccount
	if v115 != nil {
		validate115CookieRemote = v115
	}
	if vgy != nil {
		validateGuangyaAccount = vgy
	}
	t.Cleanup(func() {
		validate115CookieRemote = old115
		validateGuangyaAccount = oldGY
	})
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

func registerMember(t *testing.T, a *App, name string) User {
	t.Helper()
	w := callMember(t, a.memberRegister, http.MethodPost, "/member/register", M{"Name": name, "Password": "secret12345", "Qq": "10001"})
	if w.Code != http.StatusOK {
		t.Fatalf("register %s: %d %s", name, w.Code, w.Body.String())
	}
	return memberUser(t, a, name)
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

func TestMemberBindAuthorizeAndExpiry(t *testing.T) {
	a := testApp(t)
	a.member = testMemberCenter(t)
	stubMemberValidators(t, func(string) error { return nil }, func(map[string]string, string) error { return nil })
	p := testPlaybackFront(t, "")
	p.memberDataDir = a.member.dataDir
	p.cookieDir = a.member.cookieDir
	p.gyUsersDir = a.member.gyDir
	a.playFront = p

	alice := registerMember(t, a, "alice")
	if prof := a.memberProfile(alice.ID); prof.Qq != "10001" {
		t.Fatalf("profile qq=%q", prof.Qq)
	}

	// 115 cookie binding.
	w := callMember(t, func(w http.ResponseWriter, r *http.Request) { a.memberRoute(w, r, alice, "/member/bind/115/cookie") },
		http.MethodPost, "/member/bind/115/cookie", M{"Cookie": "UID=1; CID=2; SEID=3"})
	if w.Code != http.StatusOK {
		t.Fatalf("bind 115: %d %s", w.Code, w.Body.String())
	}
	enc, err := os.ReadFile(a.member.cookie115Path("alice"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := decode115Cookie(a.member.cookieKey, enc); err != nil || got != "UID=1; CID=2; SEID=3" {
		t.Fatalf("stored cookie mismatch: %q %v", got, err)
	}
	if st, err := os.Lstat(a.member.cookie115Path("alice")); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("cookie file mode: %v %v", st, err)
	}
	if !p.authorizeMember(a, "alice", "115") {
		t.Fatal("115 binding not authorized")
	}
	if p.authorizeMember(a, "alice", "guangya") {
		t.Fatal("unbound provider authorized")
	}

	// Guangya credential binding.
	record := M{
		"state":  M{"token_endpoint": gyTokenEndpoint, "headers": M{"x-device-name": "PC-Test"}},
		"tokens": M{"access_token": "tok-1", "refresh_token": "ref-1"},
	}
	w = callMember(t, func(w http.ResponseWriter, r *http.Request) { a.memberRoute(w, r, alice, "/member/bind/guangya/credential") },
		http.MethodPost, "/member/bind/guangya/credential", M{"Record": record})
	if w.Code != http.StatusOK {
		t.Fatalf("bind guangya: %d %s", w.Code, w.Body.String())
	}
	raw, err := os.ReadFile(filepath.Join(a.member.gyDir, "users", "alice.json"))
	if err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Generation string `json:"generation"`
		State      struct {
			ClientID      string            `json:"client_id"`
			TokenEndpoint string            `json:"token_endpoint"`
			Headers       map[string]string `json:"headers"`
		} `json:"state"`
		Tokens map[string]string `json:"tokens"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	if stored.Generation == "" || stored.State.ClientID != gyClient || stored.State.TokenEndpoint != gyTokenEndpoint || stored.Tokens["access_token"] != "tok-1" || stored.Tokens["refresh_token"] != "ref-1" {
		t.Fatalf("unexpected gy credential: %s", raw)
	}
	if stored.State.Headers["X-Device-Name"] != "PC-Test" {
		t.Fatalf("supplied header not preserved: %v", stored.State.Headers)
	}
	if !p.authorizeMember(a, "alice", "guangya") {
		t.Fatal("guangya binding not authorized")
	}

	// Profile reports metadata only.
	w = callMember(t, func(w http.ResponseWriter, r *http.Request) { a.memberRoute(w, r, alice, "/member/profile") }, http.MethodGet, "/member/profile", nil)
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "tok-1") || strings.Contains(w.Body.String(), "UID=1") {
		t.Fatalf("profile leaked credential: %d %s", w.Code, w.Body.String())
	}

	// Unbind 115 removes credential and provider, keeps guangya.
	w = callMember(t, func(w http.ResponseWriter, r *http.Request) { a.memberRoute(w, r, alice, "/member/unbind") }, http.MethodPost, "/member/unbind", M{"Provider": "115"})
	if w.Code != http.StatusOK {
		t.Fatalf("unbind: %d %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(a.member.cookie115Path("alice")); !os.IsNotExist(err) {
		t.Fatalf("cookie file still present: %v", err)
	}
	if p.authorizeMember(a, "alice", "115") {
		t.Fatal("unbound 115 still authorized")
	}
	if !p.authorizeMember(a, "alice", "guangya") {
		t.Fatal("guangya lost after unbinding 115")
	}

	// Expiry blocks playback, adapter authorization and canPlay.
	expired := time.Now().Add(-time.Hour).Unix()
	if err := a.updateMemberProfile(alice.ID, &expired, nil, nil); err != nil {
		t.Fatal(err)
	}
	if reason := a.memberBlocked(alice); reason != "账号已到期" {
		t.Fatalf("blocked reason=%q", reason)
	}
	if a.canPlay(alice.ID) || p.authorizeMember(a, "alice", "guangya") {
		t.Fatal("expired member still allowed")
	}
	// Disabled blocks even with a future expiry.
	future := time.Now().Add(24 * time.Hour).Unix()
	disabled := true
	if err := a.updateMemberProfile(alice.ID, &future, &disabled, nil); err != nil {
		t.Fatal(err)
	}
	if reason := a.memberBlocked(alice); reason != "账号已被禁用" {
		t.Fatalf("blocked reason=%q", reason)
	}
	if a.canPlay(alice.ID) || p.authorizeMember(a, "alice", "guangya") {
		t.Fatal("disabled member still allowed")
	}
	// Restoring clears the block.
	enabled := false
	zero := int64(0)
	if err := a.updateMemberProfile(alice.ID, &zero, &enabled, nil); err != nil {
		t.Fatal(err)
	}
	if a.memberBlocked(alice) != "" || !a.canPlay(alice.ID) || !p.authorizeMember(a, "alice", "guangya") {
		t.Fatal("restored member still blocked")
	}

	// Renaming moves credential and binding files.
	a.memberRename("alice", "alice2")
	if _, err := os.Stat(a.member.cookie115Path("alice")); !os.IsNotExist(err) {
		t.Fatal("old cookie path remained after rename")
	}
	if _, err := os.Stat(filepath.Join(a.member.gyDir, "users", "alice2.json")); err != nil {
		t.Fatalf("gy credential not moved: %v", err)
	}
	rec, err := a.member.readBinding("alice2")
	if err != nil || rec.Member != "alice2" || rec.Providers["guangya"].BoundAt == 0 {
		t.Fatalf("binding not moved: %+v %v", rec, err)
	}
}

func TestMemberLoginBlockedAndRegistrationSwitch(t *testing.T) {
	a := testApp(t)
	a.member = testMemberCenter(t)
	bob := registerMember(t, a, "bob")
	login := func() *httptest.ResponseRecorder {
		return callMember(t, a.login, http.MethodPost, "/Users/authenticatebyname", M{"Username": "bob", "Pw": "secret12345"})
	}
	w := login()
	if w.Code != http.StatusOK {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	var session struct {
		AccessToken string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &session); err != nil || session.AccessToken == "" {
		t.Fatalf("missing token: %s", w.Body.String())
	}

	expired := time.Now().Add(-time.Minute).Unix()
	if err := a.updateMemberProfile(bob.ID, &expired, nil, nil); err != nil {
		t.Fatal(err)
	}
	if w := login(); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "到期") {
		t.Fatalf("expired login: %d %s", w.Code, w.Body.String())
	}
	r := httptest.NewRequest(http.MethodGet, "/Users/me", nil)
	r.Header.Set("X-Emby-Token", session.AccessToken)
	if _, err := a.auth(r); err == nil {
		t.Fatal("expired token still authenticated")
	}
	disabled := true
	zero := int64(0)
	if err := a.updateMemberProfile(bob.ID, &zero, &disabled, nil); err != nil {
		t.Fatal(err)
	}
	if w := login(); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "禁用") {
		t.Fatalf("disabled login: %d %s", w.Code, w.Body.String())
	}

	if err := a.setRegistrationOpen(false); err != nil {
		t.Fatal(err)
	}
	if w := callMember(t, a.memberRegister, http.MethodPost, "/member/register", M{"Name": "carol", "Password": "secret12345"}); w.Code != http.StatusForbidden {
		t.Fatalf("register while closed: %d %s", w.Code, w.Body.String())
	}
	if err := a.setRegistrationOpen(true); err != nil {
		t.Fatal(err)
	}
	if w := callMember(t, a.memberRegister, http.MethodPost, "/member/register", M{"Name": "carol", "Password": "secret12345"}); w.Code != http.StatusOK {
		t.Fatalf("register while open: %d %s", w.Code, w.Body.String())
	}
	if w := callMember(t, a.memberRegister, http.MethodPost, "/member/register", M{"Name": "Carol", "Password": "secret12345"}); w.Code != http.StatusConflict {
		t.Fatalf("duplicate case-insensitive register: %d %s", w.Code, w.Body.String())
	}
}

func TestMember115QRFlow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/token/":
			w.Write([]byte(`{"data":{"uid":"u1","time":"t1","sign":"s1","qrcode":"https://example.invalid/qr"}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/status/":
			if r.URL.Query().Get("uid") != "u1" || r.URL.Query().Get("sign") != "s1" {
				w.WriteHeader(400)
				return
			}
			w.Write([]byte(`{"data":{"status":2}}`))
		case r.Method == http.MethodPost && r.URL.Path == "/login/":
			if err := r.ParseForm(); err != nil || r.PostForm.Get("app") != "tv" || r.PostForm.Get("account") != "u1" {
				w.WriteHeader(400)
				return
			}
			w.Write([]byte(`{"data":{"cookie":{"UID":"1","CID":"2","SEID":"3"}}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	oldToken, oldStatus, oldLogin := member115TokenURL, member115StatusURL, member115LoginURL
	member115TokenURL, member115StatusURL, member115LoginURL = srv.URL+"/token/", srv.URL+"/status/", srv.URL+"/login/"
	t.Cleanup(func() { member115TokenURL, member115StatusURL, member115LoginURL = oldToken, oldStatus, oldLogin })
	stubMemberValidators(t, func(string) error { return nil }, func(map[string]string, string) error { return nil })

	a := testApp(t)
	a.member = testMemberCenter(t)
	dave := registerMember(t, a, "dave")
	w := callMember(t, func(w http.ResponseWriter, r *http.Request) { a.memberRoute(w, r, dave, "/member/bind/115/qr") }, http.MethodPost, "/member/bind/115/qr", M{})
	if w.Code != http.StatusOK {
		t.Fatalf("start qr: %d %s", w.Code, w.Body.String())
	}
	var started struct {
		Token string
		Image string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil || started.Token == "" || !strings.HasPrefix(started.Image, "data:image/png;base64,") {
		t.Fatalf("unexpected qr start: %s", w.Body.String())
	}
	w = callMember(t, func(w http.ResponseWriter, r *http.Request) { a.memberRoute(w, r, dave, "/member/bind/115/qr/status") }, http.MethodPost, "/member/bind/115/qr/status", M{"Token": started.Token})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"Bound":true`) {
		t.Fatalf("poll qr: %d %s", w.Code, w.Body.String())
	}
	if _, err := os.Stat(a.member.cookie115Path("dave")); err != nil {
		t.Fatalf("cookie not stored: %v", err)
	}
	w = callMember(t, func(w http.ResponseWriter, r *http.Request) { a.memberRoute(w, r, dave, "/member/bind/115/qr/status") }, http.MethodPost, "/member/bind/115/qr/status", M{"Token": started.Token})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("reused qr: %d %s", w.Code, w.Body.String())
	}
}

func TestMemberGuangyaQRFlow(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/device/code":
			w.Write([]byte(`{"device_code":"dc1","user_code":"ABCD","verification_uri":"https://account.guangyapan.com/device","expires_in":120,"interval":2}`))
		case r.Method == http.MethodPost && r.URL.Path == "/token":
			w.Write([]byte(`{"access_token":"at-1","refresh_token":"rt-1"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	oldDevice, oldToken := gyDeviceURL, gyTokenURL
	gyDeviceURL, gyTokenURL = srv.URL+"/device/code", srv.URL+"/token"
	t.Cleanup(func() { gyDeviceURL, gyTokenURL = oldDevice, oldToken })
	stubMemberValidators(t, func(string) error { return nil }, func(map[string]string, string) error { return nil })

	a := testApp(t)
	a.member = testMemberCenter(t)
	erin := registerMember(t, a, "erin")
	w := callMember(t, func(w http.ResponseWriter, r *http.Request) { a.memberRoute(w, r, erin, "/member/bind/guangya/qr") }, http.MethodPost, "/member/bind/guangya/qr", M{})
	if w.Code != http.StatusOK {
		t.Fatalf("start gy qr: %d %s", w.Code, w.Body.String())
	}
	var started struct {
		Token            string
		AuthorizationUrl string
		UserCode         string
		Image            string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &started); err != nil || started.Token == "" || started.UserCode != "ABCD" || !strings.Contains(started.AuthorizationUrl, "user_code=ABCD") || !strings.HasPrefix(started.Image, "data:image/png;base64,") {
		t.Fatalf("unexpected gy qr start: %s", w.Body.String())
	}
	w = callMember(t, func(w http.ResponseWriter, r *http.Request) { a.memberRoute(w, r, erin, "/member/bind/guangya/qr/status") }, http.MethodPost, "/member/bind/guangya/qr/status", M{"Token": started.Token})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"Bound":true`) {
		t.Fatalf("poll gy qr: %d %s", w.Code, w.Body.String())
	}
	raw, err := os.ReadFile(filepath.Join(a.member.gyDir, "users", "erin.json"))
	if err != nil || !strings.Contains(string(raw), "at-1") {
		t.Fatalf("gy credential not stored: %v %s", err, raw)
	}
}

func TestPlaybackStatusAndHealth(t *testing.T) {
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			w.WriteHeader(404)
			return
		}
		w.Write([]byte(`{"ok":true}`))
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
	}
	if m := st["Guangya"].(M); m["Configured"] != true || m["Healthy"] != false {
		t.Fatalf("gy status: %v", m)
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
