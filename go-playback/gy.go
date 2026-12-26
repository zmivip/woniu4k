package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type gyEntry struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
	Code string `json:"share_id"`
	FID  string `json:"share_fid"`
	Pwd  string `json:"share_code"`
}
type gyCredential struct {
	Generation string `json:"generation"`
	State      struct {
		Headers  map[string]string `json:"headers"`
		ClientID string            `json:"client_id"`
		Endpoint string            `json:"token_endpoint"`
	} `json:"state"`
	Tokens map[string]interface{} `json:"tokens"`
}
type gyBackend struct {
	memberAuth func(context.Context, string) bool
	db         *sql.DB
	dir        string
	client     *http.Client
	key        []byte
	mu         sync.Mutex // cleanup queue file only; never held during cloud I/O
	usersMu    sync.Mutex
	users      map[string]*gyUserState
	cleanupMu  sync.Mutex
}

type gyDirectURL struct {
	Target  string
	FID     string
	Expires time.Time
}
type gyUserState struct {
	mu         sync.Mutex // shared by playback and cleanup for this user
	generation string
	cache      map[string]gyDirectURL
}

func (g *gyBackend) userState(user string) *gyUserState {
	g.usersMu.Lock()
	defer g.usersMu.Unlock()
	if g.users == nil {
		g.users = make(map[string]*gyUserState)
	}
	if g.users[user] == nil {
		g.users[user] = &gyUserState{}
	}
	return g.users[user]
}
func (s *gyUserState) bind(generation string) {
	if s.generation != generation {
		s.generation = generation
		s.cache = make(map[string]gyDirectURL)
	}
}

// Default lifetime of a cached Guangya direct URL when the provider does not
// return an explicit expiry. Owned-file URLs stay valid long enough to cover
// repeated range requests from the player.
const gyCacheTTL = 60 * time.Second

// Cap the short cache by the provider's explicit absolute expiry, if supplied.
func gyURLExpiry(target *url.URL, now time.Time) time.Time {
	expires := now.Add(gyCacheTTL)
	for _, key := range []string{"exp", "expires", "Expires", "expiry", "e"} {
		if raw := target.Query().Get(key); raw != "" {
			stamp, err := strconv.ParseInt(raw, 10, 64)
			if err != nil {
				return now
			} // unknown expiry must not be cached
			if stamp > 100000000000 {
				stamp /= 1000
			}
			if limit := time.Unix(stamp, 0); limit.Before(expires) {
				expires = limit
			}
		}
	}
	return expires
}

var gyUser = regexp.MustCompile(`^[^/\\\x00-\x1f]{1,256}$`)

