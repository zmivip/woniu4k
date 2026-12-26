package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func doServe(a *App, method, target, tok string, body string) *httptest.ResponseRecorder {
	var r *http.Request
	if body == "" {
		r = httptest.NewRequest(method, target, nil)
	} else {
		r = httptest.NewRequest(method, target, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
	}
	if tok != "" {
		r.Header.Set("X-Emby-Token", tok)
	}
	w := httptest.NewRecorder()
	a.serve(w, r)
	return w
}

func loginFromIP(a *App, ip, username, pw, deviceID string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/emby/Users/AuthenticateByName", strings.NewReader(`{"Username":"`+username+`","Pw":"`+pw+`"}`))
	r.RemoteAddr = ip + ":45678"
	if deviceID != "" {
		r.Header.Set("X-Emby-Authorization", `MediaBrowser Client="test", Device="dev", DeviceId="`+deviceID+`", Version="1.0"`)
	}
	w := httptest.NewRecorder()
	a.serve(w, r)
	return w
}

func loginToken(t *testing.T, a *App, username, pw, deviceID string) string {
	t.Helper()
	w := loginFromIP(a, "198.51.100.20", username, pw, deviceID)
	if w.Code != 200 {
		t.Fatalf("login %s: %d %s", username, w.Code, w.Body.String())
	}
	var out struct{ AccessToken string }
	if e := json.Unmarshal(w.Body.Bytes(), &out); e != nil || out.AccessToken == "" {
		t.Fatalf("login response: %v %s", e, w.Body.String())
	}
	return out.AccessToken
}

func createAPIKey(t *testing.T, a *App, name, scopes string) string {
	t.Helper()
	w := httptest.NewRecorder()
	a.admin(w, httptest.NewRequest("POST", "/admin/keys", strings.NewReader(`{"Name":"`+name+`","Scopes":"`+scopes+`"}`)), User{Admin: true}, "/admin/keys")
	if w.Code != 200 {
		t.Fatalf("create key %s: %d %s", name, w.Code, w.Body.String())
	}
	var out struct{ Token string }
	if e := json.Unmarshal(w.Body.Bytes(), &out); e != nil || out.Token == "" {
		t.Fatalf("create key response: %v %s", e, w.Body.String())
	}
	return out.Token
}

// #5: per-account exponential backoff complements the per-IP failure bucket.
func TestLoginAccountBackoffAndIPLimit(t *testing.T) {
	a := testApp(t)
	for i := 0; i < loginFailFree; i++ {
		if w := loginFromIP(a, "203.0.113.10", "admin", "wrong-password", ""); w.Code != 401 {
			t.Fatalf("attempt %d: %d %s", i+1, w.Code, w.Body.String())
		}
	}
	// The account is locked even for the correct password, from any IP.
	if w := loginFromIP(a, "203.0.113.99", "admin", "test-password-12345", ""); w.Code != 429 {
		t.Fatalf("locked account accepted: %d %s", w.Code, w.Body.String())
	}
	// Other accounts and a successful login reset the account counter.
	hash, err := bcrypt.GenerateFromPassword([]byte("bob-password-1"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if _, e := a.db.Exec("INSERT INTO users(id,name,hash,admin,first_admin,max_devices) VALUES('u-bob','bob',?,0,0,2)", string(hash)); e != nil {
		t.Fatal(e)
	}
	for i := 0; i < loginFailFree-1; i++ {
		if w := loginFromIP(a, "203.0.113.11", "bob", "wrong-password", ""); w.Code != 401 {
			t.Fatalf("bob attempt %d: %d", i+1, w.Code)
		}
	}
	if a.loginLocked("bob", time.Now()) {
		t.Fatal("bob locked before reaching the threshold")
	}
	if w := loginFromIP(a, "203.0.113.11", "bob", "bob-password-1", ""); w.Code != 200 {
		t.Fatalf("bob login: %d %s", w.Code, w.Body.String())
	}
	if a.loginLocked("bob", time.Now()) {
		t.Fatal("successful login did not clear failure state")
	}
	// The IP bucket still blocks after loginIPLimit failures in one minute,
	// even when every attempt uses a distinct username.
	for i := 0; i < loginIPLimit; i++ {
		if w := loginFromIP(a, "203.0.113.12", fmt.Sprintf("ghost%d", i), "x", ""); w.Code != 401 {
			t.Fatalf("ghost attempt %d: %d", i+1, w.Code)
		}
	}
	if w := loginFromIP(a, "203.0.113.12", "ghost-final", "x", ""); w.Code != 429 {
		t.Fatalf("IP limit not enforced: %d %s", w.Code, w.Body.String())
	}
}

// #6: tokens expire after 7 days and slide forward when near expiry.
func TestTokenTTLAndRenewal(t *testing.T) {
	a := testApp(t)
	tok := loginToken(t, a, "admin", "test-password-12345", "dev-a")
	now := time.Now().Unix()
	ttl := int64(tokenTTL / time.Second)
	var exp int64
	if e := a.db.QueryRow("SELECT expires FROM tokens WHERE hash=?", digest(tok)).Scan(&exp); e != nil {
		t.Fatal(e)
	}
	if exp < now+ttl-120 || exp > now+ttl+120 {
		t.Fatalf("token expires=%d, want about %d", exp, now+ttl)
	}
	// Near expiry (inside the renew window) the token is renewed on use.
	if _, e := a.db.Exec("UPDATE tokens SET expires=? WHERE hash=?", now+3600, digest(tok)); e != nil {
		t.Fatal(e)
	}
	if w := doServe(a, "GET", "/emby/Items/Counts", tok, ""); w.Code != 200 {
		t.Fatalf("renewing request: %d %s", w.Code, w.Body.String())
	}
	if e := a.db.QueryRow("SELECT expires FROM tokens WHERE hash=?", digest(tok)).Scan(&exp); e != nil {
		t.Fatal(e)
	}
	now = time.Now().Unix()
	if exp < now+ttl-120 || exp > now+ttl+120 {
		t.Fatalf("token not renewed: expires=%d", exp)
	}
	// Outside the renew window the expiry stays untouched.
	far := now + 5*24*3600
	if _, e := a.db.Exec("UPDATE tokens SET expires=? WHERE hash=?", far, digest(tok)); e != nil {
		t.Fatal(e)
	}
	if w := doServe(a, "GET", "/emby/Items/Counts", tok, ""); w.Code != 200 {
		t.Fatalf("request with fresh token: %d", w.Code)
	}
	if e := a.db.QueryRow("SELECT expires FROM tokens WHERE hash=?", digest(tok)).Scan(&exp); e != nil || exp != far {
		t.Fatalf("fresh token rewritten: expires=%d err=%v", exp, e)
	}
	// Expired tokens are rejected.
	if _, e := a.db.Exec("UPDATE tokens SET expires=? WHERE hash=?", now-10, digest(tok)); e != nil {
		t.Fatal(e)
	}
	if w := doServe(a, "GET", "/emby/Items/Counts", tok, ""); w.Code != 401 {
		t.Fatalf("expired token accepted: %d", w.Code)
	}
}

// #6: optional device binding for tokens.
func TestTokenDeviceBinding(t *testing.T) {
	a := testApp(t)
	tok := loginToken(t, a, "admin", "test-password-12345", "dev-a")
	request := func(dev string) int {
		r := httptest.NewRequest("GET", "/emby/Items/Counts", nil)
		r.Header.Set("X-Emby-Token", tok)
		if dev != "" {
			r.Header.Set("X-Emby-Device-Id", dev)
		}
		w := httptest.NewRecorder()
		a.serve(w, r)
		return w.Code
	}
	if code := request("dev-b"); code != 200 {
		t.Fatalf("binding disabled by default: %d", code)
	}
	t.Setenv("TOKEN_BIND_DEVICE", "1")
	if code := request("dev-b"); code != 401 {
		t.Fatalf("mismatched device accepted: %d", code)
	}
	if code := request("dev-a"); code != 200 {
		t.Fatalf("matching device rejected: %d", code)
	}
	if code := request(""); code != 200 {
		t.Fatalf("request without DeviceId rejected: %d", code)
	}
}

// #11: API key scopes and administrator password length floor.
func TestAPIKeyScopes(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want string
		bad  bool
	}{
		{"", "read", false},
		{"  ", "read", false},
		{"READ", "read", false},
		{"user, scan", "user,scan", false},
		{"read,read,user", "read,user", false},
		{"admin", "", true},
		{"read,root", "", true},
	} {
		got, err := normalizeAPIKeyScopes(tc.raw)
		if tc.bad {
			if err == nil {
				t.Fatalf("normalizeAPIKeyScopes(%q) accepted", tc.raw)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("normalizeAPIKeyScopes(%q) = %q, %v; want %q", tc.raw, got, err, tc.want)
		}
	}
	userKey := User{API: true, Scopes: "read,user"}
	fullKeyUser := User{API: true, Scopes: "read,user,scan"}
	if !userKey.apiScope("user") || userKey.apiScope("scan") || !fullKeyUser.apiScope("user") || !fullKeyUser.apiScope("scan") || (User{Scopes: "read,user,scan"}).apiScope("scan") {
		t.Fatal("apiScope mismatch")
	}

	a := testApp(t)
	readKey := createAPIKey(t, a, "reader", "")
	fullKey := createAPIKey(t, a, "full", "read,user,scan")
	var stored string
	if e := a.db.QueryRow("SELECT scopes FROM api_keys WHERE name='reader'").Scan(&stored); e != nil || stored != "read" {
		t.Fatalf("default scopes = %q, %v", stored, e)
	}
	// Invalid scopes are rejected at creation.
	w := httptest.NewRecorder()
	a.admin(w, httptest.NewRequest("POST", "/admin/keys", strings.NewReader(`{"Name":"bad","Scopes":"admin"}`)), User{Admin: true}, "/admin/keys")
	if w.Code != 400 {
		t.Fatalf("invalid scope accepted: %d", w.Code)
	}
	// GET /admin/keys exposes the scopes.
	w = httptest.NewRecorder()
	a.admin(w, httptest.NewRequest("GET", "/admin/keys", nil), User{Admin: true}, "/admin/keys")
	if !strings.Contains(w.Body.String(), `"Scopes":"read,user,scan"`) {
		t.Fatalf("admin key list missing scopes: %s", w.Body.String())
	}

	var uid string
	if e := a.db.QueryRow("SELECT id FROM users WHERE name='admin'").Scan(&uid); e != nil {
		t.Fatal(e)
	}
	// A read-only key keeps read access but is denied management routes.
	if w := doServe(a, "GET", "/Items", readKey, ""); w.Code != 200 {
		t.Fatalf("read key GET /Items: %d", w.Code)
	}
	for _, target := range []struct{ method, path, body string }{
		{"GET", "/Users", ""},
		{"POST", "/Users/New", `{"Name":"nope"}`},
		{"GET", "/Users/" + uid, ""},
		{"POST", "/Users/" + uid + "/Password", `{"NewPw":"abcdef"}`},
		{"POST", "/Users/" + uid + "/Policy", `{}`},
		{"DELETE", "/Users/" + uid, ""},
		{"POST", "/Library/Refresh", ""},
		{"POST", "/Items/m/Refresh", ""},
		{"POST", "/Collections", `{"Name":"x"}`},
		{"DELETE", "/Devices?Id=x", ""},
		{"POST", "/System/Restart", ""},
	} {
		if w := doServe(a, target.method, target.path, readKey, target.body); w.Code != 403 {
			t.Fatalf("read key %s %s: %d %s", target.method, target.path, w.Code, w.Body.String())
		}
	}
	// The full-scope key passes user management checks, but /System/Restart
	// stays restricted to real administrator accounts.
	if w := doServe(a, "GET", "/Users", fullKey, ""); w.Code != 200 {
		t.Fatalf("full key GET /Users: %d %s", w.Code, w.Body.String())
	}
	w = doServe(a, "POST", "/Users/New", fullKey, `{"Name":"target1"}`)
	if w.Code != 200 {
		t.Fatalf("full key create user: %d %s", w.Code, w.Body.String())
	}
	var created struct{ Id string }
	if e := json.Unmarshal(w.Body.Bytes(), &created); e != nil || created.Id == "" {
		t.Fatalf("create user response: %v %s", e, w.Body.String())
	}
	if w := doServe(a, "POST", "/Users/"+created.Id+"/Password", fullKey, `{"NewPw":"abc"}`); w.Code != 400 {
		t.Fatalf("short password accepted for API key: %d %s", w.Code, w.Body.String())
	}
	if w := doServe(a, "POST", "/Users/"+created.Id+"/Password", fullKey, `{"NewPw":"abcdef"}`); w.Code != 200 {
		t.Fatalf("6-char password rejected for API key: %d %s", w.Code, w.Body.String())
	}
	if w := doServe(a, "POST", "/System/Restart", fullKey, ""); w.Code != 403 {
		t.Fatalf("API key restarted server: %d", w.Code)
	}
	// Collection management requires the scan scope.
	w = doServe(a, "POST", "/Collections", fullKey, `{"Name":"shelf"}`)
	if w.Code != 200 {
		t.Fatalf("full key create collection: %d %s", w.Code, w.Body.String())
	}
	var coll struct{ Id string }
	if e := json.Unmarshal(w.Body.Bytes(), &coll); e != nil || coll.Id == "" {
		t.Fatalf("collection response: %v %s", e, w.Body.String())
	}
	if w := doServe(a, "DELETE", "/Collections/"+coll.Id, readKey, ""); w.Code != 403 {
		t.Fatalf("read key deleted collection: %d", w.Code)
	}
	if w := doServe(a, "DELETE", "/Collections/"+coll.Id, fullKey, ""); w.Code != 204 {
		t.Fatalf("full key collection delete: %d %s", w.Code, w.Body.String())
	}
	// Administrators can still assign short-but-not-trivial passwords.
	hash, err := bcrypt.GenerateFromPassword([]byte("target-pass-1"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if _, e := a.db.Exec("INSERT INTO users(id,name,hash,admin,first_admin,max_devices) VALUES('u-t2','target2',?,0,0,2)", string(hash)); e != nil {
		t.Fatal(e)
	}
	admin := User{ID: uid, Name: "admin", Admin: true}
	w = httptest.NewRecorder()
	a.password(w, httptest.NewRequest("POST", "/Users/u-t2/Password", strings.NewReader(`{"NewPw":"12345"}`)), admin, "u-t2")
	if w.Code != 400 {
		t.Fatalf("admin 5-char password accepted: %d", w.Code)
	}
	w = httptest.NewRecorder()
	a.password(w, httptest.NewRequest("POST", "/Users/u-t2/Password", strings.NewReader(`{"NewPw":"123456"}`)), admin, "u-t2")
	if w.Code != 200 {
		t.Fatalf("admin 6-char password rejected: %d %s", w.Code, w.Body.String())
	}
}

// #4: CORS is limited to allowlisted origins.
func TestCORSAllowlist(t *testing.T) {
	t.Setenv("CORS_ORIGINS", "")
	t.Setenv("PORTAL_URL", "")
	for _, origin := range []string{"", "https://evil.example", "null", "http://portal.example:10308"} {
		if corsOriginAllowed(origin) {
			t.Fatalf("origin %q allowed by default", origin)
		}
	}
	if !corsOriginAllowed("emby-local://app") {
		t.Fatal("desktop client origin rejected")
	}
	t.Setenv("PORTAL_URL", "http://portal.example:10308/")
	if !corsOriginAllowed("http://portal.example:10308") || corsOriginAllowed("http://portal.example:8097") {
		t.Fatal("PORTAL_URL origin handling wrong")
	}
	t.Setenv("CORS_ORIGINS", "https://a.example, https://b.example/")
	if !corsOriginAllowed("https://a.example") || !corsOriginAllowed("https://b.example") || corsOriginAllowed("https://evil.example") {
		t.Fatal("CORS_ORIGINS list handling wrong")
	}
	t.Setenv("CORS_ORIGINS", "*")
	if !corsOriginAllowed("https://any.example") {
		t.Fatal("explicit wildcard not honored")
	}

	a := testApp(t)
	t.Setenv("CORS_ORIGINS", "")
	t.Setenv("PORTAL_URL", "")
	req := httptest.NewRequest("GET", "/emby/System/Ping", nil)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Access-Control-Request-Private-Network", "true")
	w := httptest.NewRecorder()
	a.serve(w, req)
	if w.Header().Get("Access-Control-Allow-Origin") != "" || w.Header().Get("Access-Control-Allow-Private-Network") != "" || w.Header().Get("Vary") != "Origin" {
		t.Fatalf("unexpected CORS headers for unknown origin: %v", w.Header())
	}
	req = httptest.NewRequest("OPTIONS", "/emby/System/Ping", nil)
	req.Header.Set("Origin", "emby-local://app")
	req.Header.Set("Access-Control-Request-Private-Network", "true")
	w = httptest.NewRecorder()
	a.serve(w, req)
	if w.Code != 204 || w.Header().Get("Access-Control-Allow-Origin") != "emby-local://app" || w.Header().Get("Access-Control-Allow-Credentials") != "true" || w.Header().Get("Access-Control-Allow-Private-Network") != "true" {
		t.Fatalf("desktop client CORS wrong: %d %v", w.Code, w.Header())
	}
	req = httptest.NewRequest("GET", "/emby/System/Ping", nil)
	req.Header.Set("Origin", "emby-local://app")
	w = httptest.NewRecorder()
	a.serve(w, req)
	if w.Header().Get("Access-Control-Allow-Private-Network") != "" {
		t.Fatalf("PNA granted without request header: %v", w.Header())
	}
}

// #2: managed 115/Guangya sources never redirect to the raw carrier URL.
func TestManagedSTRMRefusesRawRedirect(t *testing.T) {
	a := testApp(t)
	if _, e := a.db.Exec("INSERT INTO users(id,name,hash,admin,first_admin,max_devices) VALUES('u-alice','alice','x',0,0,2)"); e != nil {
		t.Fatal(e)
	}
	if _, e := a.db.Exec("INSERT INTO libraries(id,name,path,kind) VALUES('l','Films','/media/l','movies')"); e != nil {
		t.Fatal(e)
	}
	managed115 := "http://172.17.0.1:9100/s?u=__ME__&code=abc123&pwd=9z9z&fid=555&cid=12&mode=302"
	managedGY := "http://172.17.0.1:19120/s?code=SHARE1&pwd=pwd1&fid=FID1&size=123456&mode=302"
	plain := "https://cdn.example/movie.mkv"
	for i, raw := range []string{managed115, managedGY, plain} {
		id := fmt.Sprintf("i%d", i)
		if _, e := a.db.Exec("INSERT INTO items(id,lib,parent,name,kind,path,url,seen) VALUES(?,'l','l',?,?,?,?,'g')", id, id, "Movie", "/media/l/"+id+".strm", raw); e != nil {
			t.Fatal(e)
		}
	}
	alice := User{ID: "u-alice", Name: "alice", Device: "dev", Max: 2}
	call := func(u User, id string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		a.stream(w, httptest.NewRequest("GET", "/emby/Videos/"+id+"/stream", nil), u, id)
		return w
	}
	// Rewrite disabled (playFront nil): managed sources return 502, never 302.
	for _, id := range []string{"i0", "i1"} {
		w := call(alice, id)
		if w.Code != http.StatusBadGateway || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), "115") {
			t.Fatalf("%s with rewrite disabled: %d location=%q body=%q", id, w.Code, w.Header().Get("Location"), w.Body.String())
		}
	}
	// Unmanaged sources keep redirecting as before.
	if w := call(alice, "i2"); w.Code != http.StatusFound || w.Header().Get("Location") != plain {
		t.Fatalf("unmanaged source: %d %q", w.Code, w.Header().Get("Location"))
	}
	// API keys never receive member-signed URLs: managed sources return 502.
	if w := call(User{API: true}, "i0"); w.Code != http.StatusBadGateway || w.Header().Get("Location") != "" {
		t.Fatalf("API key managed stream: %d %q", w.Code, w.Header().Get("Location"))
	}
	// Rewrite enabled but carrier host off-allowlist: managed, cannot sign -> 502.
	p := testPlaybackFront(t, "")
	p.p115Hosts = map[string]bool{"carrier.example:9100": true}
	a.playFront = p
	if w := call(alice, "i0"); w.Code != http.StatusBadGateway || w.Header().Get("Location") != "" {
		t.Fatalf("off-allowlist carrier: %d %q", w.Code, w.Header().Get("Location"))
	}
}

// #3: member responses never expose local item paths.
func TestViewerDTOHidesLocalPaths(t *testing.T) {
	a, _, dir := catalogFixture(t)
	key := createAPIKey(t, a, "reader", "read,user,scan")
	// Ancestors of episode e1 are s1 (Season) and s (Series).
	w := browseGet(a, "/Items/e1/Ancestors", true)
	if w.Code != 200 {
		t.Fatalf("ancestors: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), dir) {
		t.Fatalf("ancestors leaked local path: %s", w.Body.String())
	}
	var ancestors []map[string]any
	if e := json.Unmarshal(w.Body.Bytes(), &ancestors); e != nil || len(ancestors) == 0 {
		t.Fatalf("ancestors decode: %v %s", e, w.Body.String())
	}
	for _, anc := range ancestors {
		if _, ok := anc["Path"]; ok {
			t.Fatalf("ancestor exposes Path: %v", anc)
		}
	}
	// API keys are trusted integrations and keep the Path field.
	w = doServe(a, "GET", "/Items/e1/Ancestors", key, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"Path"`) {
		t.Fatalf("API ancestors: %d %s", w.Code, w.Body.String())
	}

	// Collection listings use the viewer DTO for members.
	if _, e := a.db.Exec("INSERT INTO collections(id,name,created) VALUES('c1','Shelf',?)", time.Now().Unix()); e != nil {
		t.Fatal(e)
	}
	if _, e := a.db.Exec("INSERT INTO collection_items(collection_id,item_id,position) VALUES('c1','m',0),('c1','s1',1)"); e != nil {
		t.Fatal(e)
	}
	w = browseGet(a, "/Items?ParentId=c1", true)
	if w.Code != 200 {
		t.Fatalf("collection items: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), dir) {
		t.Fatalf("collection items leaked local path: %s", w.Body.String())
	}
	var page struct {
		Items []map[string]any
	}
	if e := json.Unmarshal(w.Body.Bytes(), &page); e != nil || len(page.Items) != 2 {
		t.Fatalf("collection items decode: %v %s", e, w.Body.String())
	}
	for _, item := range page.Items {
		if _, ok := item["Path"]; ok {
			t.Fatalf("collection item exposes Path: %v", item)
		}
	}
	w = doServe(a, "GET", "/Items?ParentId=c1", key, "")
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"Path"`) {
		t.Fatalf("API collection items: %d %s", w.Code, w.Body.String())
	}
}

// #12: P115_STRM_HOSTS parsing and rewriting allowlist.
func TestP115STRMHosts(t *testing.T) {
	t.Setenv("P115_STRM_HOSTS", "")
	hosts, err := p115STRMHostsFromEnv()
	if err != nil || len(hosts) != 1 || !hosts["172.17.0.1:9100"] {
		t.Fatalf("default hosts: %v %v", hosts, err)
	}
	t.Setenv("P115_STRM_HOSTS", " 10.0.0.1:9100 , Carrier.Example:8080 ")
	hosts, err = parseP115STRMHosts("10.0.0.1:9100 , Carrier.Example:8080")
	if err != nil || len(hosts) != 2 || !hosts["10.0.0.1:9100"] || !hosts["carrier.example:8080"] {
		t.Fatalf("custom hosts: %v %v", hosts, err)
	}
	for _, bad := range []string{"10.0.0.1", "http://10.0.0.1:9100", "10.0.0.1:abc", "10.0.0.1:0", "10.0.0.1:70000", "bad_host!:9100", " , "} {
		if _, err := parseP115STRMHosts(bad); err == nil {
			t.Fatalf("malformed P115_STRM_HOSTS %q accepted", bad)
		}
	}
	p := testPlaybackFront(t, "")
	p.p115Hosts = hosts
	raw := "http://carrier.example:8080/s?u=__ME__&code=abc123&pwd=9z9z&fid=555&cid=12&mode=302"
	if signed, managed := p.rewrite(raw, "alice"); !managed || signed == "" || !strings.Contains(signed, "u=alice") {
		t.Fatalf("allowlisted carrier not rewritten: managed=%v signed=%q", managed, signed)
	}
	if signed, managed := p.rewrite("http://172.17.0.1:9100/s?u=__ME__&code=abc123&pwd=9z9z&fid=555&cid=12&mode=302", "alice"); !managed || signed != "" {
		t.Fatalf("default carrier rewritten after override: managed=%v signed=%q", managed, signed)
	}
}

// #10: backup directory override and accurate status text.
func TestBackupDirAndAdminStatus(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BACKUP_DIR", dir)
	if got := backupDir(); got != dir {
		t.Fatalf("backupDir = %q, want %q", got, dir)
	}
	t.Setenv("BACKUP_DIR", "  ")
	if got := backupDir(); got != "/app/backups" {
		t.Fatalf("backupDir default = %q", got)
	}
	a := testApp(t)
	w := httptest.NewRecorder()
	a.admin(w, httptest.NewRequest("GET", "/admin/status", nil), User{Admin: true}, "/admin/status")
	m := decodeM(t, w)
	if m["Database"] != "PostgreSQL" {
		t.Fatalf("admin status database = %v", m["Database"])
	}
}

// #9: Guangya allowlist index and secret key are cached and reloaded on change.
func TestPlaybackFrontGYCacheReload(t *testing.T) {
	dir := writeGYFixture(t)
	p := testPlaybackFront(t, dir)
	now := time.Unix(1_800_000_000, 0)
	raw := "http://172.17.0.1:19120/s?code=SHARE1&pwd=pwd1&fid=FID1&size=123456&mode=302"
	if s, ok := p.rewriteGY(raw, "alice", now); !ok || s == "" {
		t.Fatalf("first rewrite failed: ok=%v %q", ok, s)
	}
	if len(p.gyCache.index) == 0 || len(p.gySecret) == 0 {
		t.Fatal("gy cache not populated")
	}
	// Adding an entry with a different size invalidates the cached allowlist.
	episodes := `{"ep1":{"name":"Show S01E01","size":123456,"share_id":"SHARE1","share_fid":"FID1","share_code":"pwd1"},"ep2":{"name":"Show S01E02","size":222222,"share_id":"SHARE2","share_fid":"FID2","share_code":"pwd2"}}`
	if err := os.WriteFile(filepath.Join(dir, "episodes.json"), []byte(episodes), 0o600); err != nil {
		t.Fatal(err)
	}
	raw2 := "http://172.17.0.1:19120/s?code=SHARE2&pwd=pwd2&fid=FID2&size=222222&mode=302"
	if s, ok := p.rewriteGY(raw2, "alice", now); !ok || s == "" {
		t.Fatalf("new episode not rewritten after reload: ok=%v %q", ok, s)
	}
	// Rotating secret.key is picked up (size changes so the cache invalidates).
	newKey := "gy-secret-key-0002-rotated"
	if err := os.WriteFile(filepath.Join(dir, "secret.key"), []byte(newKey), 0o600); err != nil {
		t.Fatal(err)
	}
	signed, ok := p.rewriteGY(raw, "alice", now)
	if !ok {
		t.Fatal("rewrite failed after secret rotation")
	}
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	want := hmacSHA256Hex([]byte(newKey), "gy-params-v1|u=alice&code=SHARE1&pwd=pwd1&fid=FID1&size=123456&mode=302")
	if q.Get("sig") != want {
		t.Fatalf("sig not re-signed with rotated key: %q", q.Get("sig"))
	}
}
