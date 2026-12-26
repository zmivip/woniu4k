package app

import (
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testStreamKey = "0123456789abcdef0123456789abcdef"
const testGYKey = "gy-secret-key-0001"

func testPlaybackFront(t *testing.T, gyDir string) *playbackFront {
	t.Helper()
	base, err := url.Parse("https://play.example")
	if err != nil {
		t.Fatal(err)
	}
	return &playbackFront{public: base, key: []byte(testStreamKey), gyDir: gyDir, client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func writeGYFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "secret.key"), []byte(testGYKey), 0o600); err != nil {
		t.Fatal(err)
	}
	episodes := `{"ep1":{"name":"Show S01E01","size":123456,"share_id":"SHARE1","share_fid":"FID1","share_code":"pwd1"}}`
	if err := os.WriteFile(filepath.Join(dir, "episodes.json"), []byte(episodes), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestPlaybackFrontRewrite115URL(t *testing.T) {
	p := testPlaybackFront(t, "")
	raw := "http://172.17.0.1:9100/s?u=__ME__&code=abc123&pwd=9z9z&fid=555&cid=12&size=1024&mode=302"
	signed, managed := p.rewrite(raw, "alice")
	if !managed || signed == "" {
		t.Fatalf("managed=%v signed=%q", managed, signed)
	}
	u, err := url.Parse(signed)
	if err != nil || u.Scheme != "https" || u.Host != "play.example" || u.Path != "/s" {
		t.Fatalf("unexpected signed URL %q", signed)
	}
	q := u.Query()
	if q.Get("u") != "alice" || q.Get("mode") != "302" || q.Get("code") != "abc123" || q.Get("pwd") != "9z9z" || q.Get("fid") != "555" || q.Get("cid") != "12" || q.Get("size") != "1024" {
		t.Fatalf("query not preserved: %v", q)
	}
	// Cross-implementation reference: HMAC-SHA256(key, "alice|abc123|9z9z|555|12|<exp>")[:40].
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || exp <= time.Now().Unix() || exp > time.Now().Add(p115SignedTTL+time.Minute).Unix() {
		t.Fatalf("unexpected exp %q", q.Get("exp"))
	}
	if want := hmacSHA256Hex([]byte(testStreamKey), "alice|abc123|9z9z|555|12|"+q.Get("exp"))[:40]; q.Get("sig") != want {
		t.Fatalf("unexpected sig %q, want %q", q.Get("sig"), want)
	}
	// Legacy signatures without exp keep the historical message format.
	legacy := url.Values{"u": {"alice"}, "code": {"abc123"}, "pwd": {"9z9z"}, "fid": {"555"}, "cid": {"12"}}
	if got := playbackSignature([]byte(testStreamKey), legacy); got != "71804021608adcf2e6d939fb5c56aa5519596f50" {
		t.Fatalf("legacy sig %q", got)
	}
	// Carriers outside P115_STRM_HOSTS are managed but never rewritten.
	if s, managed := p.rewrite("http://10.0.0.9:9100/s?u=__ME__&code=abc123&pwd=9z9z&fid=555&cid=12&mode=302", "alice"); !managed || s != "" {
		t.Fatalf("off-allowlist 115 carrier rewritten: managed=%v signed=%q", managed, s)
	}
	for _, other := range []string{
		"http://172.17.0.1:9100/s?u=bob&code=abc123&pwd=9z9z&fid=555&cid=12&mode=302",
		"https://cdn.example/movie.mkv",
		"http://172.17.0.1:9100/s?code=abc123&fid=555&cid=12",
	} {
		if s, managed := p.rewrite(other, "alice"); managed || s != "" {
			t.Fatalf("unmanaged source rewritten: %s -> %q", other, s)
		}
	}
}

func TestPlaybackFrontRewriteGYURL(t *testing.T) {
	dir := writeGYFixture(t)
	p := testPlaybackFront(t, dir)
	p.gyLocal = "http://127.0.0.1:19420"

	raw := "http://172.17.0.1:19120/s?code=SHARE1&pwd=pwd1&fid=FID1&size=123456&mode=302"
	now := time.Unix(1_800_000_000, 0)
	signed, ok := p.rewriteGY(raw, "alice", now)
	if !ok {
		t.Fatal("gy URL not rewritten")
	}
	u, err := url.Parse(signed)
	if err != nil || u.Scheme != "https" || u.Host != "play.example" || u.Path != "/gy/s" {
		t.Fatalf("unexpected gy URL %q", signed)
	}
	q := u.Query()
	if q.Get("u") != "alice" || q.Get("mode") != "302" || q.Get("code") != "SHARE1" || q.Get("fid") != "FID1" || q.Get("size") != "123456" {
		t.Fatalf("gy query wrong: %v", q)
	}
	// Cross-implementation reference: HMAC-SHA256("gy-secret-key-0001", "gy-params-v1|u=alice&code=SHARE1&pwd=pwd1&fid=FID1&size=123456&mode=302").
	if q.Get("sig") != "6421c402246be22ee18856ced15d9ef9344743e3a0890c6d7e0de3cfa30d2c03" {
		t.Fatalf("unexpected gy sig %q", q.Get("sig"))
	}
	wantExp := now.Add(6 * time.Hour).Unix()
	if q.Get("exp") != strconv.FormatInt(wantExp, 10) {
		t.Fatalf("unexpected exp %q (want %d)", q.Get("exp"), wantExp)
	}
	if q.Get("play") != hmacSHA256Hex([]byte(testGYKey), "play|ep1|alice|"+q.Get("exp")) {
		t.Fatalf("unexpected play mac %q", q.Get("play"))
	}
	if !p.adapterConfigured(signed) || p.adapterFor(u) != "http://127.0.0.1:19420" {
		t.Fatal("gy signed URL should route to the gy adapter")
	}

	// Alternate carrier: /s/episode<id>.mkv fills share parameters from episodes.json.
	alt := "http://101.42.104.195:19120/s/episodeep1.mkv"
	signedAlt, ok := p.rewriteGY(alt, "alice", now)
	if !ok {
		t.Fatal("episode carrier not rewritten")
	}
	aq, _ := url.ParseQuery(strings.SplitN(signedAlt, "?", 2)[1])
	if aq.Get("code") != "SHARE1" || aq.Get("pwd") != "pwd1" || aq.Get("fid") != "FID1" || aq.Get("size") != "123456" || aq.Get("sig") != q.Get("sig") {
		t.Fatalf("episode carrier parameters wrong: %v", aq)
	}

	// Unknown share: managed, but cannot be signed (never leaks the raw URL).
	if s, managed := p.rewrite("http://172.17.0.1:19120/s?code=NOPE&fid=X&size=1&mode=302", "alice"); !managed || s != "" {
		t.Fatalf("unknown gy share: managed=%v signed=%q", managed, s)
	}
}

func TestPlaybackFrontStreamThroughAdapter(t *testing.T) {
	var gotPath, gotQuery, gotMethod, leakedToken string
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotMethod = r.URL.Path, r.URL.RawQuery, r.Method
		leakedToken = r.Header.Get("X-Emby-Token")
		w.Header().Set("Location", "https://cdn.example/video.mp4?sign=abc")
		w.WriteHeader(http.StatusFound)
	}))
	defer adapter.Close()
	p := testPlaybackFront(t, "")
	p.p115Local = adapter.URL
	a := &App{playFront: p}
	x := Item{ID: "i1", URL: "http://172.17.0.1:9100/s?u=__ME__&code=abc123&pwd=9z9z&fid=555&cid=12&size=1024&mode=302"}
	u := User{ID: "u1", Name: "alice"}

	r := httptest.NewRequest("GET", "/emby/Videos/i1/stream.mkv?Static=true&api_key=tok", nil)
	r.Header.Set("X-Emby-Token", "tok")
	w := httptest.NewRecorder()
	if !a.servePlaybackFront(w, r, u, x) {
		t.Fatal("managed source not handled")
	}
	if w.Code != http.StatusFound || w.Header().Get("Location") != "https://cdn.example/video.mp4?sign=abc" {
		t.Fatalf("status=%d location=%q", w.Code, w.Header().Get("Location"))
	}
	if gotPath != "/s" || !strings.Contains(gotQuery, "u=alice") || !strings.Contains(gotQuery, "sig=") || !strings.Contains(gotQuery, "exp=") {
		t.Fatalf("adapter request wrong: %s?%s", gotPath, gotQuery)
	}
	if gotMethod != "GET" || leakedToken != "" {
		t.Fatalf("method=%s leaked token=%q", gotMethod, leakedToken)
	}

	// HEAD is preserved so the adapter does not trigger a cloud restore.
	r = httptest.NewRequest("HEAD", "/emby/Videos/i1/stream.mkv", nil)
	w = httptest.NewRecorder()
	a.servePlaybackFront(w, r, u, x)
	if gotMethod != "HEAD" {
		t.Fatalf("HEAD not preserved: %s", gotMethod)
	}

	// Adapter rejections map to the same client status; anything else is 502.
	for _, tc := range []struct{ adapterStatus, want int }{
		{http.StatusForbidden, 403}, {http.StatusConflict, 409}, {http.StatusTooManyRequests, 429}, {http.StatusServiceUnavailable, 503}, {http.StatusInternalServerError, 502}, {http.StatusOK, 502},
	} {
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(tc.adapterStatus) }))
		p.p115Local = bad.URL
		w = httptest.NewRecorder()
		a.servePlaybackFront(w, httptest.NewRequest("GET", "/emby/Videos/i1/stream.mkv", nil), u, x)
		bad.Close()
		if w.Code != tc.want {
			t.Fatalf("adapter %d mapped to %d, want %d", tc.adapterStatus, w.Code, tc.want)
		}
	}

	// A redirect back to the public host (loop) is rejected.
	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://play.example/s?u=alice")
		w.WriteHeader(http.StatusFound)
	}))
	defer loop.Close()
	p.p115Local = loop.URL
	w = httptest.NewRecorder()
	a.servePlaybackFront(w, httptest.NewRequest("GET", "/emby/Videos/i1/stream.mkv", nil), u, x)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("public-host redirect accepted: %d", w.Code)
	}
}