func newGY(db *sql.DB, dir string, client *http.Client) http.Handler {
	if client == nil {
		client = &http.Client{Timeout: 25 * time.Second}
	}
	g := &gyBackend{db: db, dir: dir, client: client}
	g.key, _ = os.ReadFile(filepath.Join(dir, "secret.key"))
	go g.runCleanup(context.Background(), 2*time.Second)
	return g
}
func (g *gyBackend) credential(u string) (*gyCredential, error) {
	if !gyUser.MatchString(u) || u == "." || u == ".." {
		return nil, errors.New("invalid user")
	}
	b, e := os.ReadFile(filepath.Join(g.dir, "users", u+".json"))
	if e != nil {
		return nil, e
	}
	var c gyCredential
	e = json.Unmarshal(b, &c)
	if e == nil && (c.Generation == "" || c.Tokens["access_token"] == nil) {
		e = errors.New("invalid binding")
	}
	return &c, e
}
func (g *gyBackend) mac(s string) string {
	m := hmac.New(sha256.New, g.key)
	m.Write([]byte(s))
	return hex.EncodeToString(m.Sum(nil))
}
func (g *gyBackend) authorized(r *http.Request) (string, string, gyEntry, *gyCredential, error) {
	bad := errors.New("play authorization required")
	q, e := url.ParseQuery(r.URL.RawQuery)
	if e != nil || len(g.key) < 1 {
		return "", "", gyEntry{}, nil, bad
	}
	for _, v := range q {
		if len(v) != 1 {
			return "", "", gyEntry{}, nil, bad
		}
	}
	u := q.Get("u")
	if !g.memberActive(r.Context(), u) {
		return "", "", gyEntry{}, nil, bad
	}
	parts := []string{}
	for _, k := range []string{"u", "code", "pwd", "fid", "size", "mode"} {
		parts = append(parts, k+"="+url.QueryEscape(q.Get(k)))
	}
	if q.Get("mode") != "302" || !hmac.Equal([]byte(q.Get("sig")), []byte(g.mac("gy-params-v1|"+strings.Join(parts, "&")))) {
		return "", "", gyEntry{}, nil, bad
	}
	// Each authorization reads a private, fully decoded allowlist snapshot.
	// Never retain a stale allowlist after a failed read or partial write: that
	// would keep revoked entries usable (including cached direct URLs).
	raw, err := os.ReadFile(filepath.Join(g.dir, "episodes.json"))
	var entries map[string]gyEntry
	if err != nil || json.Unmarshal(raw, &entries) != nil || entries == nil {
		return "", "", gyEntry{}, nil, bad
	}
	for index, entry := range entries {
		if index == "" || entry.Name == "" || entry.Code == "" || entry.FID == "" || entry.Size <= 0 {
			return "", "", gyEntry{}, nil, bad
		}
	}
	for index, entry := range entries {
		if entry.Code != q.Get("code") || entry.FID != q.Get("fid") || entry.Pwd != q.Get("pwd") || strconv.FormatInt(entry.Size, 10) != q.Get("size") {
			continue
		}
		exp, e := strconv.ParseInt(q.Get("exp"), 10, 64)
		now := time.Now().Unix()
		if e != nil || exp <= now || exp > now+21660 || !hmac.Equal([]byte(q.Get("play")), []byte(g.mac("play|"+index+"|"+u+"|"+q.Get("exp")))) {
			return "", "", gyEntry{}, nil, bad
		}
		c, e := g.credential(u)
		return u, index, entry, c, e
	}
	return "", "", gyEntry{}, nil, bad
}
func (g *gyBackend) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/gy/s" {
		http.NotFound(w, r)
		return
	}
	user := r.URL.Query().Get("u")
	fileID := r.URL.Query().Get("fid")
	if r.Method != "GET" && r.Method != "HEAD" {
		logPlaybackError("", user, "guangya", "gy", "", fileID, 405, "method_not_allowed")
		w.WriteHeader(405)
		return
	}
	u, index, entry, c, e := g.authorized(r)
	if e != nil {
		logPlaybackError("", user, "guangya", "gy", "", fileID, 403, "play_authorization_required")
		// Drop an existing cache on observed revocation without allocating
		// state for arbitrary unauthenticated user names.
		g.usersMu.Lock()
		revoked := g.users[r.URL.Query().Get("u")]
		g.usersMu.Unlock()
		if revoked != nil {
			revoked.mu.Lock()
			revoked.cache = nil
			revoked.generation = ""
			revoked.mu.Unlock()
		}
		http.Error(w, "play authorization required", 403)
		return
	}
	state := g.userState(u)
	state.mu.Lock()
	defer state.mu.Unlock()
	_, _, _, c2, e := g.authorized(r)
	if e != nil || c2.Generation != c.Generation {
		logPlaybackError("", u, "guangya", "gy", "", entry.FID, 403, "binding_changed")
		state.cache = nil
		state.generation = ""
		http.Error(w, "binding changed", 403)
		return
	}
	state.bind(c.Generation)
	if cached, ok := state.cache[index]; ok {
		if time.Now().Before(cached.Expires) {
			gyStats.hit()
			w.Header().Set("Cache-Control", "no-store")
			http.Redirect(w, r, cached.Target, http.StatusFound)
			return
		}
		delete(state.cache, index)
	}
	gyStats.miss()
	resolveStart := time.Now()
	resolved := false
	defer func() { gyStats.observe(resolveStart, resolved) }()
	fid, e := g.owned(r.Context(), u, c, entry)
	if e != nil {
		logPlaybackError("", u, "guangya", "gy", "", entry.FID, 502, "cloud_listing_unavailable")
		http.Error(w, "cloud listing unavailable", 502)
		return
	}
	if fid == "" {
		if r.Method == "HEAD" {
			logPlaybackError("", u, "guangya", "gy", "", entry.FID, 409, "file_requires_restore")
			http.Error(w, "file requires playback restore", 409)
			return
		}
		if _, _, _, _, e = g.authorized(r); e != nil {
			logPlaybackError("", u, "guangya", "gy", "", entry.FID, 403, "authorization_revoked")
			http.Error(w, "authorization revoked", 403)
			return
		}
		before, listErr := g.fileSnapshot(r.Context(), u, c)
		if listErr != nil {
			logPlaybackError("", u, "guangya", "gy", "", entry.FID, 502, "cloud_listing_unavailable")
			http.Error(w, "cloud listing unavailable", 502)
			return
		}
		d, e := g.api(r.Context(), u, c, "/userres/v1/get_share_access_token", map[string]interface{}{"shareId": entry.Code, "code": entry.Pwd})
		if e != nil {
			logPlaybackError("", u, "guangya", "gy", "", entry.FID, 502, "share_unavailable")
			http.Error(w, "share unavailable", 502)
			return
		}
		d, e = g.api(r.Context(), u, c, "/userres/v1/restore_share", map[string]interface{}{"accessToken": d["accessToken"], "fileIds": []string{entry.FID}, "parentId": ""})
		if e != nil {
			logPlaybackError("", u, "guangya", "gy", "", entry.FID, 502, "restore_unavailable")
			http.Error(w, "restore unavailable", 502)
			return
		}
		task := d["taskId"]
		done := false
		for i := 0; i < 60; i++ {
			d, e = g.api(r.Context(), u, c, "/userres/v1/get_task_status", map[string]interface{}{"taskId": task})
			if e != nil {
				break
			}
			status := fmt.Sprint(d["status"])
			if status == "2" {
				done = true
				break
			}
			if status == "-1" || status == "3" {
				break
			}
			select {
			case <-r.Context().Done():
				return
			case <-time.After(time.Second):
			}
		}
		if !done {
			logPlaybackError("", u, "guangya", "gy", "", entry.FID, 502, "restore_task_failed")
			http.Error(w, "restore task pending or failed", 502)
			return
		}
		after, listErr := g.fileSnapshot(r.Context(), u, c)
		if listErr != nil {
			logPlaybackError("", u, "guangya", "gy", "", entry.FID, 502, "restored_file_listing_unavailable")
			http.Error(w, "restored file listing unavailable", 502)
			return
		}
		created := []string{}
		for id, file := range after {
			if _, existed := before[id]; !existed && file.Size == entry.Size && gyRestoredName(file.Name, entry.Name) {
				created = append(created, id)
			}
		}
		if len(created) != 1 {
			logPlaybackError("", u, "guangya", "gy", "", entry.FID, 502, "restored_file_identity_ambiguous")
			http.Error(w, "restored file identity ambiguous", 502)
			return
		}
		fid = created[0]
		g.mu.Lock()
		tasks := g.loadTasks()
		tasks = append(tasks, gyTask{User: u, FID: fid, Generation: c.Generation, Due: time.Now().Add(60 * time.Second).Unix()})
		saveErr := g.saveTasks(tasks)
		g.mu.Unlock()
		if saveErr != nil {
			logPlaybackError("", u, "guangya", "gy", "", entry.FID, 500, "cleanup_persist_failed")
			http.Error(w, "cannot persist cleanup", 500)
			return
		}
	}
	d, e := g.api(r.Context(), u, c, "/nd.bizuserres.s/v1/get_res_download_url", map[string]interface{}{"fileId": fid})
	if e != nil {
		logPlaybackError("", u, "guangya", "gy", "", fid, 502, "download_address_unavailable")
		http.Error(w, "download address unavailable", 502)
		return
	}
	target, _ := d["signedURL"].(string)
	p, e := url.Parse(target)
	if e != nil || p.Scheme != "https" || p.Host == "" {
		logPlaybackError("", u, "guangya", "gy", "", fid, 502, "invalid_download_address")
		http.Error(w, "invalid download address", 502)
		return
	}
	_, _, _, current, authErr := g.authorized(r)
	if authErr != nil || current.Generation != c.Generation {
		logPlaybackError("", u, "guangya", "gy", "", fid, 403, "authorization_revoked")
		state.cache = nil
		state.generation = ""
		http.Error(w, "authorization revoked", 403)
		return
	}
	expires := gyURLExpiry(p, time.Now())
	g.mu.Lock()
	for _, task := range g.loadTasks() {
		if task.User == u && task.Generation == c.Generation && task.FID == fid {
			if due := time.Unix(task.Due, 0); due.Before(expires) {
				expires = due
			}
		}
	}
	g.mu.Unlock()
	if time.Now().Before(expires) {
		state.cache[index] = gyDirectURL{Target: target, FID: fid, Expires: expires}
	}
	resolved = true
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, target, http.StatusFound)
}

