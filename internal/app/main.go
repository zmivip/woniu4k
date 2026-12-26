package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"golang.org/x/crypto/bcrypt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"woniu4k/internal/licensesdk"
)

// assets holds the embedded web assets (web/strings, web/manifest.json) passed
// in by the root main package, where the //go:embed directive lives.
var assets fs.FS

type M = map[string]any

// Args is a list of bound SQL parameters (placeholders are always ?).
type Args = []any
type App struct {
	scanControlMu sync.Mutex
	scanResume    chan struct{}
	pages         pageCache
	cursorSecret  string
	proxyDebug    proxyDebugState
	activity      activityState
	probes        probeState
	db            *Database
	write         sync.Mutex
	libraryConfig sync.Mutex
	scan          sync.RWMutex
	jobs          libraryJobQueue
	playing       sync.Mutex
	loginMu       sync.Mutex
	attempts      map[string][]time.Time
	loginFails    map[string]*loginFailState
	serverID      string
	playFront     *playbackFront
	member        *memberCenter
	ops           opsState
	tmdb          tmdbState
}
type User struct {
	ID     string
	Name   string
	Hash   string
	Admin  bool
	First  bool
	Max    int
	API    bool
	Device string
	Scopes string
}

type loginFailState struct {
	count int
	last  time.Time
	until time.Time
}

const (
	tokenTTL         = 7 * 24 * time.Hour
	tokenRenewWindow = tokenTTL / 2
	loginIPLimit     = 15
	loginFailFree    = 5
	loginFailWindow  = 15 * time.Minute
)

// apiScope reports whether an API key carries the named scope (read is the
// implicit base capability; user and scan must be granted explicitly).
func (u User) apiScope(scope string) bool {
	if !u.API {
		return false
	}
	for _, s := range strings.Split(u.Scopes, ",") {
		if strings.TrimSpace(s) == scope {
			return true
		}
	}
	return false
}

// normalizeAPIKeyScopes validates a comma-separated scope list. Empty input
// defaults to read-only; unknown scopes are rejected.
func normalizeAPIKeyScopes(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "read", nil
	}
	seen := map[string]bool{}
	out := []string{}
	for _, s := range strings.Split(raw, ",") {
		s = strings.ToLower(strings.TrimSpace(s))
		if s == "" {
			continue
		}
		if s != "read" && s != "user" && s != "scan" {
			return "", errors.New("无效的权限范围：" + s)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return "read", nil
	}
	return strings.Join(out, ","), nil
}

func tokenDeviceBindingEnabled() bool { return envOn("TOKEN_BIND_DEVICE") }

func id() string {
	b := make([]byte, 16)
	if _, e := rand.Read(b); e != nil {
		panic(e)
	}
	return hex.EncodeToString(b)
}
func digest(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func must(e error) {
	if e != nil {
		log.Fatal(e)
	}
}

// logErr logs a non-fatal failure that must not change the request outcome
// (best-effort bookkeeping, cleanup or audit writes).
func logErr(op string, e error) {
	if e != nil {
		log.Printf("%s: %v", op, e)
	}
}

// portalURL returns the EmbyHub user portal address. The built-in web UI has
// been removed; "/" redirects here. Set PORTAL_URL explicitly (recommended),
// otherwise derive port 10308 on the same host as the request.
func portalURL(r *http.Request) string {
	if v := strings.TrimSpace(os.Getenv("PORTAL_URL")); v != "" {
		return v
	}
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" {
		return "/"
	}
	return "http://" + net.JoinHostPort(host, "10308") + "/"
}
func (a *App) init() {
	if e := migrateSchema(a.db); e != nil {
		log.Fatal(e)
	}
	a.tmdbInit()
	must(a.db.QueryRow("SELECT v FROM settings WHERE k='image_secret'").Scan(&a.cursorSecret))
	if os.Getenv("SCHEMA_ONLY") == "1" {
		return
	}
	_, scanResetErr := a.db.Exec("UPDATE libraries SET status='interrupted',error='服务重启，请重新扫描' WHERE status='scanning'")
	logErr("reset interrupted library scans", scanResetErr)
	var n int
	must(a.db.QueryRow("SELECT count(*) FROM users").Scan(&n))
	if n == 0 {
		p := os.Getenv("ADMIN_PASSWORD")
		if len(p) < 12 {
			log.Fatal("ADMIN_PASSWORD must contain at least 12 characters")
		}
		h, e := bcrypt.GenerateFromPassword([]byte(p), 12)
		must(e)
		_, e = a.db.Exec("INSERT INTO users VALUES(?,?,?,?,?,?)", id(), "admin", string(h), 1, 1, 5)
		must(e)
	}
	if k := os.Getenv("BOOTSTRAP_API_KEY"); k != "" {
		var initialized string
		e := a.db.QueryRow("SELECT v FROM settings WHERE k='key_initialized'").Scan(&initialized)
		if e == sql.ErrNoRows {
			_, e = a.db.Exec("INSERT INTO api_keys(id,name,hash,created,scopes) VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING", id(), "NanShare", digest(k), time.Now().Unix(), "read,user,scan")
			must(e)
			_, e = a.db.Exec("INSERT INTO settings VALUES('key_initialized','1')")
			must(e)
		}
	}
	a.logExec("initialize server id", "INSERT INTO settings VALUES('server_id',?) ON CONFLICT DO NOTHING", id())
	must(a.db.QueryRow("SELECT v FROM settings WHERE k='server_id'").Scan(&a.serverID))
}
func respond(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	logErr("encode json response", json.NewEncoder(w).Encode(v))
}
func fail(w http.ResponseWriter, status int, s string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	logErr("encode error response", json.NewEncoder(w).Encode(M{"error": s, "Message": s}))
}
func body(w http.ResponseWriter, r *http.Request, v any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if e := json.NewDecoder(r.Body).Decode(v); e != nil {
		fail(w, 400, "无效 JSON")
		return false
	}
	return true
}
func q(r *http.Request, k string) string {
	for key, v := range r.URL.Query() {
		if strings.EqualFold(key, k) && len(v) > 0 {
			return v[0]
		}
	}
	return ""
}

var authField = regexp.MustCompile(`(?i)(Token|DeviceId|Client|Device|Version)\s*=\s*"([^"]*)"`)

func field(r *http.Request, k string) string {
	for _, value := range []string{r.Header.Get("X-Emby-Authorization"), r.Header.Get("Authorization"), q(r, "X-Emby-Authorization")} {
		for _, v := range authField.FindAllStringSubmatch(value, -1) {
			if strings.EqualFold(v[1], k) {
				return v[2]
			}
		}
	}
	return ""
}
func token(r *http.Request) string {
	for _, s := range []string{r.Header.Get("X-Emby-Token"), r.Header.Get("X-MediaBrowser-Token"), q(r, "api_key"), q(r, "X-Emby-Token"), q(r, "X-MediaBrowser-Token"), field(r, "Token"), r.Header.Get("X-Emby-Api-Key"), q(r, "X-Emby-Api-Key")} {
		if s != "" {
			return s
		}
	}
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}
func device(r *http.Request) string {
	for _, s := range []string{field(r, "DeviceId"), q(r, "DeviceId"), q(r, "X-Emby-Device-Id"), r.Header.Get("X-Emby-Device-Id")} {
		if s != "" {
			return s
		}
	}
	return ""
}

// dummyPasswordHash is compared for unknown usernames so login timing does
// not reveal whether an account exists.
var dummyPasswordHash = []byte("$2a$12$R9h/cIPz0gi.URNNX3kh2OPST9/PgBkqquzi.Ss7KIUgO2t0jWMUW")

// clientIP returns the rate-limit key. Forwarded headers are only trusted
// when the direct peer is a loopback or private reverse proxy.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	host = strings.Trim(strings.TrimSpace(host), "[]")
	ip := net.ParseIP(host)
	if ip != nil && (ip.IsLoopback() || ip.IsPrivate()) {
		if real := strings.Trim(strings.TrimSpace(r.Header.Get("X-Real-IP")), "[]"); real != "" {
			if v := net.ParseIP(real); v != nil {
				return v.String()
			}
		}
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				if v := net.ParseIP(strings.Trim(strings.TrimSpace(parts[i]), "[]")); v != nil {
					return v.String()
				}
			}
		}
	}
	if ip != nil {
		return ip.String()
	}
	return host
}

