package app

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// p115SignedTTL bounds how long a signed 115 stream URL stays valid.
	p115SignedTTL = 6 * time.Hour
	// defaultP115STRMHosts mirrors the p115 adapter's P115_CARRIER_HOSTS
	// default: only STRM carriers on this allowlist are rewritten.
	defaultP115STRMHosts = "172.17.0.1:9100"
	// prewarmTimeout bounds a single background adapter exchange. Cold 115
	// share resolution and Guangya restores can exceed the old 4s budget.
	prewarmTimeout = 8 * time.Second
	// prewarmConcurrency caps simultaneous background exchanges so browsing
	// many titles cannot flood the provider APIs.
	prewarmConcurrency = 4
)

// prewarmStats counts background prewarm outcomes for /admin/status.
type prewarmStats struct {
	triggered atomic.Int64
	succeeded atomic.Int64
	failed    atomic.Int64
	skipped   atomic.Int64
}

// playbackFront is the woniu4k port of the wn4k-playback front binary
// (front.go / gy_front.go / front_stream.go). It rewrites managed STRM sources
// (115 shares carrying u=__ME__, Guangya 19120 URLs) into signed public URLs
// and can exchange them for CDN 302 locations through the local p115/gy
// adapters, so woniu4k can act as both the Emby origin and the playback front.
//
// Configuration (all optional; PLAYBACK_REWRITE=1 enables the feature):
//
//	PLAYBACK_REWRITE=1
//	PUBLIC_STREAM_BASE=https://wn4k.example.com  public base of signed URLs
//	STREAM_KEY_FILE=/opt/emby-go/state/secret.key  HMAC key shared with 19410
//	GY_DIR=/opt/emby-go/state/gy                 episodes.json + secret.key
//	GY_STRM_HOSTS=172.17.0.1,101.42.104.195/*    Guangya STRM carrier allowlist
//	P115_LOCAL_URL=http://127.0.0.1:19410        optional server-side exchange
//	GY_LOCAL_URL=http://127.0.0.1:19420
//	MEMBER_AUTH_LISTEN=127.0.0.1:19409           optional bridge listener
//	MEMBER_AUTH_KEY_FILE=.../shared/auth.key     Bearer key for the bridge
//	MEMBER_PORTAL_DATA=.../shared/member         bindings/<member>.json
//	MEMBER_COOKIE_DIR=.../shared/cookies         115 <member>.ck.enc
//	MEMBER_GY_DIR=.../shared/gy                  guangya users/<member>.json
type playbackFront struct {
	public    *url.URL
	key       []byte
	gyDir     string
	p115Local string
	gyLocal   string
	client    *http.Client
	// gyHosts is the Guangya STRM carrier allowlist keyed by lowercase host.
	// nil falls back to defaultGYCarrierHosts.
	gyHosts map[string]gyCarrierHost
	// p115Hosts is the 115 STRM carrier allowlist ("host:port" keys).
	// nil falls back to defaultP115STRMHosts.
	p115Hosts map[string]bool

	memberDataDir    string
	cookieDir        string
	gyUsersDir       string
	authKey          []byte
	memberAuthListen string

	gyMu    sync.Mutex
	gyCache gyAllowlist
	// gySecret caches GY_DIR/secret.key keyed by its mtime and size.
	gySecret     []byte
	gySecretMod  time.Time
	gySecretSize int64

	prewarmOnce     sync.Once
	prewarmSem      chan struct{}
	prewarmMu       sync.Mutex
	prewarmInflight map[string]struct{}
	prewarmCounts   prewarmStats
}

type gyAllowlist struct {
	modTime time.Time
	size    int64
	entries map[string]gyAllowEntry
	index   map[string]string
}

type gyAllowEntry struct {
	Code     string `json:"share_id"`
	Password string `json:"share_code"`
	FID      string `json:"share_fid"`
	Size     int64  `json:"size"`
}

func envOn(k string) bool {
	v := strings.TrimSpace(os.Getenv(k))
	return v == "1" || strings.EqualFold(v, "true")
}