func TestPlaybackFrontRedirectsToSignedURLWithoutAdapter(t *testing.T) {
	p := testPlaybackFront(t, "")
	a := &App{playFront: p}
	x := Item{ID: "i1", URL: "http://172.17.0.1:9100/s?u=__ME__&code=abc123&pwd=9z9z&fid=555&cid=12&mode=302"}
	w := httptest.NewRecorder()
	if !a.servePlaybackFront(w, httptest.NewRequest("GET", "/emby/Videos/i1/stream.mkv", nil), User{Name: "alice"}, x) {
		t.Fatal("managed source not handled")
	}
	loc := w.Header().Get("Location")
	if w.Code != http.StatusFound || !strings.HasPrefix(loc, "https://play.example/s?") || !strings.Contains(loc, "u=alice") || !strings.Contains(loc, "sig=") {
		t.Fatalf("status=%d location=%q", w.Code, loc)
	}
}

func TestPlaybackFrontLeavesUnmanagedSourcesAlone(t *testing.T) {
	p := testPlaybackFront(t, "")
	a := &App{playFront: p}
	for _, x := range []Item{
		{ID: "i1", URL: "https://cdn.example/movie.mkv"},
		{ID: "i2", URL: "http://172.17.0.1:8115/api/?pickcode=abc"},
		{ID: "i3", URL: ""},
	} {
		w := httptest.NewRecorder()
		if a.servePlaybackFront(w, httptest.NewRequest("GET", "/emby/Videos/x/stream", nil), User{Name: "alice"}, x) {
			t.Fatalf("unmanaged source %q was handled", x.URL)
		}
		if w.Header().Get("Location") != "" {
			t.Fatalf("unmanaged source %q redirected", x.URL)
		}
	}
	// API keys never get member-signed URLs.
	x := Item{ID: "i1", URL: "http://172.17.0.1:9100/s?u=__ME__&code=abc123&pwd=9z9z&fid=555&cid=12&mode=302"}
	if a.servePlaybackFront(httptest.NewRecorder(), httptest.NewRequest("GET", "/emby/Videos/i1/stream", nil), User{API: true}, x) {
		t.Fatal("API key must not use member playback rewriting")
	}
}