// pruneAttemptsLocked drops rate-limit buckets whose newest attempt is older
// than the one-minute window so idle client addresses do not accumulate.
func (a *App) pruneAttemptsLocked(now time.Time) {
	for key, ts := range a.attempts {
		keep := ts[:0]
		for _, t := range ts {
			if now.Sub(t) < time.Minute {
				keep = append(keep, t)
			}
		}
		if len(keep) == 0 {
			delete(a.attempts, key)
		} else {
			a.attempts[key] = keep
		}
	}
	for key, st := range a.loginFails {
		if now.Sub(st.last) > loginFailWindow && !now.Before(st.until) {
			delete(a.loginFails, key)
		}
	}
}

// recordLoginFailure records a failed credential check against both the client
// IP bucket and the account backoff state.
func (a *App) recordLoginFailure(ip, username string, now time.Time) {
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	a.pruneAttemptsLocked(now)
	if a.attempts == nil {
		a.attempts = map[string][]time.Time{}
	}
	recent := make([]time.Time, 0, len(a.attempts[ip])+1)
	for _, t := range a.attempts[ip] {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	a.attempts[ip] = append(recent, now)
	if username == "" {
		return
	}
	if a.loginFails == nil {
		a.loginFails = map[string]*loginFailState{}
	}
	st := a.loginFails[username]
	if st == nil || now.Sub(st.last) > loginFailWindow {
		st = &loginFailState{}
		a.loginFails[username] = st
	}
	st.count++
	st.last = now
	if st.count >= loginFailFree {
		shift := st.count - loginFailFree
		if shift > 4 {
			shift = 4
		}
		backoff := 30 * time.Second << shift
		if backoff > 5*time.Minute {
			backoff = 5 * time.Minute
		}
		st.until = now.Add(backoff)
	}
}

func (a *App) clearLoginFailure(username string) {
	if username == "" {
		return
	}
	a.loginMu.Lock()
	delete(a.loginFails, username)
	a.loginMu.Unlock()
}

func (a *App) loginLocked(username string, now time.Time) bool {
	if username == "" {
		return false
	}
	a.loginMu.Lock()
	defer a.loginMu.Unlock()
	if st := a.loginFails[username]; st != nil && now.Before(st.until) {
		return true
	}
	return false
}

func (a *App) auth(r *http.Request) (User, error) {
	var u User
	t := token(r)
	if t == "" {
		return u, errors.New("missing token")
	}
	now := time.Now()
	var expires int64
	e := a.db.QueryRow(`SELECT u.id,u.name,u.hash,u.admin,u.first_admin,u.max_devices,t.device,t.expires FROM users u JOIN tokens t ON t.user_id=u.id WHERE t.hash=? AND t.expires>?`, digest(t), now.Unix()).Scan(&u.ID, &u.Name, &u.Hash, &u.Admin, &u.First, &u.Max, &u.Device, &expires)
	if e == nil {
		if reason := a.memberBlocked(u); reason != "" {
			return u, errors.New(reason)
		}
		if tokenDeviceBindingEnabled() {
			if reqDev := device(r); reqDev != "" && u.Device != "" && reqDev != u.Device {
				return u, errors.New("设备与令牌不匹配")
			}
		}
		if expires-now.Unix() < int64(tokenRenewWindow/time.Second) {
			_, renewErr := a.db.Exec("UPDATE tokens SET expires=? WHERE hash=?", now.Add(tokenTTL).Unix(), digest(t))
			logErr("renew token", renewErr)
		}
		return u, nil
	}
	var key, scopes string
	e = a.db.QueryRow("SELECT id, scopes FROM api_keys WHERE hash=?", digest(t)).Scan(&key, &scopes)
	if e == nil {
		u.API = true
		u.Scopes = scopes
		return u, nil
	}
	return u, e
}
func (a *App) userDTO(u User) M {
	disabled := false
	enableAllFolders := true
	enabledFolders := []string{}
	if !u.Admin && !u.First && !u.API {
		disabled = a.memberProfile(u.ID).Disabled
		if pol, ok := a.userFolderPolicy(u.ID); ok {
			enableAllFolders = pol.EnableAll
			if !pol.EnableAll {
				for id := range pol.Folders {
					enabledFolders = append(enabledFolders, id)
				}
				sort.Strings(enabledFolders)
			}
		} else {
			enableAllFolders = false
			if set, restricted := a.memberAllowedLibrarySet(u); restricted {
				for id := range set {
					enabledFolders = append(enabledFolders, id)
				}
				sort.Strings(enabledFolders)
			}
		}
	}
	return M{"Id": u.ID, "Name": u.Name, "ServerId": a.serverID, "HasPassword": true, "HasConfiguredPassword": true, "HasConfiguredEasyPassword": false,
		"Policy": M{"IsAdministrator": u.Admin, "IsDisabled": disabled, "IsHidden": true, "IsHiddenRemotely": true, "IsHiddenFromUnusedDevices": true,
			"EnableMediaPlayback": a.canPlay(u.ID), "EnableVideoPlaybackTranscoding": false, "EnableAudioPlaybackTranscoding": false, "EnablePlaybackRemuxing": false,
			"EnableContentDeletion": false, "EnableContentDownloading": false, "EnableSubtitleDownloading": false, "EnableSubtitleManagement": false, "EnableSyncTranscoding": false,
			"EnableAllFolders": enableAllFolders, "EnableAllDevices": true, "EnableAllChannels": false, "EnableRemoteAccess": true,
			"EnableRemoteControlOfOtherUsers": false, "EnableSharedDeviceControl": false, "EnableLiveTvAccess": false, "EnableLiveTvManagement": false,
			"EnablePublicSharing": false, "EnableMediaConversion": false, "EnableUserPreferenceAccess": false,
			"BlockedTags": []string{}, "IncludeTags": []string{}, "AccessSchedules": []M{}, "BlockUnratedItems": []string{}, "EnabledFolders": enabledFolders, "EnabledDevices": []string{}, "EnabledChannels": []string{}, "ExcludedSubFolders": []string{}, "EnableContentDeletionFromFolders": []string{},
			"RemoteClientBitrateLimit": 0, "InvalidLoginAttemptCount": 0, "SimultaneousStreamLimit": u.Max},
		"Configuration": M{"OrderedViews": a.orderedViewsFor(u), "DisplayMissingEpisodes": false, "PlayDefaultAudioTrack": true, "SubtitleMode": "Smart",
			"LatestItemsExcludes": []string{}, "MyMediaExcludes": []string{}, "HidePlayedInLatest": false, "HidePlayedInMoreLikeThis": false, "HidePlayedInSuggestions": false,
			"RememberAudioSelections": false, "RememberSubtitleSelections": false, "EnableNextEpisodeAutoPlay": true, "ResumeRewindSeconds": 0, "IntroSkipMode": "ShowButton", "EnableLocalPassword": false},
		"FirstAdmin": u.First, "MaxDevices": u.Max, "Disabled": disabled}
}

// Some clients join an /emby base URL with an already prefixed API path.
func embyPath(p string) string {
	// Normalize duplicate API separators without redirecting POST requests.
	for strings.Contains(p, "//") {
		p = strings.ReplaceAll(p, "//", "/")
	}
	p = strings.TrimRight(p, "/")
	for strings.HasPrefix(strings.ToLower(p), "/emby/") {
		p = p[5:]
	}
	return p
}
func (a *App) login(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		fail(w, 405, "POST required")
		return
	}
	a.loginMu.Lock()
	now := time.Now()
	a.pruneAttemptsLocked(now)
	ip := clientIP(r)
	ts := a.attempts[ip]
	recent := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) >= loginIPLimit {
		a.loginMu.Unlock()
		a.authWarning(r, "", "登录过于频繁")
		fail(w, 429, "登录过于频繁，请稍后再试")
		return
	}
	if a.attempts == nil {
		a.attempts = map[string][]time.Time{}
	}
	a.attempts[ip] = recent
	a.loginMu.Unlock()
	var b loginCredentials
	if !loginBody(w, r, &b) {
		return
	}
	userKey := strings.ToLower(strings.TrimSpace(b.Username))
	if a.loginLocked(userKey, time.Now()) {
		a.authWarning(r, b.Username, "登录过于频繁")
		fail(w, 429, "登录过于频繁，请稍后再试")
		return
	}
	var u User
	e := a.db.QueryRow("SELECT id,name,hash,admin,first_admin,max_devices FROM users WHERE lower(name)=lower(?)", b.Username).Scan(&u.ID, &u.Name, &u.Hash, &u.Admin, &u.First, &u.Max)
	if e != nil {
		// Equalize timing for unknown accounts; the dummy comparison result is unused.
		_ = bcrypt.CompareHashAndPassword(dummyPasswordHash, []byte(b.Pw))
		reason := "密码错误"
		if e == sql.ErrNoRows {
			reason = "用户不存在"
		} else {
			reason = "用户查询失败"
		}
		a.recordLoginFailure(ip, userKey, time.Now())
		a.authWarning(r, b.Username, reason)
		fail(w, 401, "用户名或密码错误")
		return
	}
	if bcrypt.CompareHashAndPassword([]byte(u.Hash), []byte(b.Pw)) != nil {
		a.recordLoginFailure(ip, userKey, time.Now())
		a.authWarning(r, b.Username, "密码错误")
		fail(w, 401, "用户名或密码错误")
		return
	}
	if reason := a.memberBlocked(u); reason != "" {
		a.authWarning(r, b.Username, reason)
		fail(w, 403, reason)
		return
	}
	a.clearLoginFailure(userKey)
	d := device(r)
	if d == "" {
		d = id()
	}
	t := id() + id()
	_, e = a.db.Exec("INSERT INTO tokens VALUES(?,?,?,?)", digest(t), u.ID, d, time.Now().Add(tokenTTL).Unix())
	if e != nil {
		fail(w, 500, "登录写入失败")
		return
	}
	a.logExec("update last login", "INSERT INTO user_logins VALUES(?,?) ON CONFLICT(user_id) DO UPDATE SET last_login=excluded.last_login", u.ID, time.Now().Unix())
	a.loginSuccess(r, u, d)
	respond(w, M{"User": a.userDTO(u), "AccessToken": t, "ServerId": a.serverID, "SessionInfo": a.loginSession(r, u, d)})
}
func (a *App) serverInfo() M {
	return M{"Id": a.serverID, "ServerName": a.displayName(), "Notice": a.siteNotice(), "Version": "4.8.0.80", "OperatingSystem": "Linux", "ProductName": "woniu4k STRM", "LocalAddress": os.Getenv("PUBLIC_URL"), "WanAddress": os.Getenv("PUBLIC_URL"), "LocalAddresses": []string{os.Getenv("PUBLIC_URL")}, "RemoteAddresses": []string{os.Getenv("PUBLIC_URL")}, "StartupWizardCompleted": true, "SupportsLibraryMonitor": false, "HasUpdateAvailable": false}
}
func (a *App) serve(w http.ResponseWriter, r *http.Request) {
	if done := a.beginProxyDebug(&w, r); done != nil {
		defer done()
	}
	if isVideoRequest(r.URL.Path) || strings.Contains(strings.ToLower(r.URL.Path), "/playbackinfo") {
		tracked := &errorResponse{ResponseWriter: w, status: 200}
		w = tracked
		started := time.Now()
		defer func() {
			if tracked.status >= 400 {
				a.recordError(r, "播放请求错误", fmt.Sprintf("%s %s · HTTP %d · 耗时 %s · %s", r.Method, r.URL.Path, tracked.status, time.Since(started), tracked.detail.String()))
			}
		}()
	}
	if client := strings.ToLower(r.UserAgent()); strings.Contains(client, "lenna") || strings.Contains(client, "infuse") || strings.Contains(client, "senplayer") {
		tracked := &clientResponse{ResponseWriter: w, status: 200}
		w = tracked
		started := time.Now()
		defer func() {
			log.Printf("client request ua=%q method=%s path=%q status=%d duration=%s", r.UserAgent(), r.Method, r.URL.Path, tracked.status, time.Since(started))
		}()
	}
	origin := r.Header.Get("Origin")
	if corsOriginAllowed(origin) {
		w.Header().Set("Access-Control-Allow-Origin", origin)
		if origin == "emby-local://app" {
			w.Header().Set("Access-Control-Allow-Credentials", "true")
		}
		if r.Header.Get("Access-Control-Request-Private-Network") == "true" {
			w.Header().Set("Access-Control-Allow-Private-Network", "true")
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, DELETE, PATCH, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Accept, Accept-Language, Content-Type, Authorization, Cache-Control, Origin, OriginToken, Pragma, Range, If-Modified-Since, If-None-Match, X-Emby-Language, X-Emby-Authorization, X-Emby-Token, X-MediaBrowser-Token, X-Emby-Client, X-Emby-Client-Version, X-Emby-Device-Id, X-Emby-Device-Name, X-Emby-Api-Key")
		w.Header().Set("Access-Control-Expose-Headers", "Content-Length, Content-Range, Accept-Ranges")
	}
	w.Header().Add("Vary", "Origin")
	w.Header().Set("Cross-Origin-Resource-Policy", "cross-origin")
	if r.Method == "OPTIONS" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	p := embyPath(r.URL.Path)
	l := strings.ToLower(p)
	if strings.Contains(l, "/download") || strings.Contains(l, "/subtitles") || strings.HasPrefix(l, "/sync") {
		fail(w, 403, "下载媒体与字幕已禁用")
		return
	}
	if l == "/health" {
		var v int
		if e := a.db.QueryRow("SELECT 1").Scan(&v); e != nil {
			fail(w, 503, "database unavailable")
			return
		}
		respond(w, M{"status": "ok"})
		return
	}
	if l == "/system/ping" {
		w.Header().Set("Content-Type", "text/plain")
		writeBytes(w, []byte("Emby Server"))
		return
	}
	if l == "/system/info/public" {
		respond(w, a.serverInfo())
		return
	}
	if l == "/users/authenticatebyname" {
		a.login(w, r)
		return
	}
	if strings.HasPrefix(l, "/web/strings/") {
		if r.Method != "GET" && r.Method != "HEAD" {
			fail(w, 405, "GET or HEAD required")
			return
		}
		name := strings.TrimPrefix(l, "/web/strings/")
		if strings.Contains(name, "/") || !strings.HasSuffix(name, ".json") {
			fail(w, 404, "Resource not found")
			return
		}
		entries, err := fs.ReadDir(assets, "web/strings")
		if err != nil {
			logErr("read embedded web strings", err)
		}
		for _, entry := range entries {
			if !entry.IsDir() && strings.EqualFold(entry.Name(), name) {
				b, err := fs.ReadFile(assets, "web/strings/"+entry.Name())
				if err != nil {
					fail(w, 404, "Resource not found")
					return
				}
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				if r.Method == "GET" {
					writeBytes(w, b)
				}
				return
			}
		}
		fail(w, 404, "Resource not found")
		return
	}
	if l == "/web/manifest.json" && (r.Method == "GET" || r.Method == "HEAD") {
		respond(w, M{"name": a.displayName(), "short_name": "Emby", "start_url": "index.html", "display": "standalone", "icons": []M{}})
		return
	}
	if l == "/users/public" {
		respond(w, []M{})
		return
	}
	if p == "" || l == "/web" || l == "/web/index.html" || l == "/web/dashboard.html" || l == "/index.html" {
		http.Redirect(w, r, portalURL(r), http.StatusFound)
		return
	}
	if l == "/member" || l == "/portal" || strings.HasPrefix(l, "/member/") || l == "/files" || strings.HasPrefix(l, "/files/") || strings.HasPrefix(l, "/api/files") || strings.HasPrefix(l, "/webplayer") {
		fail(w, 404, "Resource not found")
		return
	}
	if l == "/auth/playback" {
		a.checkPlayback(w, r)
		return
	}
	if a.taggedImage(w, r, p) {
		return
	}
	if a.proxyPlaybackAdapter(w, r) {
		return
	}
	u, e := a.auth(r)
	if e != nil {
		a.authWarning(r, "", "令牌缺失、无效或已过期")
		fail(w, 401, "请先登录")
		return
	}
	if a.compatRoute(w, r, u, p) {
		return
	}
	if a.imageUploadRoute(w, r, u, p) {
		return
	}
	if a.browseRoute(w, r, u, p) {
		return
	}
	if strings.HasPrefix(l, "/admin/") {
		if !u.Admin || u.API {
			fail(w, 403, "需要管理员账号")
			return
		}
		a.admin(w, r, u, l)
		return
	}
	if l == "/system/endpoint" {
		serveEndpoint(w, r)
		return
	}
	if l == "/system/info" {
		respond(w, a.serverInfo())
		return
	}
	if l == "/auth/keys" {
		if !u.Admin {
			fail(w, 403, "无权限")
			return
		}
		a.admin(w, r, u, "/admin/keys")
		return
	}
	if l == "/users/me" {
		if u.API {
			fail(w, 403, "API key has no user")
			return
		}
		respond(w, a.userDTO(u))
		return
	}
	if l == "/users" {
		if !u.Admin && !u.apiScope("user") {
			fail(w, 403, "无权限")
			return
		}
		respond(w, a.users())
		return
	}
	if l == "/sessions/logout" {
		_, e := a.db.Exec("DELETE FROM tokens WHERE hash=?", digest(token(r)))
		if e != nil {
			log.Printf("logout token revoke failed: %v", e)
			fail(w, 500, "退出登录失败")
			return
		}
		w.WriteHeader(204)
		return
	}
	if l == "/library/virtualfolders" {
		respond(w, a.librariesFor(u))
		return
	}
	if l == "/library/refresh" && r.Method == "POST" {
		if !u.Admin && !u.apiScope("scan") {
			fail(w, 403, "无权限")
			return
		}
		go a.scanAll()
		w.WriteHeader(204)
		return
	}
	if l == "/items/counts" {
		m := M{}
		allowed, restricted := a.memberAllowedLibrarySet(u)
		for k, v := range map[string]string{"MovieCount": "Movie", "EpisodeCount": "Episode", "SeriesCount": "Series"} {
			var n int
			if restricted {
				where, args := memberScopeLibraries("kind=?", Args{v}, allowed)
				logErr("count items", a.db.QueryRow("SELECT count(*) FROM items WHERE "+where, args...).Scan(&n))
			} else {
				logErr("count items", a.db.QueryRow("SELECT count(*) FROM items WHERE kind=?", v).Scan(&n))
			}
			m[k] = n
		}
		respond(w, m)
		return
	}
	if l == "/sessions" {
		respond(w, a.sessionsFor(u))
		return
	}
	if strings.HasPrefix(l, "/sessions/") && !strings.HasPrefix(l, "/sessions/playing") {
		s := strings.Split(l, "/")
		if len(s) >= 3 && s[2] != "" {
			sid := s[2]
			if len(s) == 5 && s[3] == "playing" && s[4] == "stop" {
				a.sessionStop(w, r, u, sid)
				return
			}
			if len(s) == 4 && s[3] == "command" {
				a.sessionCommand(w, r, u, sid)
				return
			}
		}
	}
	if strings.HasPrefix(l, "/sessions/playing") {
		if u.API {
			fail(w, 403, "播放需要用户令牌")
			return
		}
		var b struct {
			ItemId        string
			PositionTicks *clientTicks
			RunTimeTicks  clientTicks
			MediaSourceId string
		}
		if !body(w, r, &b) {
			return
		}
		if b.ItemId == "" {
			b.ItemId = b.MediaSourceId
		}
		if b.ItemId == "" {
			if err := a.db.QueryRow("SELECT item FROM plays WHERE user_id=? AND device=?", u.ID, u.Device).Scan(&b.ItemId); err != nil && !errors.Is(err, sql.ErrNoRows) {
				logErr("load playing item", err)
			}
		}
		stopped := l == "/sessions/playing/stopped"
		var x Item
		haveItem := false
		if b.ItemId != "" {
			got, err := a.item(b.ItemId)
			if err != nil {
				if !stopped {
					fail(w, 404, "媒体不存在")
					return
				}
			} else if !a.memberSeeLibrary(u, got.Lib) {
				if !stopped {
					fail(w, 403, "媒体不存在")
					return
				}
			} else {
				x, haveItem = got, true
			}
		}
		if stopped {
			a.logExec("delete plays on playback stop", "DELETE FROM plays WHERE user_id=? AND device=?", u.ID, u.Device)
		} else if e := a.reserve(u, b.ItemId); e != nil {
			fail(w, 403, e.Error())
			return
		}
		if haveItem {
			if !stopped {
				a.logPlayback(r, u, x)
				if l == "/sessions/playing" {
					a.scheduleNext(x, r)
				}
			}
			if b.PositionTicks != nil {
				a.playbackProgress(u, b.ItemId, int64(*b.PositionTicks), int64(b.RunTimeTicks))
			}
			a.updatePlaybackActivity(u, b.ItemId, stopped)
			if stopped {
				a.emitPlaybackStop(r, u, x)
			}
			if b.PositionTicks != nil {
				_, e := a.db.Exec("INSERT INTO userdata(user_id,item,position) VALUES(?,?,?) ON CONFLICT(user_id,item) DO UPDATE SET position=excluded.position", u.ID, b.ItemId, max(int64(*b.PositionTicks), 0))
				logErr("save playback position", e)
			}
			_, e := a.db.Exec("INSERT INTO resume_activity VALUES(?,?,?) ON CONFLICT(user_id,item) DO UPDATE SET updated=excluded.updated", u.ID, b.ItemId, time.Now().UnixNano())
			logErr("save resume activity", e)
		}
		w.WriteHeader(204)
		return
	}
	if strings.HasPrefix(l, "/users/") {
		s := strings.Split(p, "/")
		if len(s) >= 3 {
			uid := s[2]
			if !u.Admin && !u.apiScope("user") && uid != u.ID {
				fail(w, 403, "无权限")
				return
			}
			if len(s) == 3 {
				var x User
				e := a.db.QueryRow("SELECT id,name,hash,admin,first_admin,max_devices FROM users WHERE id=?", uid).Scan(&x.ID, &x.Name, &x.Hash, &x.Admin, &x.First, &x.Max)
				if e != nil {
					fail(w, 404, "用户不存在")
					return
				}
				respond(w, a.userDTO(x))
				return
			}
			switch strings.ToLower(s[3]) {
			case "password":
				a.password(w, r, u, uid)
				return
			case "views":
				libs := a.libraryDTOsFor(u)
				respond(w, M{"Items": libs, "TotalRecordCount": len(libs)})
				return
			case "items":
				if len(s) > 4 && strings.ToLower(s[4]) != "latest" && strings.ToLower(s[4]) != "resume" {
					a.single(w, r, u, s[4])
					return
				}
				a.items(w, r, u, strings.HasSuffix(l, "/latest"))
				return
			}
		}
	}
	if l == "/items" || l == "/items/resume" {
		a.items(w, r, u, false)
		return
	}
	if strings.HasPrefix(l, "/items/") {
		s := strings.Split(p, "/")
		if len(s) == 3 {
			a.single(w, r, u, s[2])
			return
		}
		if len(s) > 3 {
			switch strings.ToLower(s[3]) {
			case "refreshmediainfo":
				a.probeMedia(w, r, u, s[2])
				return
			case "similar":
				a.similar(w, r, u, s[2])
				return
			case "playbackinfo":
				a.playback(w, r, u, s[2])
				return
			case "images":
				a.poster(w, r, u, s[2])
				return
			case "refresh":
				if !u.Admin && !u.apiScope("scan") {
					fail(w, 403, "无权限")
					return
				}
				go a.scanAll()
				w.WriteHeader(204)
				return
			}
		}
	}
	if strings.HasPrefix(l, "/videos/") {
		s := strings.Split(p, "/")
		if len(s) >= 4 && (strings.HasPrefix(strings.ToLower(s[3]), "stream") || strings.EqualFold(s[3], "original")) {
			a.stream(w, r, u, s[2])
			return
		}
		fail(w, 400, "不支持转码或 HLS，请选择直接播放")
		return
	}
	if strings.HasPrefix(l, "/shows/") {
		s := strings.Split(p, "/")
		if len(s) > 3 {
			r.URL.RawQuery = r.URL.Query().Encode() + "&ParentId=" + url.QueryEscape(s[2])
			a.items(w, r, u, false)
			return
		}
	}
	fail(w, 404, "未实现此接口")
}
func (a *App) users() []M {
	out := []M{}
	rows, e := a.db.Query("SELECT id,name,hash,admin,first_admin,max_devices FROM users ORDER BY first_admin DESC,name")
	if e != nil {
		return out
	}
	defer closeQuietly(rows)
	for rows.Next() {
		var u User
		if rows.Scan(&u.ID, &u.Name, &u.Hash, &u.Admin, &u.First, &u.Max) == nil {
			dto := a.userDTO(u)
			var last int64
			if err := a.db.QueryRow("SELECT last_login FROM user_logins WHERE user_id=?", u.ID).Scan(&last); err != nil && !errors.Is(err, sql.ErrNoRows) {
				logErr("load last login", err)
			}
			// Emby clients (and EmbyHub) parse LastLoginDate as an ISO-8601
			// timestamp; omit it for users that have never logged in.
			if last > 0 {
				dto["LastLoginDate"] = time.Unix(last, 0).UTC().Format("2006-01-02T15:04:05.0000000Z")
			}
			out = append(out, dto)
		}
	}
	return out
}
func (a *App) password(w http.ResponseWriter, r *http.Request, u User, uid string) {
	if r.Method != "POST" {
		fail(w, 405, "POST required")
		return
	}
	if !u.Admin && !u.apiScope("user") && uid != u.ID {
		fail(w, 403, "无权限")
		return
	}
	var b struct{ CurrentPw, NewPw string }
	if !body(w, r, &b) {
		return
	}
	minLen := 10
	if uid != u.ID && (u.Admin || u.apiScope("user")) {
		// Administrators and integration keys may assign shorter Emby-style
		// passwords when provisioning accounts, but never single-character ones.
		minLen = 6
	}
	if len(b.NewPw) < minLen || len(b.NewPw) > 72 {
		if minLen < 10 {
			fail(w, 400, "密码需要 6–72 字节")
		} else {
			fail(w, 400, "密码需要 10–72 字节")
		}
		return
	}
	if uid == u.ID && bcrypt.CompareHashAndPassword([]byte(u.Hash), []byte(b.CurrentPw)) != nil {
		fail(w, 403, "当前密码不正确")
		return
	}
	h, e := bcrypt.GenerateFromPassword([]byte(b.NewPw), 12)
	if e != nil {
		fail(w, 500, "密码生成失败")
		return
	}
	tx, e := a.db.Begin()
	if e != nil {
		fail(w, 500, "数据库繁忙")
		return
	}
	defer rollbackTx(tx)
	res, e := tx.Exec("UPDATE users SET hash=? WHERE id=?", string(h), uid)
	if e == nil {
		if rows, _ := res.RowsAffected(); rows == 0 {
			fail(w, 404, "用户不存在")
			return
		}
		_, e = tx.Exec("DELETE FROM tokens WHERE user_id=?", uid)
	}
	if e == nil {
		e = tx.Commit()
	}
	if e != nil {
		fail(w, 500, "保存失败")
		return
	}
	respond(w, M{"ok": true})
}
func (a *App) admin(w http.ResponseWriter, r *http.Request, u User, p string) {
	if r.Method != "GET" {
		a.write.Lock()
		defer a.write.Unlock()
	}
	switch p {
	case "/admin/media-info/restore":
		a.restoreMediaInfo(w, r)
	case "/admin/media-item":
		a.manageMediaItem(w, r)
	case "/admin/enhancements":
		a.enhancementSettings(w, r)
	case "/admin/media-info":
		a.mediaSettings(w, r)
	case "/admin/directories", "/admin/order", "/admin/cover":
		a.extraAdmin(w, r, p)
	case "/admin/library-folders":
		a.libraryFolders(w, r)
	case "/admin/libraries":
		if r.Method == "GET" {
			respond(w, a.libraries())
			return
		}
		var b struct {
			ID, Name, Path, Kind string
			Paths                []string
		}
		if !body(w, r, &b) {
			return
		}
		if r.Method == "DELETE" {
			if !a.scan.TryLock() {
				fail(w, 409, "扫描中，请完成后再删除")
				return
			}
			defer a.scan.Unlock()
			_, e := a.db.Exec("DELETE FROM libraries WHERE id=?", b.ID)
			if e != nil {
				fail(w, 500, "删除失败")
				return
			}
			if e := a.cleanupMedia(); e != nil {
				fail(w, 500, "索引已删除，媒体信息清理失败")
				return
			}
			respond(w, M{"ok": true})
			return
		}
		if r.Method != "POST" {
			fail(w, 405, "method")
			return
		}
		a.createLibrary(w, b.Name, b.Kind, b.Path, b.Paths)

	case "/admin/scan-control":
		a.scanControlAPI(w, r)
	case "/admin/scan-all":
		if r.Method != "POST" {
			fail(w, 405, "POST required")
			return
		}
		for _, lib := range a.libraries() {
			go a.scanLibraryMode(lib["Id"].(string), true)
		}
		respond(w, M{"queued": true})
	case "/admin/scan-schedule":
		a.scanScheduleAPI(w, r)
	case "/admin/scan":
		if r.Method != "POST" {
			fail(w, 405, "method")
			return
		}
		var b struct{ ID, Mode string }
		if !body(w, r, &b) {
			return
		}
		var exists int
		if a.db.QueryRow("SELECT 1 FROM libraries WHERE id=?", b.ID).Scan(&exists) != nil {
			fail(w, 404, "媒体库不存在")
			return
		}
		if b.Mode != "" && b.Mode != "scan" && b.Mode != "update" {
			fail(w, 400, "无效扫描模式")
			return
		}
		go a.scanLibraryMode(b.ID, b.Mode == "update")
		respond(w, M{"queued": true})
	case "/admin/user-identity":
		a.userIdentity(w, r)
	case "/admin/users":
		if r.Method == "GET" {
			respond(w, a.users())
			return
		}
		var b struct {
			ID, Name, Password string
			MaxDevices         int
			Admin              bool
			AllowPlayback      *bool
			Disabled           *bool
		}
		if !body(w, r, &b) {
			return
		}
		if r.Method == "DELETE" {
			var first bool
			var name string
			e := a.db.QueryRow("SELECT first_admin,name FROM users WHERE id=?", b.ID).Scan(&first, &name)
			if e != nil {
				fail(w, 404, "用户不存在")
				return
			}
			if first || b.ID == u.ID {
				fail(w, 403, "不能删除首位管理员或当前账号")
				return
			}
			_, e = a.db.Exec("DELETE FROM users WHERE id=?", b.ID)
			if e != nil {
				fail(w, 500, "删除失败")
				return
			}
			a.deleteMemberFiles(name)
			respond(w, M{"ok": true})
			return
		}
		if b.MaxDevices < 1 || b.MaxDevices > 100 {
			fail(w, 400, "设备数量范围 1–100")
			return
		}
		if r.Method == "PUT" {
			if strings.TrimSpace(b.Name) != "" || b.Password != "" {
				fail(w, 400, "请使用用户身份接口修改名称或密码")
				return
			}
			var first bool
			if a.db.QueryRow("SELECT first_admin FROM users WHERE id=?", b.ID).Scan(&first) != nil {
				fail(w, 404, "用户不存在")
				return
			}
			if first {
				b.Admin = true
			}
			_, e := a.db.Exec("UPDATE users SET max_devices=?,admin=? WHERE id=?", b.MaxDevices, b.Admin, b.ID)
			if e != nil {
				fail(w, 500, "保存失败")
				return
			}
			if b.AllowPlayback != nil {
				if _, e := a.db.Exec("INSERT INTO user_playback(user_id,allowed) VALUES(?,?) ON CONFLICT(user_id) DO UPDATE SET allowed=excluded.allowed", b.ID, *b.AllowPlayback); e != nil {
					fail(w, 500, "播放权限保存失败")
					return
				}
				if !*b.AllowPlayback {
					a.logExec("clear plays after playback disabled", "DELETE FROM plays WHERE user_id=?", b.ID)
				}
			}
			if b.Disabled != nil {
				if err := a.setMemberDisabled(b.ID, *b.Disabled); err != nil {
					fail(w, 500, "用户状态保存失败")
					return
				}
				if *b.Disabled {
					a.logExec("revoke tokens for disabled user", "DELETE FROM tokens WHERE user_id=?", b.ID)
					a.logExec("clear plays for disabled user", "DELETE FROM plays WHERE user_id=?", b.ID)
				}
			}
			respond(w, M{"ok": true})
			return
		}
		if len(b.Password) < 10 || len(b.Password) > 72 {
			fail(w, 400, "密码需要 10–72 字节")
			return
		}
		b.Name = strings.TrimSpace(b.Name)
		if len(b.Name) < 2 || len(b.Name) > 24 || !validMemberName(b.Name) {
			fail(w, 400, "用户名需为 2–24 位字母、数字、中文、下划线、短横线、@ 或 .")
			return
		}
		h, e := bcrypt.GenerateFromPassword([]byte(b.Password), 12)
		if e != nil {
			fail(w, 500, "密码生成失败")
			return
		}
		uid := id()
		tx, e := a.db.Begin()
		if e != nil {
			fail(w, 500, "保存失败")
			return
		}
		defer rollbackTx(tx)
		_, e = tx.Exec("INSERT INTO users VALUES(?,?,?,?,?,?)", uid, b.Name, string(h), b.Admin, false, b.MaxDevices)
		if e == nil && b.AllowPlayback != nil {
			_, e = tx.Exec("INSERT INTO user_playback(user_id,allowed) VALUES(?,?)", uid, *b.AllowPlayback)
		}
		if e == nil && b.Disabled != nil && *b.Disabled {
			_, e = tx.Exec("INSERT INTO member_profile(user_id,created,disabled) VALUES(?,?,1)", uid, time.Now().Unix())
		}
		if e == nil {
			e = tx.Commit()
		}
		if e != nil {
			fail(w, 409, "用户名重复或保存失败")
			return
		}
		respond(w, M{"ok": true})
	case "/admin/keys":
		w.Header().Set("Cache-Control", "no-store")
		if r.Method == "GET" {
			rows, e := a.db.Query("SELECT id,name,created,scopes FROM api_keys ORDER BY created")
			if e != nil {
				fail(w, 500, "读取失败")
				return
			}
			defer closeQuietly(rows)
			out := []M{}
			for rows.Next() {
				var i, n, scopes string
				var t int64
				if err := rows.Scan(&i, &n, &t, &scopes); err != nil {
					logErr("scan api key", err)
					continue
				}
				out = append(out, M{"Id": i, "Name": n, "Created": t, "Scopes": scopes, "MaskedKey": a.maskedKey(i)})
			}
			respond(w, out)
			return
		}
		var b struct{ ID, Name, Scopes string }
		if !body(w, r, &b) {
			return
		}
		if r.Method == "DELETE" {
			_, e := a.db.Exec("DELETE FROM api_keys WHERE id=?", b.ID)
			if e != nil {
				fail(w, 500, "删除失败")
				return
			}
			respond(w, M{"ok": true})
			return
		}
		if r.Method != "POST" {
			fail(w, 405, "POST required")
			return
		}
		if strings.TrimSpace(b.Name) == "" {
			fail(w, 400, "请输入名称")
			return
		}
		scopes, err := normalizeAPIKeyScopes(b.Scopes)
		if err != nil {
			fail(w, 400, err.Error())
			return
		}
		t := id() + id()
		keyID := id()
		tx, e := a.db.Begin()
		if e != nil {
			fail(w, 500, "写入失败")
			return
		}
		defer rollbackTx(tx)
		_, e = tx.Exec("INSERT INTO api_keys(id,name,hash,created,scopes) VALUES(?,?,?,?,?)", keyID, b.Name, digest(t), time.Now().Unix(), scopes)
		if e == nil {
			_, e = tx.Exec("INSERT INTO settings(k,v) VALUES(?,?)", "key-mask:"+keyID, t[:6]+"••••••••••••"+t[len(t)-4:])
		}
		w.Header().Set("Cache-Control", "no-store")
		if e != nil {
			fail(w, 500, "写入失败")
			return
		}
		if e = tx.Commit(); e != nil {
			fail(w, 500, "写入失败")
			return
		}
		respond(w, M{"Token": t})
	case "/admin/backup":
		if r.Method != "POST" {
			fail(w, 405, "method")
			return
		}
		path, e := a.backup()
		if e != nil {
			fail(w, 500, e.Error())
			return
		}
		respond(w, M{"Path": path})
	case "/admin/logs":
		a.activitySnapshot(w, r)
	case "/admin/system", "/admin/playback", "/admin/tasks", "/admin/site":
		a.adminOps(w, r, p)
	case "/admin/status":
		var n int
		logErr("count items", a.db.QueryRow("SELECT count(*) FROM items").Scan(&n))
		respond(w, M{"Items": n, "Database": "PostgreSQL", "Transcoding": false, "Playback": "302 redirect only", "PlaybackRewrite": a.playbackStatus(r.Context()), "DeviceLeaseSeconds": 180})
	case "/admin/tmdb":
		a.tmdbAdmin(w, r)
	default:
		fail(w, 404, "not found")
	}
}
func (a *App) libraries() []M {
	out := []M{}
	rows, e := a.db.Query("SELECT id,name,path,kind,status,scanned,error,count,duration FROM libraries ORDER BY COALESCE((SELECT position FROM library_order WHERE library_id=libraries.id),2147483647),name")
	if e != nil {
		return out
	}
	defer closeQuietly(rows)
	for rows.Next() {
		var i, n, p, k, s, er string
		var t, c int64
		var d float64
		if err := rows.Scan(&i, &n, &p, &k, &s, &t, &er, &c, &d); err != nil {
			logErr("scan library", err)
			continue
		}
		out = append(out, M{"Id": i, "ItemId": i, "Guid": i, "Name": n, "Path": p, "Locations": []string{p}, "CollectionType": k, "Status": s, "Scanned": t, "Error": er, "Count": c, "Duration": d})
	}
	closeQuietly(rows)
	for _, lib := range out {
		lib["Locations"] = a.libraryPaths(lib["Id"].(string), lib["Path"].(string))
	}
	return out
}
func (a *App) libraryDTOs() []M {
	out := []M{}
	for _, v := range a.libraries() {
		out = append(out, M{"Id": v["Id"], "Guid": v["Id"], "Name": v["Name"], "Type": "CollectionFolder", "IsFolder": true, "CollectionType": v["CollectionType"], "SortName": v["Name"], "ForcedSortName": v["Name"], "ExternalUrls": []M{}, "ProviderIds": M{}, "RemoteTrailers": []M{}, "Taglines": []string{}, "LockedFields": []string{}, "LockData": false, "CanDelete": false, "CanDownload": false, "PresentationUniqueKey": v["Id"], "ServerId": a.serverID, "ImageTags": a.libraryImageTags(v["Id"].(string)), "ParentId": "root", "LocationType": "Virtual", "ChildCount": v["Count"], "RecursiveItemCount": v["Count"], "PrimaryImageAspectRatio": 2.0 / 3, "BackdropImageTags": []string{}, "UserData": M{"Played": false, "IsFavorite": false, "PlaybackPositionTicks": 0}, "DisplayPreferencesId": v["Id"]})
	}
	return out
}

type Item struct {
	ID, Lib, Parent, Name, Kind, Path, URL, Overview, Poster string
	Year, Season, Episode                                    int
	Mtime, Size                                              int64
}

const cols = "id,lib,parent,name,kind,path,url,overview,poster,year,season,episode,mtime,size"

func readItem(s interface{ Scan(...any) error }) (Item, error) {
	var x Item
	e := s.Scan(&x.ID, &x.Lib, &x.Parent, &x.Name, &x.Kind, &x.Path, &x.URL, &x.Overview, &x.Poster, &x.Year, &x.Season, &x.Episode, &x.Mtime, &x.Size)
	return x, e
}
func (a *App) item(i string) (Item, error) {
	return readItem(a.db.QueryRow("SELECT "+cols+" FROM items WHERE id=?", i))
}
func (a *App) dto(x Item) M {
	folder := x.Kind == "Series" || x.Kind == "Season"
	tags := M{}
	if x.Poster != "" {
		tags["Primary"] = digest(x.Poster + strconv.FormatInt(x.Mtime, 10))[:12]
	}
	m := M{"Id": x.ID, "ServerId": a.serverID, "ParentId": x.Parent, "Name": x.Name, "SortName": x.Name, "Type": x.Kind, "IsFolder": folder, "Path": x.Path, "Overview": x.Overview, "ProductionYear": x.Year, "IndexNumber": x.Episode, "ParentIndexNumber": x.Season, "ImageTags": tags, "BackdropImageTags": []string{}, "MediaType": "Video", "LocationType": "FileSystem", "UserData": M{"PlaybackPositionTicks": 0, "Played": false, "IsFavorite": false}, "CanDownload": false}
	if !folder {
		m["MediaSources"] = []M{a.source(x, "")}
	}
	a.enrich(x, m)
	if x.Kind == "Movie" {
		delete(m, "IndexNumber")
		delete(m, "ParentIndexNumber")
	}
	return m
}
func (a *App) source(x Item, t string) M {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(strings.Split(x.URL, "?")[0]), "."))
	if ext == "" || len(ext) > 5 {
		ext = "mkv"
	}
	return M{"Id": x.ID, "Name": x.Name, "Path": x.URL, "Protocol": "Http", "Type": "Default", "Container": ext, "IsRemote": true, "SupportsDirectPlay": true, "SupportsDirectStream": true, "SupportsTranscoding": false, "RequiresOpening": false, "RequiresClosing": false, "MediaStreams": []M{}, "DirectStreamUrl": "/emby/Videos/" + x.ID + "/stream." + ext + "?Static=true&api_key=" + url.QueryEscape(t), "AddApiKeyToDirectStreamUrl": false}
}
func (a *App) single(w http.ResponseWriter, r *http.Request, u User, i string) {
	if i == "root" || i == a.serverID {
		respond(w, a.rootDTO(u))
		return
	}
	if strings.HasPrefix(i, "person-") {
		a.personDetail(w, r, u, i)
		return
	}
	x, e := a.item(i)
	if e != nil {
		for _, v := range a.libraryDTOsFor(u) {
			if v["Id"] == i {
				respond(w, v)
				return
			}
		}
		fail(w, 404, "媒体不存在")
		return
	}
	if !a.memberSeeLibrary(u, x.Lib) {
		fail(w, 404, "媒体不存在")
		return
	}
	// Respond with local/cached metadata first; network probing never blocks detail rendering.
	a.tmdbEnsureItem(r.Context(), x)
	if cfg := a.probeSettings(); !u.API && cfg.Browse {
		defer func() {
			a.queueProbe(x, token(r), r.UserAgent(), false)
		}()
	}
	m := a.viewerDTO(x, r, u)
	if !u.API {
		var pos int64
		var played bool
		if err := a.db.QueryRow("SELECT position,played FROM userdata WHERE user_id=? AND item=?", u.ID, i).Scan(&pos, &played); err != nil && !errors.Is(err, sql.ErrNoRows) {
			logErr("load userdata", err)
		}
		m["UserData"] = M{"PlaybackPositionTicks": pos, "Played": played, "IsFavorite": false}
	}
	respond(w, m)
	flushResponse(w)
	if a.playFront != nil && !u.API {
		// Warm the adapter redirect cache for the detail page's selected
		// source so pressing Play resolves from cache.
		if sources, ok := m["MediaSources"].([]M); ok && len(sources) > 0 {
			if signed, ok := sources[0]["Path"].(string); ok {
				a.playFront.prewarm(signed)
			}
		}
	}
}
func (a *App) items(w http.ResponseWriter, r *http.Request, u User, latest bool) {
	a.normalizeBrowseTypes(r, latest)
	if a.compatCollectionsItems(w, r, u) {
		return
	}
	where := "1=1"
	resume := strings.HasSuffix(strings.ToLower(r.URL.Path), "/resume") || strings.Contains(strings.ToLower(q(r, "Filters")), "isresumable")
	args := Args{}
	allowedLibs, libRestricted := a.memberAllowedLibrarySet(u)
	if !resume && !latest && (parentlessBrowse(r) || libraryTypes(r)) {
		libs := a.libraryDTOsFor(u)
		respond(w, M{"Items": libs, "TotalRecordCount": len(libs), "StartIndex": 0})
		return
	}
	if resume {
		where += " AND kind IN ('Movie','Episode') AND id IN (SELECT item FROM userdata WHERE user_id=? AND position>0 AND played=0)"
		args = append(args, u.ID)
	}
	parent := q(r, "ParentId")
	if parent == "root" || parent == a.serverID {
		parent = ""
		if !strings.EqualFold(q(r, "Recursive"), "true") && q(r, "IncludeItemTypes") == "" {
			libs := a.libraryDTOsFor(u)
			respond(w, M{"Items": libs, "TotalRecordCount": len(libs), "StartIndex": 0})
			return
		}
	}
	if parent != "" {
		var n int
		logErr("count libraries", a.db.QueryRow("SELECT count(*) FROM libraries WHERE id=?", parent).Scan(&n))
		if n > 0 {
			where += " AND lib=?"
			args = append(args, parent)
			if !resume && !latest && !strings.EqualFold(q(r, "Recursive"), "true") {
				where += " AND parent=?"
				args = append(args, parent)
			}
		} else if !u.API && a.versionGrouping() != "id" {
			group := a.versionGrouping()
			parents := "SELECT id FROM items WHERE " + group + "=(SELECT " + group + " FROM items WHERE id=?)"
			if strings.EqualFold(q(r, "Recursive"), "true") {
				where += " AND id IN (WITH RECURSIVE tree(id) AS (SELECT id FROM items WHERE parent IN (" + parents + ") UNION SELECT items.id FROM items JOIN tree ON items.parent=tree.id) SELECT id FROM tree)"
			} else {
				where += " AND parent IN (" + parents + ")"
			}
			args = append(args, parent)
		} else if strings.EqualFold(q(r, "Recursive"), "true") {
			where += " AND id IN (WITH RECURSIVE tree(id) AS (SELECT id FROM items WHERE parent=? UNION SELECT items.id FROM items JOIN tree ON items.parent=tree.id) SELECT id FROM tree)"
			args = append(args, parent)
		} else {
			where += " AND parent=?"
			args = append(args, parent)
		}
	}
	if ids := q(r, "Ids"); ids != "" {
		parts := strings.Split(ids, ",")
		if len(parts) > 200 {
			fail(w, 400, "too many ids")
			return
		}
		where += " AND id IN (" + placeholders(len(parts)) + ")"
		for _, v := range parts {
			args = append(args, v)
		}
	}
	if s := strings.TrimSpace(q(r, "SearchTerm")); s != "" {
		initials := a.defaultOn("search_by_initials") && isInitialsQuery(s)
		prefix := "%"
		if initials && len(s) <= 2 {
			prefix = ""
		}
		clause := "name ILIKE ? ESCAPE '\\'"
		s = strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(s)
		args = append(args, prefix+s+"%")
		if initials {
			clause += " OR media_initials(name) LIKE ? ESCAPE '\\'"
			args = append(args, prefix+strings.ToLower(s)+"%")
		}
		where += " AND (" + clause + ")"
	}
	if s := strings.TrimSpace(q(r, "NameStartsWith")); s != "" {
		s = strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(s)
		clause := "name ILIKE ? ESCAPE '\\'"
		args = append(args, s+"%")
		if a.defaultOn("search_by_initials") {
			clause += " OR media_initials(name) LIKE ? ESCAPE '\\'"
			args = append(args, strings.ToLower(s)+"%")
		}
		where += " AND (" + clause + ")"
	}
	if libRestricted {
		where, args = memberScopeLibraries(where, args, allowedLibs)
	}
	if kinds := q(r, "IncludeItemTypes"); kinds != "" {
		parts := strings.Split(kinds, ",")
		if len(parts) > 10 {
			fail(w, 400, "too many types")
			return
		}
		where += " AND kind IN (" + placeholders(len(parts)) + ")"
		for _, v := range parts {
			args = append(args, v)
		}
	}
	where, args = a.browseFilters(r, u, where, args, latest)
	if !u.API && !resume && q(r, "Ids") == "" {
		where, args = a.mergeWhere(where, args)
	}
	limit, _ := strconv.Atoi(q(r, "Limit"))
	maxLimit := 200
	if p, err := a.item(parent); parent != "" && err == nil && (p.Kind == "Series" || p.Kind == "Season") {
		maxLimit = 10000
		if limit < 1 {
			limit = maxLimit
		}
	}
	if limit < 1 {
		limit = 60
	}
	if limit > maxLimit {
		limit = maxLimit
	}
	order := browseOrder(r)
	if latest {
		order = "mtime DESC,id DESC"
	}
	if resume {
		order = "resume"
	}
	loaded, p, next, more, e := a.pageItems(r, u, where, args, order, limit)
	if e != nil {
		log.Printf("items query: %v", e)
		fail(w, 400, "查询失败: "+e.Error())
		return
	}
	if !u.API && browseMediaDetails(r) && len(loaded) == 1 && loaded[0].ID == strings.TrimSpace(q(r, "Ids")) && a.probeSettings().Browse {
		defer func() {
			flushResponse(w)
			a.queueProbe(loaded[0], token(r), r.UserAgent(), false)
		}()
	}
	a.tmdbEnsureList(r.Context(), loaded)
	out := a.listDTOs(loaded, r, u)
	if p.Count < 0 {
		p.Count = p.Position + len(out)
		if more {
			p.Count++
		}
	}
	if next != "" {
		w.Header().Set("X-Next-Cursor", next)
	}
	if latest {
		respond(w, out)
	} else {
		respond(w, M{"Items": out, "TotalRecordCount": p.Count, "StartIndex": p.Position, "NextCursor": next, "HasMore": more})
	}

}
func (a *App) reserve(u User, item string) error {
	if !a.canPlay(u.ID) {
		return errors.New("管理员已禁止该用户播放")
	}
	if u.API {
		return errors.New("播放需要用户令牌")
	}
	a.playing.Lock()
	defer a.playing.Unlock()
	tx, e := a.db.Begin()
	if e != nil {
		return e
	}
	defer rollbackTx(tx)
	now := time.Now().Unix()
	if _, e = tx.Exec("DELETE FROM plays WHERE updated<?", now-180); e != nil {
		return e
	}
	var n int
	e = tx.QueryRow("SELECT count(*) FROM plays WHERE user_id=? AND device<>?", u.ID, u.Device).Scan(&n)
	if e != nil {
		return e
	}
	if n >= u.Max {
		return errors.New("已达到同时播放设备上限")
	}
	_, e = tx.Exec("INSERT INTO plays VALUES(?,?,?,?) ON CONFLICT(user_id,device) DO UPDATE SET item=excluded.item,updated=excluded.updated", u.ID, u.Device, item, now)
	if e != nil {
		return e
	}
	return tx.Commit()
}
func (a *App) playback(w http.ResponseWriter, r *http.Request, u User, i string) {
	x, e := a.item(i)
	if e != nil || x.URL == "" || !a.memberSeeLibrary(u, x.Lib) {
		fail(w, 404, "无可播放源")
		return
	}
	if !u.API {
		if e = a.reserve(u, i); e != nil {
			fail(w, 403, e.Error())
			return
		}
	}
	sources := a.versionSources(x, r, u, false)
	if a.playFront != nil && len(sources) > 0 {
		// Prewarm only the source the client selected (MediaSourceId, else
		// the first/default version) instead of every alternate version.
		selected := sources[0]
		if sid := strings.TrimSpace(q(r, "MediaSourceId")); sid != "" {
			for _, m := range sources {
				if m["Id"] == sid || m["ItemId"] == sid {
					selected = m
					break
				}
			}
		}
		if signed, ok := selected["Path"].(string); ok {
			a.playFront.prewarm(signed)
		}
	}
	respond(w, M{"MediaSources": sources, "PlaySessionId": id()})
}
func (a *App) stream(w http.ResponseWriter, r *http.Request, u User, i string) {
	if r.Method != "GET" && r.Method != "HEAD" {
		fail(w, 405, "GET required")
		return
	}
	x, e := a.item(i)
	if e != nil || x.URL == "" {
		fail(w, 404, "无可播放源")
		return
	}
	x = a.streamItem(x, r)
	if !a.memberSeeLibrary(u, x.Lib) {
		fail(w, 404, "无可播放源")
		return
	}
	if !u.API {
		if e = a.reserve(u, x.ID); e != nil {
			fail(w, 403, e.Error())
			return
		}
	}
	a.logPlayback(r, u, x)
	if !u.API && r.Method == http.MethodGet {
		tracked := &clientResponse{ResponseWriter: w, status: http.StatusOK}
		w = tracked
		defer func() {
			if tracked.status == http.StatusFound || tracked.status == http.StatusTemporaryRedirect {
				a.scheduleNext(x, r)
			}
		}()
	}
	if !u.API {
		if target := a.thirdPartyPlaybackURL(r); target != "" {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Location", target)
			w.WriteHeader(http.StatusFound)
			return
		}
	}
	if a.servePlaybackFront(w, r, u, x) {
		return
	}
	if managedSTRM(x.URL) {
		// Managed 115/Guangya sources must never fall back to the raw carrier
		// URL when rewrite is disabled, unavailable or requested with an API key.
		log.Printf("managed playback source unavailable item=%s user=%s", x.ID, u.Name)
		w.Header().Set("Cache-Control", "no-store")
		fail(w, http.StatusBadGateway, "播放源暂不可用")
		return
	}
	if endpoint := strmResolver(x.URL); !u.API && endpoint != "" {
		a.resolveSTRM(w, r, x, endpoint)
		return
	}
	if !u.API && os.Getenv("NANSHARE_URL") != "" {
		a.resolveNanShare(w, r)
		return
	}
	if !u.API && os.Getenv("PUBLIC_PLAYBACK_URL") != "" {
		w.Header().Set("Location", strings.TrimRight(os.Getenv("PUBLIC_PLAYBACK_URL"), "/")+a.playURL(x, token(r)))
		w.WriteHeader(302)
		return
	}
	target, e := url.Parse(x.URL)
	if e != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Host == "" {
		fail(w, 422, "仅支持 HTTP/HTTPS STRM")
		return
	}
	w.Header().Set("Location", target.String())
	w.WriteHeader(http.StatusFound)
}
func (a *App) poster(w http.ResponseWriter, r *http.Request, u User, i string) {
	if x, e := a.item(i); e == nil {
		if !a.memberSeeLibrary(u, x.Lib) {
			fail(w, 404, "图片不存在")
			return
		}
	} else if !a.memberSeeLibrary(u, i) {
		fail(w, 404, "图片不存在")
		return
	}
	a.serveImage(w, r, i)
}