type gyTask struct {
	User       string `json:"user"`
	FID        string `json:"fid"`
	Generation string `json:"generation"`
	Due        int64  `json:"due"`
	Retries    int    `json:"retries"`
	Next       int64  `json:"next_try"`
}

func gyAtomic(path string, v interface{}) error {
	b, e := json.Marshal(v)
	if e != nil {
		return e
	}
	f, e := os.CreateTemp(filepath.Dir(path), ".gy-*")
	if e != nil {
		return e
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if e = f.Chmod(0600); e == nil {
		_, e = f.Write(b)
	}
	if e == nil {
		e = f.Sync()
	}
	ce := f.Close()
	if e == nil {
		e = ce
	}
	if e == nil {
		e = os.Rename(f.Name(), path)
	}
	return e
}
func (g *gyBackend) loadTasks() []gyTask {
	var tasks []gyTask
	if b, err := os.ReadFile(filepath.Join(g.dir, "cleanup.json")); err == nil {
		logErr("decode gy cleanup tasks", json.Unmarshal(b, &tasks))
	}
	return tasks
}
func (g *gyBackend) saveTasks(tasks []gyTask) error {
	return gyAtomic(filepath.Join(g.dir, "cleanup.json"), tasks)
}
func (g *gyBackend) runCleanup(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			g.cleanup(now)
		}
	}
}
func (g *gyBackend) cleanup(now time.Time) {
	g.cleanupMu.Lock()
	defer g.cleanupMu.Unlock()
	g.mu.Lock()
	tasks := g.loadTasks()
	g.mu.Unlock()
	processed := make(map[gyTask]int)
	retries := []gyTask{}
	for _, t := range tasks {
		if t.Due > now.Unix() || t.Next > now.Unix() {
			continue
		}
		processed[t]++
		state := g.userState(t.User)
		state.mu.Lock()
		// Invalidate before deletion, including failures: never serve a URL to
		// a file that may already have been deleted by the provider.
		for index, cached := range state.cache {
			if state.generation == t.Generation && cached.FID == t.FID {
				delete(state.cache, index)
			}
		}
		c, e := g.credential(t.User)
		if e == nil && c.Generation == t.Generation {
			_, e = g.api(context.Background(), t.User, c, "/nd.bizuserres.s/v1/file/delete_file", map[string]interface{}{"fileIds": []string{t.FID}})
			if e != nil {
				t.Retries++
				t.Next = now.Add(time.Minute).Unix()
				retries = append(retries, t)
			}
		}
		state.mu.Unlock()
	}
	// Merge against the current queue, not the pre-network snapshot. Remove
	// only the processed occurrences; concurrent playback appends survive.
	g.mu.Lock()
	defer g.mu.Unlock()
	remaining := []gyTask{}
	for _, t := range g.loadTasks() {
		if processed[t] > 0 {
			processed[t]--
			continue
		}
		remaining = append(remaining, t)
	}
	remaining = append(remaining, retries...)
	logErr("save gy cleanup tasks", g.saveTasks(remaining))
}