func TestPlaybackFrontViewerSourcePath(t *testing.T) {
	a := testApp(t)
	p := testPlaybackFront(t, "")
	a.playFront = p
	if _, e := a.db.Exec("INSERT INTO libraries(id,name,path,kind) VALUES('lib1','lib1','/media/lib1','movies')"); e != nil {
		t.Fatal(e)
	}
	raw := "http://172.17.0.1:9100/s?u=__ME__&code=abc123&pwd=9z9z&fid=555&cid=12&mode=302"
	if _, e := a.db.Exec("INSERT INTO items(id,lib,parent,name,kind,path,url,year,seen) VALUES('i1','lib1','lib1','Film','Movie','/media/lib1/Film.strm',?,2020,'g')", raw); e != nil {
		t.Fatal(e)
	}
	x, e := a.item("i1")
	if e != nil {
		t.Fatal(e)
	}
	r := httptest.NewRequest("GET", "http://server:7799/Items/i1", nil)
	src := a.versionSources(x, r, User{ID: "u1", Name: "alice"}, false)[0]
	path, _ := src["Path"].(string)
	if !strings.HasPrefix(path, "https://play.example/s?") || !strings.Contains(path, "u=alice") || !strings.Contains(path, "sig=") || !strings.Contains(path, "exp=") {
		t.Fatalf("Path not rewritten: %q", path)
	}
	if ds, _ := src["DirectStreamUrl"].(string); !strings.HasPrefix(ds, "/Videos/i1/stream.") || strings.Contains(ds, "play.example") {
		t.Fatalf("DirectStreamUrl changed unexpectedly: %q", ds)
	}
	// API-key callers keep the raw STRM carrier.
	apiSrc := a.versionSources(x, r, User{API: true}, false)[0]
	if apiSrc["Path"] != raw {
		t.Fatalf("API path changed: %v", apiSrc["Path"])
	}
}