// backupDir returns the directory used for database dumps. BACKUP_DIR
// overrides the container default /app/backups for bare-metal deployments.
func backupDir() string {
	if v := strings.TrimSpace(os.Getenv("BACKUP_DIR")); v != "" {
		return v
	}
	return "/app/backups"
}

func (a *App) backup() (string, error) {
	dir := backupDir()
	if e := os.MkdirAll(dir, 0700); e != nil {
		return "", e
	}
	p := filepath.Join(dir, "emby-"+time.Now().UTC().Format("20060102T150405.000000000")+".dump")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	f, e := os.OpenFile(p+".partial", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return "", e
	}
	cmd := exec.CommandContext(ctx, "pg_dump", "--format=custom", "--no-owner", "--no-acl")
	cmd.Env, e = postgresBackupEnv(os.Getenv("DATABASE_URL"))
	if e != nil {
		logErr("close backup file", f.Close())
		removeFile(p + ".partial")
		return "", e
	}
	cmd.Stdout = f
	e = cmd.Run()
	closeErr := f.Close()
	if e == nil {
		e = closeErr
	}
	if e != nil {
		removeFile(p + ".partial")
		return "", e
	}
	if e = os.Rename(p+".partial", p); e != nil {
		removeFile(p + ".partial")
		return "", e
	}
	files, _ := filepath.Glob(filepath.Join(dir, "emby-*.dump"))
	if len(files) > 14 {
		for _, old := range files[:len(files)-14] {
			logErr("remove old backup", os.Remove(old))
		}
	}
	return p, nil
}