type gyOwnedFile struct {
	Name string
	Size int64
}

func gyRestoredName(actual, original string) bool {
	if actual == original {
		return true
	}
	ext := filepath.Ext(original)
	stem := strings.TrimSuffix(original, ext)
	if !strings.HasPrefix(actual, stem+"(") || !strings.HasSuffix(actual, ")"+ext) {
		return false
	}
	suffix := strings.TrimSuffix(strings.TrimPrefix(actual, stem+"("), ")"+ext)
	n, err := strconv.Atoi(suffix)
	return err == nil && n > 0 && strconv.Itoa(n) == suffix
}

func (g *gyBackend) fileSnapshot(ctx context.Context, u string, c *gyCredential) (map[string]gyOwnedFile, error) {
	files := map[string]gyOwnedFile{}
	for page := 0; page < 100; page++ {
		d, e := g.api(ctx, u, c, "/userres/v1/file/get_file_list", map[string]interface{}{"parentId": "", "page": page, "pageSize": 200, "orderBy": 3, "sortType": 1})
		if e != nil {
			return nil, e
		}
		rows, ok := d["list"].([]interface{})
		if !ok {
			return nil, errors.New("invalid listing")
		}
		for _, row := range rows {
			f, ok := row.(map[string]interface{})
			if !ok {
				return nil, errors.New("invalid file")
			}
			id, ok := f["fileId"].(string)
			if !ok || id == "" {
				return nil, errors.New("invalid file identity")
			}
			name, _ := f["fileName"].(string)
			size, _ := strconv.ParseInt(fmt.Sprint(f["fileSize"]), 10, 64)
			files[id] = gyOwnedFile{Name: name, Size: size}
		}
		if len(rows) < 200 {
			return files, nil
		}
	}
	return nil, errors.New("listing limit")
}