func TestPlaybackFrontMemberAuthorize(t *testing.T) {
	a := testApp(t)
	uid := "u-alice"
	if _, e := a.db.Exec("INSERT INTO users(id,name,hash,admin,first_admin,max_devices) VALUES(?,?,?,?,0,2)", uid, "alice", "x", 0); e != nil {
		t.Fatal(e)
	}
	if _, e := a.db.Exec("INSERT INTO users(id,name,hash,admin,first_admin,max_devices) VALUES('u-bob','bob','x',1,0,2)"); e != nil {
		t.Fatal(e)
	}
	root := t.TempDir()
	dataDir, cookieDir, gyDir := filepath.Join(root, "member"), filepath.Join(root, "cookies"), filepath.Join(root, "gy")
	for _, d := range []string{filepath.Join(dataDir, "bindings"), cookieDir, filepath.Join(gyDir, "users")} {
		if e := os.MkdirAll(d, 0o700); e != nil {
			t.Fatal(e)
		}
	}
	write := func(path, body string) {
		if e := os.WriteFile(path, []byte(body), 0o600); e != nil {
			t.Fatal(e)
		}
	}
	binding := filepath.Join(dataDir, "bindings", "alice.json")
	write(binding, `{"member":"alice","providers":{"115":{"at":1},"guangya":{"at":2}}}`)
	cookie := filepath.Join(cookieDir, "alice.ck.enc")
	write(cookie, "enc")
	gyUser := filepath.Join(gyDir, "users", "alice.json")
	write(gyUser, `{"generation":"1"}`)

	p := testPlaybackFront(t, gyDir)
	p.memberDataDir, p.cookieDir, p.gyUsersDir = dataDir, cookieDir, filepath.Join(gyDir, "users")
	p.authKey = []byte("0123456789abcdef0123456789abcdef")

	if !p.authorizeMember(a, "alice", "115") || !p.authorizeMember(a, "alice", "guangya") {
		t.Fatal("bound member rejected")
	}
	for _, tc := range []struct{ member, provider string }{
		{"bob", "115"},     // admin
		{"nobody", "115"},  // unknown user
		{"alice", "other"}, // unknown provider
		{"default", "115"},
		{"__ME__", "115"},
		{"alice;drop", "115"},
	} {
		if p.authorizeMember(a, tc.member, tc.provider) {
			t.Fatalf("accepted %q/%q", tc.member, tc.provider)
		}
	}
	// Administrators are blocked by default; ALLOW_ADMIN_PLAY or the
	// allow_admin_play setting enables them once credentials are bound.
	write(filepath.Join(dataDir, "bindings", "bob.json"), `{"member":"bob","providers":{"115":{"at":1}}}`)
	write(filepath.Join(cookieDir, "bob.ck.enc"), "enc")
	if p.authorizeMember(a, "bob", "115") {
		t.Fatal("admin accepted by default")
	}
	if _, e := a.db.Exec("INSERT INTO settings(k,v) VALUES('allow_admin_play','1') ON CONFLICT(k) DO UPDATE SET v=excluded.v"); e != nil {
		t.Fatal(e)
	}
	if !p.authorizeMember(a, "bob", "115") {
		t.Fatal("admin rejected with allow_admin_play setting")
	}
	if _, e := a.db.Exec("DELETE FROM settings WHERE k='allow_admin_play'"); e != nil {
		t.Fatal(e)
	}
	t.Setenv("ALLOW_ADMIN_PLAY", "1")
	if !p.authorizeMember(a, "bob", "115") {
		t.Fatal("admin rejected with ALLOW_ADMIN_PLAY=1")
	}
	t.Setenv("ALLOW_ADMIN_PLAY", "0")
	if p.authorizeMember(a, "bob", "115") {
		t.Fatal("admin accepted with ALLOW_ADMIN_PLAY=0")
	}
	// The environment variable overrides an enabled stored setting.
	if _, e := a.db.Exec("INSERT INTO settings(k,v) VALUES('allow_admin_play','1') ON CONFLICT(k) DO UPDATE SET v=excluded.v"); e != nil {
		t.Fatal(e)
	}
	if p.authorizeMember(a, "bob", "115") {
		t.Fatal("ALLOW_ADMIN_PLAY=0 did not override stored setting")
	}
	if _, e := a.db.Exec("DELETE FROM settings WHERE k='allow_admin_play'"); e != nil {
		t.Fatal(e)
	}

	// Missing credential for one provider only blocks that provider.
	if e := os.Remove(cookie); e != nil {
		t.Fatal(e)
	}
	if p.authorizeMember(a, "alice", "115") || !p.authorizeMember(a, "alice", "guangya") {
		t.Fatal("missing credential not enforced")
	}
	// Symlinked credential is rejected.
	real := filepath.Join(root, "real.enc")
	write(real, "enc")
	if e := os.Symlink(real, cookie); e == nil {
		if p.authorizeMember(a, "alice", "115") {
			t.Fatal("symlink credential accepted")
		}
		os.Remove(cookie)
	}
	write(cookie, "enc")
	// Playback disabled by admin.
	if _, e := a.db.Exec("INSERT INTO user_playback(user_id,allowed) VALUES(?,0)", uid); e != nil {
		t.Fatal(e)
	}
	if p.authorizeMember(a, "alice", "115") {
		t.Fatal("playback-disabled member accepted")
	}
	a.db.Exec("UPDATE user_playback SET allowed=1 WHERE user_id=?", uid)
	// Binding record must name the same member and list the provider.
	write(binding, `{"member":"mallory","providers":{"115":{}}}`)
	if p.authorizeMember(a, "alice", "115") {
		t.Fatal("binding member mismatch accepted")
	}
	write(binding, `{"member":"alice","providers":{"115":{}}}`)
	if p.authorizeMember(a, "alice", "guangya") {
		t.Fatal("unbound provider accepted")
	}

	handler := p.memberAuthHandler(a)
	bearer := "Bearer " + hex.EncodeToString(p.authKey)
	do := func(method, target, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	if w := do("GET", "/internal/member/authorize?member=alice&provider=115", bearer); w.Code != 200 || !strings.Contains(w.Body.String(), `"allowed":true`) {
		t.Fatalf("authorized request failed: %d %s", w.Code, w.Body.String())
	}
	if w := do("GET", "/internal/member/authorize?member=alice&provider=115", "Bearer deadbeef"); w.Code != 403 || !strings.Contains(w.Body.String(), `"allowed":false`) {
		t.Fatalf("bad bearer accepted: %d", w.Code)
	}
	if w := do("GET", "/internal/member/authorize?member=alice&provider=115", ""); w.Code != 403 {
		t.Fatalf("missing bearer accepted: %d", w.Code)
	}
	if w := do("POST", "/internal/member/authorize?member=alice&provider=115", bearer); w.Code != 405 {
		t.Fatalf("POST accepted: %d", w.Code)
	}
	if w := do("GET", "/internal/member/authorize?member=alice&provider=guangya", bearer); w.Code != 403 {
		t.Fatalf("unbound provider allowed: %d", w.Code)
	}
	if w := do("GET", "/Users", bearer); w.Code == 200 {
		t.Fatal("bridge listener must not expose woniu4k API routes")
	}
	if w := do("GET", "/healthz", ""); w.Code != 200 {
		t.Fatalf("healthz failed: %d", w.Code)
	}
}

func TestPlaybackFrontProxyAdapter(t *testing.T) {
	p := testPlaybackFront(t, "")
	var gotPath, gotQuery, gotMethod, gotAuth, gotCookie, gotToken, gotUA, gotRange string
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotMethod = r.URL.Path, r.URL.RawQuery, r.Method
		gotAuth, gotCookie, gotToken = r.Header.Get("Authorization"), r.Header.Get("Cookie"), r.Header.Get("X-Emby-Token")
		gotUA, gotRange = r.Header.Get("User-Agent"), r.Header.Get("Range")
		w.Header().Set("Location", "https://cdn.example/v.mp4?x=1")
		w.WriteHeader(http.StatusFound)
	}))
	defer adapter.Close()
	p.p115Local, p.gyLocal = adapter.URL, adapter.URL
	a := &App{playFront: p}

	req := httptest.NewRequest("GET", "/s?u=alice&code=abc&sig=abc123", nil)
	req.Header.Set("Authorization", "Bearer secret")
	req.Header.Set("Cookie", "sid=1")
	req.Header.Set("X-Emby-Token", "tok")
	req.Header.Set("User-Agent", "test-agent")
	req.Header.Set("Range", "bytes=0-")
	w := httptest.NewRecorder()
	if !a.proxyPlaybackAdapter(w, req) {
		t.Fatal("/s not handled")
	}
	if w.Code != http.StatusFound || w.Header().Get("Location") != "https://cdn.example/v.mp4?x=1" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected proxy response: %d %v", w.Code, w.Header())
	}
	if gotPath != "/s" || gotQuery != req.URL.RawQuery || gotMethod != "GET" || gotUA != "test-agent" || gotRange != "bytes=0-" {
		t.Fatalf("adapter request mismatch: path=%q query=%q method=%q ua=%q range=%q", gotPath, gotQuery, gotMethod, gotUA, gotRange)
	}
	if gotAuth != "" || gotCookie != "" || gotToken != "" {
		t.Fatalf("credentials leaked to adapter: auth=%q cookie=%q token=%q", gotAuth, gotCookie, gotToken)
	}

	// /gy/s goes to the gy adapter; HEAD is forwarded as HEAD.
	req = httptest.NewRequest("HEAD", "/gy/s?u=alice&code=SHARE1&sig=xyz", nil)
	w = httptest.NewRecorder()
	if !a.proxyPlaybackAdapter(w, req) || w.Code != http.StatusFound || gotPath != "/gy/s" || gotMethod != "HEAD" {
		t.Fatalf("gy proxy failed: code=%d path=%q method=%q", w.Code, gotPath, gotMethod)
	}

	// Unrelated paths are left for the normal router.
	if a.proxyPlaybackAdapter(httptest.NewRecorder(), httptest.NewRequest("GET", "/Videos/x/stream", nil)) {
		t.Fatal("unrelated path handled by proxy")
	}
	// Non-GET/HEAD is rejected locally.
	if w := httptest.NewRecorder(); !a.proxyPlaybackAdapter(w, httptest.NewRequest("POST", "/s?sig=x", nil)) || w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST not rejected: %d", w.Code)
	}
	// Missing signature never reaches the adapter.
	before := gotPath
	if w := httptest.NewRecorder(); !a.proxyPlaybackAdapter(w, httptest.NewRequest("GET", "/s?u=alice", nil)) || w.Code != http.StatusForbidden || gotPath != before {
		t.Fatalf("unsigned request not rejected: %d", w.Code)
	}
	// Unconfigured adapter returns 503.
	p.p115Local = ""
	if w := httptest.NewRecorder(); !a.proxyPlaybackAdapter(w, httptest.NewRequest("GET", "/s?sig=x", nil)) || w.Code != http.StatusServiceUnavailable {
		t.Fatalf("unconfigured adapter status %d", w.Code)
	}

	// Adapter redirect to the public host is rejected as a loop.
	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "https://play.example/s?u=alice")
		w.WriteHeader(http.StatusFound)
	}))
	defer loop.Close()
	p.p115Local = loop.URL
	if w := httptest.NewRecorder(); !a.proxyPlaybackAdapter(w, httptest.NewRequest("GET", "/s?sig=x", nil)) || w.Code != http.StatusBadGateway {
		t.Fatalf("redirect loop not rejected: %d", w.Code)
	}

	// Adapter errors and bodies are passed through with their status.
	deny := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad signature", http.StatusForbidden)
	}))
	defer deny.Close()
	p.p115Local = deny.URL
	w = httptest.NewRecorder()
	if !a.proxyPlaybackAdapter(w, httptest.NewRequest("GET", "/s?sig=x", nil)) || w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "bad signature") {
		t.Fatalf("adapter error not forwarded: %d %q", w.Code, w.Body.String())
	}
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("hello"))
	}))
	defer plain.Close()
	p.p115Local = plain.URL
	w = httptest.NewRecorder()
	if !a.proxyPlaybackAdapter(w, httptest.NewRequest("GET", "/s?sig=x", nil)) || w.Code != 200 || w.Body.String() != "hello" {
		t.Fatalf("adapter body not forwarded: %d %q", w.Code, w.Body.String())
	}
}