func playbackFrontFromEnv() (*playbackFront, error) {
	if !envOn("PLAYBACK_REWRITE") {
		return nil, nil
	}
	public := strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_STREAM_BASE")), "/")
	base, err := url.Parse(public)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || base.Path != "" {
		return nil, errors.New("PUBLIC_STREAM_BASE must be a scheme://host base URL")
	}
	keyPath := strings.TrimSpace(os.Getenv("STREAM_KEY_FILE"))
	key, err := os.ReadFile(keyPath)
	if keyPath == "" || err != nil || len(key) < 16 {
		return nil, errors.New("STREAM_KEY_FILE with at least 16 bytes required")
	}
	gyHosts, err := gyCarrierHostsFromEnv()
	if err != nil {
		return nil, err
	}
	p115Hosts, err := p115STRMHostsFromEnv()
	if err != nil {
		return nil, err
	}
	p := &playbackFront{
		public:           base,
		key:              key,
		gyDir:            strings.TrimSpace(os.Getenv("GY_DIR")),
		gyHosts:          gyHosts,
		p115Hosts:        p115Hosts,
		p115Local:        strings.TrimRight(strings.TrimSpace(os.Getenv("P115_LOCAL_URL")), "/"),
		gyLocal:          strings.TrimRight(strings.TrimSpace(os.Getenv("GY_LOCAL_URL")), "/"),
		memberDataDir:    strings.TrimRight(strings.TrimSpace(os.Getenv("MEMBER_PORTAL_DATA")), "/"),
		cookieDir:        strings.TrimRight(strings.TrimSpace(os.Getenv("MEMBER_COOKIE_DIR")), "/"),
		gyUsersDir:       strings.TrimRight(strings.TrimSpace(os.Getenv("MEMBER_GY_DIR")), "/"),
		memberAuthListen: strings.TrimSpace(os.Getenv("MEMBER_AUTH_LISTEN")),
		client: &http.Client{
			// Stay below the HTTP server's 60s WriteTimeout so slow adapter
			// exchanges return a consistent 502 instead of a dropped connection.
			Timeout:       45 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
	for _, endpoint := range []string{p.p115Local, p.gyLocal} {
		if endpoint == "" {
			continue
		}
		local, err := url.Parse(endpoint)
		if err != nil || local.Scheme != "http" || local.Host == "" || local.RawQuery != "" || local.Fragment != "" {
			return nil, errors.New("P115_LOCAL_URL / GY_LOCAL_URL must be http://host:port")
		}
	}
	if p.memberAuthListen != "" {
		host, _, err := splitHostPortLoose(p.memberAuthListen)
		if err != nil || (host != "127.0.0.1" && host != "localhost") {
			return nil, errors.New("MEMBER_AUTH_LISTEN must bind a loopback address: " + p.memberAuthListen)
		}
		authPath := strings.TrimSpace(os.Getenv("MEMBER_AUTH_KEY_FILE"))
		authKey, err := os.ReadFile(authPath)
		if authPath == "" || err != nil || len(authKey) < 32 {
			return nil, errors.New("MEMBER_AUTH_KEY_FILE with at least 32 bytes required")
		}
		p.authKey = authKey
	}
	return p, nil
}

func hmacSHA256Hex(key []byte, message string) string {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(message))
	return hex.EncodeToString(h.Sum(nil))
}

// playbackSignature is the 115 stream signature: HMAC-SHA256 over
// "[u|]code|pwd|fid|cid[|exp]", hex, first 40 characters. The optional exp
// suffix keeps signatures without an expiry accepted by older adapters while
// new signed URLs always carry exp. It must stay byte-for-byte compatible with
// the p115 adapter (go-playback/front.go signature()).
func playbackSignature(key []byte, q url.Values) string {
	msg := strings.Join([]string{q.Get("code"), q.Get("pwd"), q.Get("fid"), q.Get("cid")}, "|")
	if u := q.Get("u"); u != "" {
		msg = u + "|" + msg
	}
	if exp := q.Get("exp"); exp != "" {
		msg += "|" + exp
	}
	return hmacSHA256Hex(key, msg)[:40]
}

const (
	// gyCarrierPort is the fixed port of Guangya STRM carrier URLs.
	gyCarrierPort = "19120"
	// defaultGYCarrierHosts mirrors the historical hard-coded carrier list:
	// the docker bridge gy adapter (only /s) and the legacy public carrier
	// host (also /s/<episode>.mkv, marked with the "/*" suffix).
	defaultGYCarrierHosts = "172.17.0.1,101.42.104.195/*"
)

// gyCarrierHost is one allowlisted Guangya STRM carrier host. EpisodePaths
// additionally accepts /s/<path> (the legacy /s/episode<id>.mkv carriers).
type gyCarrierHost struct {
	EpisodePaths bool
}

// parseGYCarrierHosts parses "host,host/*" entries. Hostnames are matched
// case-insensitively; the "/*" suffix allows /s/<path> on that host.
func parseGYCarrierHosts(raw string) (map[string]gyCarrierHost, error) {
	hosts := map[string]gyCarrierHost{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		episodePaths := strings.HasSuffix(entry, "/*")
		host := strings.ToLower(strings.TrimSuffix(entry, "/*"))
		if !validCarrierHost(host) {
			return nil, errors.New("invalid GY_STRM_HOSTS entry: " + entry)
		}
		hosts[host] = gyCarrierHost{EpisodePaths: episodePaths}
	}
	if len(hosts) == 0 {
		return nil, errors.New("GY_STRM_HOSTS must list at least one host")
	}
	return hosts, nil
}

// validCarrierHost accepts plain DNS names and IPv4 literals only: no scheme,
// port, path, wildcard or whitespace.
func validCarrierHost(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for _, c := range h {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}

// gyCarrierHostsFromEnv reads GY_STRM_HOSTS, falling back to
// defaultGYCarrierHosts when unset or blank. A malformed value fails startup.
func gyCarrierHostsFromEnv() (map[string]gyCarrierHost, error) {
	raw := strings.TrimSpace(os.Getenv("GY_STRM_HOSTS"))
	if raw == "" {
		raw = defaultGYCarrierHosts
	}
	return parseGYCarrierHosts(raw)
}

// parseP115STRMHosts parses "host:port,host:port" entries into a lowercase set.
func parseP115STRMHosts(raw string) (map[string]bool, error) {
	hosts := map[string]bool{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		host, port, err := net.SplitHostPort(entry)
		portNum, portErr := strconv.Atoi(port)
		if err != nil || portErr != nil || portNum < 1 || portNum > 65535 || !validCarrierHost(host) {
			return nil, errors.New("invalid P115_STRM_HOSTS entry: " + entry)
		}
		hosts[entry] = true
	}
	if len(hosts) == 0 {
		return nil, errors.New("P115_STRM_HOSTS must list at least one host:port")
	}
	return hosts, nil
}

// p115STRMHostsFromEnv reads P115_STRM_HOSTS, falling back to
// defaultP115STRMHosts when unset or blank. A malformed value fails startup.
func p115STRMHostsFromEnv() (map[string]bool, error) {
	raw := strings.TrimSpace(os.Getenv("P115_STRM_HOSTS"))
	if raw == "" {
		raw = defaultP115STRMHosts
	}
	return parseP115STRMHosts(raw)
}

// managedSTRM reports whether raw is a managed carrier source (a 115 share
// with u=__ME__ or a Guangya carrier URL). Managed sources must never be
// redirected raw to clients when playback rewrite is unavailable.
func managedSTRM(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u == nil || u.Host == "" {
		return false
	}
	if u.Query().Get("u") == "__ME__" {
		return true
	}
	return isGYCarrierURL(u)
}

// isGYCarrierURL matches Guangya STRM carrier URLs using GY_STRM_HOSTS (or
// the historical defaults when unset).
func isGYCarrierURL(u *url.URL) bool {
	if u == nil || u.Port() != gyCarrierPort {
		return false
	}
	hosts, err := gyCarrierHostsFromEnv()
	if err != nil {
		hosts, err = parseGYCarrierHosts(defaultGYCarrierHosts)
		if err != nil {
			return false
		}
	}
	entry, ok := hosts[strings.ToLower(u.Hostname())]
	if !ok {
		return false
	}
	if u.Path == "/s" {
		return true
	}
	return entry.EpisodePaths && strings.HasPrefix(u.Path, "/s/")
}

// isGYPlaybackURL matches the Guangya STRM carriers the front rewrites.
func (p *playbackFront) isGYPlaybackURL(u *url.URL) bool {
	if u == nil || u.Port() != gyCarrierPort {
		return false
	}
	hosts := p.gyHosts
	if hosts == nil {
		parsed, err := parseGYCarrierHosts(defaultGYCarrierHosts)
		if err != nil {
			logErr("parse default GY carrier hosts", err)
			return false
		}
		hosts = parsed
	}
	entry, ok := hosts[strings.ToLower(u.Hostname())]
	if !ok {
		return false
	}
	if u.Path == "/s" {
		return true
	}
	return entry.EpisodePaths && strings.HasPrefix(u.Path, "/s/")
}

func (p *playbackFront) rewrite115(raw, member string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	q := u.Query()
	if q.Get("u") != "__ME__" {
		return "", false
	}
	hosts := p.p115Hosts
	if hosts == nil {
		parsed, err := p115STRMHostsFromEnv()
		if err != nil {
			logErr("parse default P115 carrier hosts", err)
			return "", true
		}
		hosts = parsed
	}
	if !hosts[strings.ToLower(u.Host)] {
		return "", true
	}
	q.Set("u", member)
	q.Set("mode", "302")
	q.Set("exp", strconv.FormatInt(time.Now().Add(p115SignedTTL).Unix(), 10))
	q.Set("sig", playbackSignature(p.key, q))
	u.Scheme = p.public.Scheme
	u.Host = p.public.Host
	u.User = nil
	u.Fragment = ""
	u.RawQuery = q.Encode()
	return u.String(), true
}

// gyEntries loads episodes.json, reusing the parsed allowlist and its
// (code,fid,size) index while the file is unchanged (the production file is
// ~11 MB).
func (p *playbackFront) gyEntries() (map[string]gyAllowEntry, map[string]string, error) {
	if p.gyDir == "" {
		return nil, nil, errors.New("GY_DIR not configured")
	}
	path := filepath.Join(p.gyDir, "episodes.json")
	st, err := os.Stat(path)
	if err != nil {
		return nil, nil, err
	}
	p.gyMu.Lock()
	defer p.gyMu.Unlock()
	if p.gyCache.entries != nil && p.gyCache.index != nil && p.gyCache.modTime.Equal(st.ModTime()) && p.gyCache.size == st.Size() {
		return p.gyCache.entries, p.gyCache.index, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var entries map[string]gyAllowEntry
	if json.Unmarshal(raw, &entries) != nil || entries == nil {
		return nil, nil, errors.New("invalid episodes.json")
	}
	index := make(map[string]string, len(entries))
	for id, v := range entries {
		key := gyEntryKey(v.Code, v.FID, v.Size)
		if _, exists := index[key]; !exists {
			index[key] = id
		}
	}
	p.gyCache = gyAllowlist{modTime: st.ModTime(), size: st.Size(), entries: entries, index: index}
	return entries, index, nil
}

func gyEntryKey(code, fid string, size int64) string {
	return code + "|" + fid + "|" + strconv.FormatInt(size, 10)
}

// gySecretKey loads GY_DIR/secret.key, reusing the cached copy while its mtime
// and size are unchanged.
func (p *playbackFront) gySecretKey() ([]byte, error) {
	if p.gyDir == "" {
		return nil, errors.New("GY_DIR not configured")
	}
	path := filepath.Join(p.gyDir, "secret.key")
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	p.gyMu.Lock()
	defer p.gyMu.Unlock()
	if len(p.gySecret) > 0 && p.gySecretMod.Equal(st.ModTime()) && p.gySecretSize == st.Size() {
		return p.gySecret, nil
	}
	key, err := os.ReadFile(path)
	if err != nil || len(key) == 0 {
		if err == nil {
			err = errors.New("empty secret.key")
		}
		return nil, err
	}
	p.gySecret, p.gySecretMod, p.gySecretSize = key, st.ModTime(), st.Size()
	return key, nil
}

func (p *playbackFront) rewriteGY(raw, member string, now time.Time) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || !p.isGYPlaybackURL(u) {
		return "", false
	}
	key, err := p.gySecretKey()
	if err != nil {
		return "", false
	}
	entries, index, err := p.gyEntries()
	if err != nil {
		return "", false
	}
	q := u.Query()
	indexID := ""
	if size, e := strconv.ParseInt(q.Get("size"), 10, 64); e == nil {
		indexID = index[gyEntryKey(q.Get("code"), q.Get("fid"), size)]
	}
	if indexID == "" && strings.HasPrefix(u.Path, "/s/episode") && strings.HasSuffix(u.Path, ".mkv") {
		id := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/s/episode"), ".mkv")
		if v, ok := entries[id]; ok {
			indexID = id
			q.Set("code", v.Code)
			q.Set("pwd", v.Password)
			q.Set("fid", v.FID)
			q.Set("size", strconv.FormatInt(v.Size, 10))
		}
	}
	if indexID == "" {
		return "", false
	}
	q.Set("u", member)
	q.Set("mode", "302")
	pairs := []string{}
	for _, k := range []string{"u", "code", "pwd", "fid", "size", "mode"} {
		pairs = append(pairs, url.QueryEscape(k)+"="+url.QueryEscape(q.Get(k)))
	}
	q.Set("sig", hmacSHA256Hex(key, "gy-params-v1|"+strings.Join(pairs, "&")))
	q.Set("exp", strconv.FormatInt(now.Add(6*time.Hour).Unix(), 10))
	q.Set("play", hmacSHA256Hex(key, "play|"+indexID+"|"+member+"|"+q.Get("exp")))
	dest := *p.public
	dest.Path = "/gy/s"
	dest.RawQuery = q.Encode()
	return dest.String(), true
}

// rewrite returns the signed public URL for a managed source. managed=false
// means the source is not a 115/Guangya STRM and existing playback paths apply;
// managed=true with an empty URL means the source is managed but cannot be
// signed right now (never fall back to leaking the raw carrier URL).
func (p *playbackFront) rewrite(raw, member string) (signed string, managed bool) {
	if p == nil || raw == "" || member == "" {
		return "", false
	}
	if u, err := url.Parse(raw); err == nil && p.isGYPlaybackURL(u) {
		if s, ok := p.rewriteGY(raw, member, time.Now()); ok {
			return s, true
		}
		return "", true
	}
	if s, ok := p.rewrite115(raw, member); ok {
		return s, true
	}
	return "", false
}

// adapterFor returns the local adapter endpoint for a signed public URL, or ""
// when the URL is not a same-origin /s or /gy/s route.
func (p *playbackFront) adapterFor(signed *url.URL) string {
	if signed == nil || signed.Scheme != p.public.Scheme || signed.Host != p.public.Host || signed.User != nil || signed.Fragment != "" || signed.RawPath != "" {
		return ""
	}
	switch {
	case signed.Path == "/s" || strings.HasPrefix(signed.Path, "/s/"):
		return p.p115Local
	case signed.Path == "/gy/s":
		return p.gyLocal
	}
	return ""
}

func (p *playbackFront) adapterConfigured(signed string) bool {
	u, err := url.Parse(signed)
	return err == nil && p.adapterFor(u) != ""
}

// prewarm asks the matching local adapter (p115 for /s, gy for /gy/s) to
// resolve a signed stream URL in the background so the client's first stream
// request finds a warm redirect cache. Duplicate in-flight prewarms for the
// same member/file are coalesced and concurrency is bounded. Failures are
// ignored; the real request retries synchronously.
func (p *playbackFront) prewarm(signed string) {
	if p == nil || signed == "" {
		return
	}
	dest, err := url.Parse(signed)
	if err != nil {
		return
	}
	endpoint := p.adapterFor(dest)
	if endpoint == "" {
		return
	}
	local, err := url.Parse(endpoint)
	if err != nil || local.Scheme != "http" || local.Host == "" {
		return
	}
	local.Path, local.RawQuery = dest.Path, dest.RawQuery
	target := local.String()
	key := prewarmKey(dest)
	p.prewarmOnce.Do(func() { p.prewarmSem = make(chan struct{}, prewarmConcurrency) })
	p.prewarmMu.Lock()
	if p.prewarmInflight == nil {
		p.prewarmInflight = make(map[string]struct{})
	}
	if _, busy := p.prewarmInflight[key]; busy {
		p.prewarmMu.Unlock()
		return
	}
	p.prewarmInflight[key] = struct{}{}
	p.prewarmMu.Unlock()
	p.prewarmCounts.triggered.Add(1)
	go func() {
		defer func() {
			p.prewarmMu.Lock()
			delete(p.prewarmInflight, key)
			p.prewarmMu.Unlock()
		}()
		select {
		case p.prewarmSem <- struct{}{}:
			defer func() { <-p.prewarmSem }()
		default:
			p.prewarmCounts.skipped.Add(1)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), prewarmTimeout)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			p.prewarmCounts.failed.Add(1)
			return
		}
		req.Header.Set("Accept-Encoding", "identity")
		resp, err := p.client.Do(req)
		if err != nil {
			p.prewarmCounts.failed.Add(1)
			return
		}
		discardBody(resp.Body, 1<<10)
		closeQuietly(resp.Body)
		if resp.StatusCode == http.StatusFound {
			p.prewarmCounts.succeeded.Add(1)
		} else {
			p.prewarmCounts.failed.Add(1)
		}
	}()
}