func (g *gyBackend) owned(ctx context.Context, u string, c *gyCredential, entry gyEntry) (string, error) {
	for page := 0; page < 100; page++ {
		d, e := g.api(ctx, u, c, "/userres/v1/file/get_file_list", map[string]interface{}{"parentId": "", "page": page, "pageSize": 200, "orderBy": 3, "sortType": 1})
		if e != nil {
			return "", e
		}
		rows, _ := d["list"].([]interface{})
		for _, row := range rows {
			f, ok := row.(map[string]interface{})
			if ok && f["fileName"] == entry.Name && fmt.Sprint(f["fileSize"]) == strconv.FormatInt(entry.Size, 10) {
				return fmt.Sprint(f["fileId"]), nil
			}
		}
		if len(rows) < 200 {
			return "", nil
		}
	}
	return "", errors.New("listing limit")
}
func (g *gyBackend) request(ctx context.Context, endpoint string, headers map[string]string, body interface{}) (map[string]interface{}, int, error) {
	b, e := json.Marshal(body)
	if e != nil {
		return nil, 0, e
	}
	r, e := http.NewRequestWithContext(ctx, "POST", endpoint, bytes.NewReader(b))
	if e != nil {
		return nil, 0, e
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	r.Header.Set("Content-Type", "application/json")
	client := *g.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, e := client.Do(r)
	if e != nil {
		return nil, 0, e
	}
	defer closeQuietly(resp.Body)
	if resp.StatusCode != 200 {
		return nil, resp.StatusCode, fmt.Errorf("cloud HTTP %d", resp.StatusCode)
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 4<<20))
	decoder.UseNumber()
	var d map[string]interface{}
	e = decoder.Decode(&d)
	return d, resp.StatusCode, e
}
func (g *gyBackend) api(ctx context.Context, u string, c *gyCredential, path string, body interface{}) (map[string]interface{}, error) {
	fresh, e := g.credential(u)
	if e != nil || fresh.Generation != c.Generation {
		return nil, errors.New("binding changed")
	}
	headers := map[string]string{}
	for k, v := range fresh.State.Headers {
		headers[k] = v
	}
	headers["Authorization"] = "Bearer " + fmt.Sprint(fresh.Tokens["access_token"])
	if path == "/nd.bizuserres.s/v1/get_res_download_url" {
		headers = map[string]string{"Authorization": headers["Authorization"], "Did": fresh.State.Headers["X-Device-Id"], "Dt": "4", "User-Agent": "axios/1.13.2", "Accept": "application/json, text/plain, */*"}
	}
	d, status, e := g.request(ctx, "https://api.guangyapan.com"+path, headers, body)
	if status == 401 {
		if e = g.refresh(ctx, u, fresh); e != nil {
			return nil, e
		}
		headers["Authorization"] = "Bearer " + fmt.Sprint(fresh.Tokens["access_token"])
		d, _, e = g.request(ctx, "https://api.guangyapan.com"+path, headers, body)
	}
	if e != nil {
		return nil, e
	}
	current, e := g.credential(u)
	if e != nil || current.Generation != c.Generation {
		return nil, errors.New("binding changed")
	}
	if path == "/nd.bizuserres.s/v1/file/delete_file" {
		if fmt.Sprint(d["code"]) != "0" && !strings.EqualFold(fmt.Sprint(d["msg"]), "success") {
			return nil, errors.New("delete failed")
		}
		return d, nil
	}
	data, ok := d["data"].(map[string]interface{})
	if !ok {
		return nil, fmt.Errorf("cloud code %v", d["code"])
	}
	return data, nil
}
func (g *gyBackend) refresh(ctx context.Context, u string, c *gyCredential) error {
	lock, e := os.OpenFile(filepath.Join(g.dir, "users", u+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return e
	}
	defer closeQuietly(lock)
	if e = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); e != nil {
		return e
	}
	defer func() { _ = syscall.Flock(int(lock.Fd()), syscall.LOCK_UN) }()
	fresh, e := g.credential(u)
	if e != nil || fresh.Generation != c.Generation {
		return errors.New("binding changed")
	}
	if fresh.Tokens["access_token"] != c.Tokens["access_token"] {
		c.Tokens = fresh.Tokens
		return nil
	}
	if fresh.State.Endpoint != "https://account.guangyapan.com/v1/auth/token" {
		return errors.New("invalid token endpoint")
	}
	d, _, e := g.request(ctx, fresh.State.Endpoint, fresh.State.Headers, map[string]interface{}{"grant_type": "refresh_token", "refresh_token": fresh.Tokens["refresh_token"], "client_id": fresh.State.ClientID})
	if e != nil || d["access_token"] == nil {
		return errors.New("OAuth refresh failed")
	}
	for k, v := range d {
		fresh.Tokens[k] = v
	}
	current, e := g.credential(u)
	if e != nil || current.Generation != fresh.Generation {
		return errors.New("binding changed")
	}
	if e = gyAtomic(filepath.Join(g.dir, "users", u+".json"), fresh); e != nil {
		return e
	}
	c.Tokens = fresh.Tokens
	return nil
}

func (g *gyBackend) memberActive(ctx context.Context, u string) bool {
	if g.memberAuth != nil {
		return g.memberAuth(ctx, u)
	}
	if g.db == nil {
		return false
	}
	var status string
	return g.db.QueryRowContext(ctx, "SELECT status FROM users WHERE name=?", u).Scan(&status) == nil && status == "active"
}