// Run starts the woniu4k server. assetsFS is the embedded web/ tree built by
// the root package; //go:embed cannot reference a parent directory, so the
// embed directive stays in the root main package.
func Run(assetsFS fs.FS) {
	assets = assetsFS
	db, e := openDatabase(os.Getenv("DATABASE_URL"))
	must(e)
	a := &App{db: db, attempts: map[string][]time.Time{}}
	a.init()
	if os.Getenv("SCHEMA_ONLY") == "1" {
		closeQuietly(db)
		return
	}
	licenseClient, licenseErr := licensesdk.NewFromEnv()
	if licenseErr != nil {
		log.Fatalf("license configuration: %v", licenseErr)
	}
	playback, e := playbackFrontFromEnv()
	if e != nil {
		log.Fatalf("playback rewrite configuration: %v", e)
	}
	a.playFront = playback
	a.member = memberFromEnv()
	if playback != nil {
		if playback.memberDataDir == "" {
			playback.memberDataDir = a.member.dataDir
		}
		if playback.cookieDir == "" {
			playback.cookieDir = a.member.cookieDir
		}
		if playback.gyUsersDir == "" {
			playback.gyUsersDir = a.member.gyDir
		}
		if len(a.member.cookieKey) == 0 && len(playback.key) >= 16 {
			a.member.cookieKey = playback.key
		}
	}
	startMemberAuthBridge(a, playback)
	licenseCtx, licenseCancel := context.WithCancel(context.Background())
	defer licenseCancel()
	licenseClient.OnError = func(detail string) { a.recordError(nil, "授权验证错误", detail) }
	licenseClient.Refresh(licenseCtx)
	go licenseClient.Run(licenseCtx)
	go a.reclaimIdleMemory()
	go a.watchMedia()
	go a.runScanSchedule()
	go func() {
		a.tmdbCleanup()
		for range time.NewTicker(6 * time.Hour).C {
			a.tmdbCleanup()
		}
	}()
	if e := a.migrateMedia(); e != nil {
		log.Printf("media cache migration: %v", e)
	}
	go func() {
		for range time.NewTicker(30 * time.Minute).C {
			if e := a.cleanupMedia(); e != nil {
				log.Printf("media cleanup: %v", e)
			}
		}
	}()
	listen := os.Getenv("LISTEN")
	if listen == "" {
		listen = ":8097"
	}
	srv := &http.Server{Addr: listen, Handler: licenseClient.Middleware(http.HandlerFunc(a.serve)), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 32 << 10}
	go func() {
		log.Printf("woniu4k listening %s; redirect-only playback", listen)
		if e := srv.ListenAndServe(); e != nil && e != http.ErrServerClosed {
			log.Fatal(e)
		}
	}()
	go func() {
		for range time.NewTicker(24 * time.Hour).C {
			if _, e := a.backup(); e != nil {
				log.Printf("backup failed: %v", e)
			}
		}
	}()
	c := make(chan os.Signal, 1)
	signal.Notify(c, syscall.SIGINT, syscall.SIGTERM)
	<-c
	ctx, cancel := context.WithTimeout(context.Background(), 35*time.Second)
	defer cancel()
	logErr("shutdown http server", srv.Shutdown(ctx))
	a.scan.Lock()
	defer a.scan.Unlock()
	closeQuietly(db)
}