// prewarmKey identifies the member/file behind a signed URL so repeated
// rewrites with fresh exp/sig values still coalesce while in flight.
func prewarmKey(dest *url.URL) string {
	q := dest.Query()
	if fid := q.Get("fid"); fid != "" {
		return dest.Path + "|" + q.Get("u") + "|" + fid
	}
	return dest.Path + "?" + dest.RawQuery
}

func (p *playbackFront) prewarmSnapshot() M {
	if p == nil {
		return M{"Triggered": int64(0), "Succeeded": int64(0), "Failed": int64(0), "Skipped": int64(0), "InFlight": 0, "Concurrency": prewarmConcurrency}
	}
	p.prewarmMu.Lock()
	inflight := len(p.prewarmInflight)
	p.prewarmMu.Unlock()
	return M{
		"Triggered":   p.prewarmCounts.triggered.Load(),
		"Succeeded":   p.prewarmCounts.succeeded.Load(),
		"Failed":      p.prewarmCounts.failed.Load(),
		"Skipped":     p.prewarmCounts.skipped.Load(),
		"InFlight":    inflight,
		"Concurrency": prewarmConcurrency,
	}
}

// resolveStream exchanges a signed URL for a CDN location through the local
// adapter. Only signed, same-origin member routes reach the fixed adapters;
// the returned redirect is never followed and no Emby credential is forwarded.
func (p *playbackFront) resolveStream(r *http.Request, signed string) (string, int) {
	dest, err := url.Parse(signed)
	if err != nil {
		return "", http.StatusBadGateway
	}
	endpoint := p.adapterFor(dest)
	if endpoint == "" {
		return "", http.StatusBadGateway
	}
	local, err := url.Parse(endpoint)
	if err != nil || local.Scheme != "http" || local.Host == "" {
		return "", http.StatusBadGateway
	}
	local.Path, local.RawQuery = dest.Path, dest.RawQuery
	// HEAD must not trigger a cloud restore; preserve the adapter's HEAD policy.
	method := r.Method
	if method != "HEAD" {
		method = "GET"
	}
	req, err := http.NewRequestWithContext(r.Context(), method, local.String(), nil)
	if err != nil {
		return "", http.StatusBadGateway
	}
	for _, h := range []string{"User-Agent", "Range", "If-Range"} {
		req.Header[h] = append([]string(nil), r.Header.Values(h)...)
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := p.client.Do(req)
	if err != nil {
		return "", http.StatusBadGateway
	}
	defer closeQuietly(resp.Body)
	if resp.StatusCode != http.StatusFound {
		switch resp.StatusCode {
		case 400, 401, 403, 404, 409, 429, 503:
			return "", resp.StatusCode
		}
		return "", http.StatusBadGateway
	}
	target, err := url.Parse(resp.Header.Get("Location"))
	if err != nil || (target.Scheme != "https" && target.Scheme != "http") || target.Host == "" || target.User != nil || target.Fragment != "" || target.Host == p.public.Host || strings.ContainsAny(target.String(), "\r\n") {
		return "", http.StatusBadGateway
	}
	return target.String(), 0
}

// proxyPlaybackAdapter forwards signed playback requests (/s and /gy/s) to
// the local p115/guangya adapters. It lets the public stream host point at
// woniu4k itself instead of a separate nginx location, and it never forwards
// Emby credentials or follows redirects. It returns false for other paths.
func (a *App) proxyPlaybackAdapter(w http.ResponseWriter, r *http.Request) bool {
	p := a.playFront
	if p == nil {
		return false
	}
	path := r.URL.Path
	var endpoint string
	switch {
	case path == "/s" || strings.HasPrefix(path, "/s/"):
		endpoint = p.p115Local
	case path == "/gy/s":
		endpoint = p.gyLocal
	default:
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		w.Header().Set("Cache-Control", "no-store")
		fail(w, http.StatusMethodNotAllowed, "GET or HEAD required")
		return true
	}
	if endpoint == "" {
		w.Header().Set("Cache-Control", "no-store")
		fail(w, http.StatusServiceUnavailable, "播放适配器未配置")
		return true
	}
	if r.URL.Query().Get("sig") == "" {
		w.Header().Set("Cache-Control", "no-store")
		fail(w, http.StatusForbidden, "签名无效")
		return true
	}
	local, err := url.Parse(endpoint)
	if err != nil || local.Scheme != "http" || local.Host == "" {
		w.Header().Set("Cache-Control", "no-store")
		fail(w, http.StatusBadGateway, "播放适配器不可用")
		return true
	}
	local.Path, local.RawQuery = path, r.URL.RawQuery
	req, err := http.NewRequestWithContext(r.Context(), r.Method, local.String(), nil)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		fail(w, http.StatusBadGateway, "播放适配器不可用")
		return true
	}
	for _, h := range []string{"User-Agent", "Range", "If-Range"} {
		req.Header[h] = append([]string(nil), r.Header.Values(h)...)
	}
	req.Header.Set("Accept-Encoding", "identity")
	resp, err := p.client.Do(req)
	if err != nil {
		w.Header().Set("Cache-Control", "no-store")
		fail(w, http.StatusBadGateway, "播放适配器不可用")
		return true
	}
	defer closeQuietly(resp.Body)
	w.Header().Set("Cache-Control", "no-store")
	if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.StatusCode != http.StatusNotModified {
		location := strings.TrimSpace(resp.Header.Get("Location"))
		if target, ok := p.safeRedirectTarget(location); !ok {
			fail(w, http.StatusBadGateway, "播放适配器返回无效跳转")
			return true
		} else {
			w.Header().Set("Location", target)
		}
		w.WriteHeader(resp.StatusCode)
		return true
	}
	for _, h := range []string{"Content-Type", "Retry-After", "Allow"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	if r.Method != http.MethodHead {
		if _, err := io.Copy(w, io.LimitReader(resp.Body, 1<<16)); err != nil {
			logErr("copy upstream response", err)
		}
	}
	return true
}

// safeRedirectTarget accepts only absolute http(s) redirects that stay off the
// public playback host, so an adapter response cannot loop back or inject
// headers.
func (p *playbackFront) safeRedirectTarget(raw string) (string, bool) {
	if raw == "" || strings.ContainsAny(raw, "\r\n") {
		return "", false
	}
	target, err := url.Parse(raw)
	if err != nil || (target.Scheme != "https" && target.Scheme != "http") || target.Host == "" || target.User != nil || target.Fragment != "" || target.Host == p.public.Host {
		return "", false
	}
	return target.String(), true
}

// playbackPath returns the signed public URL for a managed STRM source, or ""
// when the source is not managed or cannot be signed.
func (a *App) playbackPath(x Item, u User) string {
	if a.playFront == nil || u.API || u.Name == "" || x.URL == "" {
		return ""
	}
	signed, managed := a.playFront.rewrite(x.URL, u.Name)
	if !managed || signed == "" {
		return ""
	}
	return signed
}

// servePlaybackFront handles /Videos/{id}/stream for managed sources. It
// returns false when the source is not managed so the existing STRM paths run.
func (a *App) servePlaybackFront(w http.ResponseWriter, r *http.Request, u User, x Item) bool {
	if a.playFront == nil || u.API || u.Name == "" || x.URL == "" {
		return false
	}
	signed, managed := a.playFront.rewrite(x.URL, u.Name)
	if !managed {
		return false
	}
	if signed == "" {
		log.Printf("playback rewrite unavailable item=%s user=%s", x.ID, u.Name)
		fail(w, http.StatusBadGateway, "播放源暂不可用")
		return true
	}
	location, status := signed, 0
	if a.playFront.adapterConfigured(signed) {
		location, status = a.playFront.resolveStream(r, signed)
	}
	if status != 0 {
		log.Printf("playback stream unavailable item=%s user=%s status=%d", x.ID, u.Name, status)
		w.Header().Set("Cache-Control", "no-store")
		fail(w, status, "播放源暂不可用")
		return true
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusFound)
	return true
}

// authorizeMember mirrors app/domains/member_portal/playback_bridge.py for the
// p115/gy adapters: the member must be an existing woniu4k user with playback
// allowed, hold a binding record for the provider, and own a regular
// (non-symlink) credential file. Administrators are rejected unless
// allow_admin_play is enabled (see App.allowAdminPlay).
func (p *playbackFront) authorizeMember(a *App, member, provider string) bool {
	if p == nil || a == nil {
		return false
	}
	if provider != "115" && provider != "guangya" {
		return false
	}
	if !validMemberName(member) {
		return false
	}
	var uid string
	var admin bool
	if e := a.db.QueryRow("SELECT id, admin FROM users WHERE name=?", member).Scan(&uid, &admin); e != nil {
		return false
	}
	if admin && !a.allowAdminPlay() {
		return false
	}
	if a.memberBlockedByID(uid) != "" {
		return false
	}
	if !a.canPlay(uid) {
		return false
	}
	if p.memberDataDir == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(p.memberDataDir, "bindings", member+".json"))
	if err != nil {
		return false
	}
	var record struct {
		Member    string                     `json:"member"`
		Providers map[string]json.RawMessage `json:"providers"`
	}
	if json.Unmarshal(raw, &record) != nil || record.Member != member {
		return false
	}
	if _, ok := record.Providers[provider]; !ok {
		return false
	}
	var credential string
	if provider == "115" {
		if p.cookieDir == "" {
			return false
		}
		credential = filepath.Join(p.cookieDir, member+".ck.enc")
	} else {
		credential = p.gyCredentialPath(member)
		if credential == "" {
			return false
		}
	}
	st, err := os.Lstat(credential)
	return err == nil && st.Mode().IsRegular()
}