func TestPlaybackFrontPrewarmResolvesSignedURL(t *testing.T) {
	requests := make(chan *url.URL, 8)
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL
		w.Header().Set("Location", "https://cdn.example/video.mp4")
		w.WriteHeader(http.StatusFound)
	}))
	defer adapter.Close()
	p := testPlaybackFront(t, "")
	p.p115Local = adapter.URL
	p.gyLocal = adapter.URL
	signed, managed := p.rewrite("http://172.17.0.1:9100/s?u=__ME__&code=abc123&pwd=9z9z&fid=555&cid=12&size=1024&mode=302", "alice")
	if !managed || signed == "" {
		t.Fatalf("managed=%v signed=%q", managed, signed)
	}
	p.prewarm(signed)
	select {
	case u := <-requests:
		if u.Path != "/s" || u.Query().Get("u") != "alice" || u.Query().Get("sig") == "" || u.Query().Get("fid") != "555" {
			t.Fatalf("prewarm request = %s", u.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("prewarm did not reach adapter")
	}
	// Guangya signed URLs (/gy/s) are routed to the gy adapter.
	p.prewarm("https://play.example/gy/s?u=alice&code=SHARE1&pwd=pwd1&fid=FID1&size=123456&mode=302&sig=x&exp=1&play=y")
	select {
	case u := <-requests:
		if u.Path != "/gy/s" || u.Query().Get("u") != "alice" || u.Query().Get("fid") != "FID1" {
			t.Fatalf("gy prewarm request = %s", u.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatal("gy prewarm did not reach adapter")
	}
	// Unrelated routes and unconfigured adapters are ignored.
	p.prewarm("https://play.example/other?u=alice")
	p.p115Local = ""
	p.prewarm(signed)
	select {
	case u := <-requests:
		t.Fatalf("unexpected prewarm request: %s", u.String())
	case <-time.After(150 * time.Millisecond):
	}
	waitForPrewarm(t, p, "Succeeded", 2)
	if snap := p.prewarmSnapshot(); snap["Failed"] != int64(0) || snap["Skipped"] != int64(0) || snap["Triggered"] != int64(2) {
		t.Fatalf("prewarm snapshot = %v", snap)
	}
}

func waitForPrewarm(t *testing.T, p *playbackFront, key string, want int64) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if got, _ := p.prewarmSnapshot()[key].(int64); got == want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("prewarm %s = %v, want %d (snapshot %v)", key, p.prewarmSnapshot()[key], want, p.prewarmSnapshot())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestPlaybackFrontPrewarmDeduplicatesInflight(t *testing.T) {
	release := make(chan struct{})
	started := make(chan string, 4)
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- r.URL.Query().Get("fid")
		<-release
		w.Header().Set("Location", "https://cdn.example/video.mp4")
		w.WriteHeader(http.StatusFound)
	}))
	defer adapter.Close()
	p := testPlaybackFront(t, "")
	p.p115Local = adapter.URL
	base := "https://play.example/s?u=alice&code=abc123&pwd=9z9z&fid=555&cid=12&size=1024&mode=302&sig="
	p.prewarm(base + "one&exp=1")
	p.prewarm(base + "two&exp=2")
	select {
	case fid := <-started:
		if fid != "555" {
			t.Fatalf("fid = %s", fid)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("prewarm did not start")
	}
	select {
	case fid := <-started:
		t.Fatalf("duplicate prewarm started: %s", fid)
	case <-time.After(150 * time.Millisecond):
	}
	snap := p.prewarmSnapshot()
	if snap["Triggered"] != int64(1) || snap["InFlight"] != 1 {
		t.Fatalf("snapshot = %v", snap)
	}
	close(release)
	waitForPrewarm(t, p, "Succeeded", 1)
	snap = p.prewarmSnapshot()
	if snap["Succeeded"] != int64(1) || snap["InFlight"] != 0 {
		t.Fatalf("snapshot after release = %v", snap)
	}
}

func TestPlaybackFrontPrewarmBoundsConcurrency(t *testing.T) {
	release := make(chan struct{})
	started := make(chan struct{}, 8)
	var current, peak atomic.Int32
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := current.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		started <- struct{}{}
		<-release
		current.Add(-1)
		w.WriteHeader(http.StatusFound)
	}))
	defer adapter.Close()
	p := testPlaybackFront(t, "")
	p.p115Local = adapter.URL
	for i := 0; i < prewarmConcurrency+2; i++ {
		p.prewarm("https://play.example/s?u=alice&fid=" + strconv.Itoa(100+i) + "&mode=302")
	}
	for i := 0; i < prewarmConcurrency; i++ {
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("prewarm workers did not start")
		}
	}
	waitForPrewarm(t, p, "Skipped", 2)
	select {
	case <-started:
		t.Fatal("prewarm exceeded concurrency bound")
	case <-time.After(150 * time.Millisecond):
	}
	if peak.Load() != int32(prewarmConcurrency) {
		t.Fatalf("peak concurrency = %d", peak.Load())
	}
	close(release)
	waitForPrewarm(t, p, "Succeeded", prewarmConcurrency)
}