// gyCredentialPath returns the Guangya credential file for a member. The gy
// adapter and the member center store credentials under users/<member>.json;
// the legacy flat layout is accepted as a fallback for earlier deployments.
func (p *playbackFront) gyCredentialPath(member string) string {
	if p == nil || p.gyUsersDir == "" {
		return ""
	}
	primary := filepath.Join(p.gyUsersDir, "users", member+".json")
	if st, err := os.Lstat(primary); err == nil && st.Mode().IsRegular() {
		return primary
	}
	return filepath.Join(p.gyUsersDir, member+".json")
}

// streamItem resolves the MediaSourceId query parameter to the matching
// version of x. Unknown or foreign ids fall back to x itself.
func (a *App) streamItem(x Item, r *http.Request) Item {
	sid := strings.TrimSpace(q(r, "MediaSourceId"))
	if sid == "" || sid == x.ID {
		return x
	}
	for _, v := range a.versions(x) {
		if v.ID == sid && v.URL != "" {
			return v
		}
	}
	return x
}

// playbackStatus summarises playback rewrite configuration and adapter
// reachability for /health and /admin/status. It never fails the caller.
func (a *App) playbackStatus(ctx context.Context) M {
	p := a.playFront
	if p == nil {
		return M{"Enabled": false}
	}
	out := M{
		"Enabled":          true,
		"PublicStreamBase": p.public.String(),
		"MemberAuthBridge": p.memberAuthListen != "",
		"MemberDataDir":    p.memberDataDir,
		"CookieDir":        p.cookieDir,
		"GuangyaDir":       p.gyUsersDir,
		"Prewarm":          p.prewarmSnapshot(),
	}
	type result struct {
		key string
		val M
	}
	ch := make(chan result, 2)
	// adapterStats fetches the loopback-only adapter counters (/stats).
	// Missing or malformed responses are omitted rather than failing status.
	adapterStats := func(endpoint string) M {
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "http" || u.Host == "" {
			return nil
		}
		u.Path, u.RawQuery, u.Fragment = "/stats", "", ""
		client := &http.Client{Timeout: 1200 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil
		}
		defer closeQuietly(resp.Body)
		if resp.StatusCode != http.StatusOK {
			discardBody(resp.Body, 1024)
			return nil
		}
		var out M
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out) != nil {
			return nil
		}
		return out
	}
	probe := func(key, endpoint string) {
		if endpoint == "" {
			ch <- result{key, M{"Configured": false, "Healthy": false}}
			return
		}
		u, err := url.Parse(endpoint)
		if err != nil || u.Scheme != "http" || u.Host == "" {
			ch <- result{key, M{"Configured": true, "Healthy": false}}
			return
		}
		u.Path, u.RawQuery, u.Fragment = "/healthz", "", ""
		client := &http.Client{Timeout: 1200 * time.Millisecond, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			ch <- result{key, M{"Configured": true, "Healthy": false}}
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			ch <- result{key, M{"Configured": true, "Healthy": false}}
			return
		}
		discardBody(resp.Body, 1024)
		closeQuietly(resp.Body)
		val := M{"Configured": true, "Healthy": resp.StatusCode == http.StatusOK}
		if val["Healthy"] == true {
			if stats := adapterStats(endpoint); stats != nil {
				val["Stats"] = stats
			}
		}
		ch <- result{key, val}
	}
	go probe("P115", p.p115Local)
	go probe("Guangya", p.gyLocal)
	for i := 0; i < 2; i++ {
		r := <-ch
		out[r.key] = r.val
	}
	return out
}

func (p *playbackFront) memberAuthHandler(a *App) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		writeBytes(w, []byte(`{"ok":true}`))
	})
	mux.HandleFunc("/internal/member/authorize", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		deny := func(status int) {
			w.WriteHeader(status)
			writeBytes(w, []byte(`{"allowed":false}`))
		}
		if r.Method != http.MethodGet {
			deny(http.StatusMethodNotAllowed)
			return
		}
		want := "Bearer " + hex.EncodeToString(p.authKey)
		if !hmac.Equal([]byte(r.Header.Get("Authorization")), []byte(want)) {
			deny(http.StatusForbidden)
			return
		}
		query := r.URL.Query()
		if len(query["member"]) != 1 || len(query["provider"]) != 1 || !p.authorizeMember(a, query.Get("member"), query.Get("provider")) {
			deny(http.StatusForbidden)
			return
		}
		writeBytes(w, []byte(`{"allowed":true}`))
	})
	return mux
}

// startMemberAuthBridge serves the adapter-facing authorize endpoint on a
// loopback listener (MEMBER_AUTH_LISTEN). It never exposes other woniu4k routes.
func startMemberAuthBridge(a *App, p *playbackFront) *http.Server {
	if p == nil || p.memberAuthListen == "" {
		return nil
	}
	host, _, err := splitHostPortLoose(p.memberAuthListen)
	if err != nil || (host != "127.0.0.1" && host != "localhost") {
		// playbackFrontFromEnv already rejects non-loopback listeners.
		log.Printf("member auth bridge disabled: MEMBER_AUTH_LISTEN must bind a loopback address: %s", p.memberAuthListen)
		return nil
	}
	srv := &http.Server{Addr: p.memberAuthListen, Handler: p.memberAuthHandler(a), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() {
		log.Printf("playback member auth bridge listening %s", p.memberAuthListen)
		if e := srv.ListenAndServe(); e != nil && e != http.ErrServerClosed {
			log.Printf("playback member auth bridge stopped: %v", e)
		}
	}()
	return srv
}

func splitHostPortLoose(addr string) (string, string, error) {
	i := strings.LastIndex(addr, ":")
	if i < 0 {
		return "", "", errors.New("missing port")
	}
	host := strings.Trim(addr[:i], "[]")
	port := addr[i+1:]
	if _, err := strconv.Atoi(port); err != nil || port == "" {
		return "", "", errors.New("invalid port")
	}
	return host, port, nil
}