func TestPlaybackPrewarmsOnlySelectedVersionAndDetail(t *testing.T) {
	a := testApp(t)
	var uid string
	if e := a.db.QueryRow("SELECT id FROM users LIMIT 1").Scan(&uid); e != nil {
		t.Fatal(e)
	}
	requests := make(chan string, 8)
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Query().Get("fid")
		w.Header().Set("Location", "https://cdn.example/video.mp4")
		w.WriteHeader(http.StatusFound)
	}))
	defer adapter.Close()
	p := testPlaybackFront(t, "")
	p.p115Local = adapter.URL
	a.playFront = p
	if _, e := a.db.Exec("INSERT INTO libraries(id,name,path,kind) VALUES('vlib','test','/media/v','movies')"); e != nil {
		t.Fatal(e)
	}
	for _, row := range []struct{ id, path, fid string }{
		{"v1", "/media/v/Film{tmdb-123}/1080.strm", "111"},
		{"v2", "/media/v/Film{tmdb-123}/2160.strm", "222"},
	} {
		source := "http://172.17.0.1:9100/s?u=__ME__&code=abc123&pwd=9z9z&fid=" + row.fid + "&cid=12&size=1024&mode=302"
		if _, e := a.db.Exec("INSERT INTO items(id,lib,parent,name,kind,path,url,year,seen) VALUES(?,'vlib','vlib','Film','Movie',?,?,2020,'g')", row.id, row.path, source); e != nil {
			t.Fatal(e)
		}
	}
	u := User{ID: uid, Name: "alice", Device: "prewarm-test", Max: 5}
	// PlaybackInfo with MediaSourceId warms only the selected version.
	w := httptest.NewRecorder()
	a.playback(w, httptest.NewRequest("POST", "/Items/v1/PlaybackInfo?MediaSourceId=v2", nil), u, "v1")
	if w.Code != 200 {
		t.Fatalf("playbackinfo: %d %s", w.Code, w.Body.String())
	}
	select {
	case fid := <-requests:
		if fid != "222" {
			t.Fatalf("selected version prewarm fid = %s", fid)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("selected version not prewarmed")
	}
	select {
	case fid := <-requests:
		t.Fatalf("unselected version prewarmed: %s", fid)
	case <-time.After(150 * time.Millisecond):
	}
	// Detail page prewarms its first source without waiting for playback.
	w = httptest.NewRecorder()
	a.single(w, httptest.NewRequest("GET", "/Items/v1", nil), u, "v1")
	if w.Code != 200 {
		t.Fatalf("detail: %d %s", w.Code, w.Body.String())
	}
	select {
	case fid := <-requests:
		if fid != "111" {
			t.Fatalf("detail prewarm fid = %s", fid)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("detail page did not prewarm")
	}
}

func TestPreloadNextPrewarmsPlayback(t *testing.T) {
	a := testApp(t)
	var uid string
	if e := a.db.QueryRow("SELECT id FROM users LIMIT 1").Scan(&uid); e != nil {
		t.Fatal(e)
	}
	requests := make(chan string, 4)
	adapter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL.Query().Get("fid")
		w.Header().Set("Location", "https://cdn.example/video.mp4")
		w.WriteHeader(http.StatusFound)
	}))
	defer adapter.Close()
	p := testPlaybackFront(t, "")
	p.p115Local = adapter.URL
	a.playFront = p
	a.probes.running = 1 // hold metadata probes so only prewarm runs
	if _, e := a.db.Exec("INSERT INTO libraries(id,name,path,kind) VALUES('elib','test','/media/e','shows')"); e != nil {
		t.Fatal(e)
	}
	for _, v := range []struct {
		id, parent, kind string
		season, episode  int
		fid              string
	}{
		{"series", "elib", "Series", 0, 0, ""},
		{"s1", "series", "Season", 1, 0, ""},
		{"s2", "series", "Season", 2, 0, ""},
		{"e1", "s1", "Episode", 1, 1, "111"},
		{"e2", "s2", "Episode", 2, 1, "222"},
	} {
		source := "https://example.com/video"
		if v.fid != "" {
			source = "http://172.17.0.1:9100/s?u=__ME__&code=abc123&pwd=9z9z&fid=" + v.fid + "&cid=12&size=1024&mode=302"
		}
		if _, e := a.db.Exec("INSERT INTO items(id,lib,parent,name,kind,path,url,season,episode,seen) VALUES(?,'elib',?,?,?,?,?,?,?,'g')", v.id, v.parent, v.id, v.kind, "/media/"+v.id, source, v.season, v.episode); e != nil {
			t.Fatal(e)
		}
	}
	x, e := a.item("e1")
	if e != nil {
		t.Fatal(e)
	}
	tokenValue := "preload-next-token"
	if _, e := a.db.Exec("INSERT INTO tokens(hash,user_id,device,expires) VALUES(?,?,?,?)", digest(tokenValue), uid, "preload-device", time.Now().Add(time.Hour).Unix()); e != nil {
		t.Fatal(e)
	}
	r := httptest.NewRequest("GET", "/Videos/e1/stream", nil)
	r.Header.Set("X-Emby-Token", tokenValue)
	a.preloadNext(x, r)
	if len(a.probes.queue) != 1 || a.probes.queue[0].x.ID != "e2" {
		t.Fatal("next episode probe missing")
	}
	select {
	case fid := <-requests:
		if fid != "222" {
			t.Fatalf("next episode prewarm fid = %s", fid)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("next episode not prewarmed")
	}
}
