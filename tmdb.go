package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// On-demand TMDB enrichment with bounded caches.
//
// Design goals:
//   - Never scrape the whole library. Metadata is fetched lazily when an item is
//     viewed (detail) or listed without local artwork (poster wall / episodes).
//   - Local NFO and local image files always win; TMDB only fills missing fields.
//   - Memory stays bounded: no unbounded in-process maps, a small concurrency
//     semaphore for outbound requests, metadata cached in PostgreSQL with TTL and
//     row cap, images cached on disk with a size cap and age cap.

var (
	errTMDBDisabled = errors.New("tmdb disabled")
	errTMDBNoMatch  = errors.New("tmdb no match")
	errTMDBBackoff  = errors.New("tmdb backoff")
)

type tmdbConfig struct {
	key         string
	lang        string
	apiBase     string
	imageBase   string
	cacheDir    string
	cacheDays   int
	imageDays   int
	cacheMax    int64
	concurrency int
	timeout     time.Duration
	listBudget  time.Duration
}

type tmdbCall struct {
	done chan struct{}
	err  error
}

type tmdbState struct {
	cfg        tmdbConfig
	enabled    bool
	http       *http.Client
	sem        chan struct{}
	mu         sync.Mutex
	inflight   map[string]*tmdbCall
	cacheMu    sync.Mutex
	cacheBytes int64
	lastPrune  time.Time
}

func envPositiveInt(name string, def int) int {
	v := strings.TrimSpace(os.Getenv(name))
	if v == "" {
		return def
	}
	n, e := strconv.Atoi(v)
	if e != nil || n <= 0 {
		return def
	}
	return n
}

func envMillis(name string, def int) time.Duration {
	return time.Duration(envPositiveInt(name, def)) * time.Millisecond
}

func (a *App) tmdbInit() {
	cfg := tmdbConfig{
		key:         strings.TrimSpace(os.Getenv("TMDB_API_KEY")),
		lang:        strings.TrimSpace(os.Getenv("TMDB_LANG")),
		apiBase:     strings.TrimRight(strings.TrimSpace(os.Getenv("TMDB_API_BASE")), "/"),
		imageBase:   strings.TrimRight(strings.TrimSpace(os.Getenv("TMDB_IMAGE_BASE")), "/"),
		cacheDir:    strings.TrimSpace(os.Getenv("TMDB_CACHE_DIR")),
		cacheDays:   envPositiveInt("TMDB_CACHE_DAYS", 30),
		imageDays:   envPositiveInt("TMDB_IMAGE_DAYS", 90),
		concurrency: envPositiveInt("TMDB_MAX_CONCURRENCY", 3),
		timeout:     envMillis("TMDB_TIMEOUT_MS", 5000),
		listBudget:  envMillis("TMDB_LIST_BUDGET_MS", 2500),
	}
	if cfg.lang == "" {
		cfg.lang = "zh-CN"
	}
	if cfg.apiBase == "" {
		cfg.apiBase = "https://api.themoviedb.org/3"
	}
	if cfg.imageBase == "" {
		cfg.imageBase = "https://image.tmdb.org/t/p"
	}
	if cfg.cacheDir == "" {
		root := strings.TrimSpace(os.Getenv("MEDIA_INFO_ROOT"))
		if root == "" {
			root = "/app/data"
		}
		cfg.cacheDir = filepath.Join(root, "tmdb-cache")
	}
	if cfg.concurrency > 8 {
		cfg.concurrency = 8
	}
	cfg.cacheMax = int64(envPositiveInt("TMDB_CACHE_MAX_MB", 512)) << 20
	a.tmdb = tmdbState{
		cfg:      cfg,
		enabled:  cfg.key != "",
		http:     &http.Client{Timeout: cfg.timeout},
		sem:      make(chan struct{}, cfg.concurrency),
		inflight: map[string]*tmdbCall{},
	}
}

func (a *App) tmdbSchema() error {
	_, e := a.db.Exec(`CREATE TABLE IF NOT EXISTS tmdb_cache(
 key TEXT PRIMARY KEY,
 data TEXT NOT NULL,
 updated BIGINT NOT NULL,
 expires BIGINT NOT NULL);
CREATE INDEX IF NOT EXISTS tmdb_cache_expires ON tmdb_cache(expires);
CREATE TABLE IF NOT EXISTS tmdb_items(
 item TEXT PRIMARY KEY REFERENCES items(id) ON DELETE CASCADE,
 media TEXT NOT NULL DEFAULT '',
 tmdb_id BIGINT NOT NULL DEFAULT 0,
 poster TEXT NOT NULL DEFAULT '',
 backdrop TEXT NOT NULL DEFAULT '',
 still TEXT NOT NULL DEFAULT '',
 year BIGINT NOT NULL DEFAULT 0,
 overview TEXT NOT NULL DEFAULT '',
 updated BIGINT NOT NULL DEFAULT 0,
 applied BIGINT NOT NULL DEFAULT 0,
 failed_until BIGINT NOT NULL DEFAULT 0);`)
	return e
}

// ---- bounded single-flight ----

func (a *App) tmdbDo(key string, fn func() error) error {
	s := &a.tmdb
	s.mu.Lock()
	if c, ok := s.inflight[key]; ok {
		s.mu.Unlock()
		<-c.done
		return c.err
	}
	c := &tmdbCall{done: make(chan struct{})}
	s.inflight[key] = c
	s.mu.Unlock()
	c.err = fn()
	s.mu.Lock()
	delete(s.inflight, key)
	s.mu.Unlock()
	close(c.done)
	return c.err
}

func (a *App) tmdbCallAsync(key string, fn func() error) *tmdbCall {
	s := &a.tmdb
	s.mu.Lock()
	if c, ok := s.inflight[key]; ok {
		s.mu.Unlock()
		return c
	}
	c := &tmdbCall{done: make(chan struct{})}
	s.inflight[key] = c
	s.mu.Unlock()
	go func() {
		c.err = fn()
		s.mu.Lock()
		delete(s.inflight, key)
		s.mu.Unlock()
		close(c.done)
	}()
	return c
}

// ---- cache primitives ----

func (a *App) tmdbCacheGet(key string) (string, int64, bool) {
	var data string
	var updated int64
	if a.db.QueryRow("SELECT data,updated FROM tmdb_cache WHERE key=? AND expires>?", key, time.Now().Unix()).Scan(&data, &updated) != nil {
		return "", 0, false
	}
	return data, updated, true
}

func (a *App) tmdbCachePut(key, data string, ttl time.Duration) {
	now := time.Now().Unix()
	expires := now + int64(ttl/time.Second)
	if expires <= now {
		expires = now + 60
	}
	a.logExec("store tmdb cache", "INSERT INTO tmdb_cache(key,data,updated,expires) VALUES(?,?,?,?) ON CONFLICT(key) DO UPDATE SET data=excluded.data,updated=excluded.updated,expires=excluded.expires", key, data, now, expires)
}

func (a *App) tmdbMarkFail(key string) {
	a.tmdbCachePut("fail:"+key, "1", 10*time.Minute)
}

func (a *App) tmdbBackoff(key string) bool {
	_, _, ok := a.tmdbCacheGet("fail:" + key)
	return ok
}

func (a *App) tmdbCacheTTL() time.Duration {
	return time.Duration(a.tmdb.cfg.cacheDays) * 24 * time.Hour
}

// ---- HTTP ----

func (a *App) tmdbGet(path string, params url.Values) ([]byte, error) {
	if params == nil {
		params = url.Values{}
	}
	if params.Get("language") == "" {
		params.Set("language", a.tmdb.cfg.lang)
	}
	target := a.tmdb.cfg.apiBase + path
	key := a.tmdb.cfg.key
	var req *http.Request
	var e error
	if strings.HasPrefix(key, "eyJ") {
		req, e = http.NewRequest("GET", target+"?"+params.Encode(), nil)
		if e == nil {
			req.Header.Set("Authorization", "Bearer "+key)
		}
	} else {
		params.Set("api_key", key)
		req, e = http.NewRequest("GET", target+"?"+params.Encode(), nil)
	}
	if e != nil {
		return nil, e
	}
	req.Header.Set("Accept", "application/json")
	select {
	case a.tmdb.sem <- struct{}{}:
		defer func() { <-a.tmdb.sem }()
	case <-time.After(10 * time.Second):
		return nil, errors.New("tmdb busy")
	}
	res, e := a.tmdb.http.Do(req)
	if e != nil {
		return nil, e
	}
	defer closeQuietly(res.Body)
	if res.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
		return nil, fmt.Errorf("tmdb http %d", res.StatusCode)
	}
	b, e := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if e != nil {
		return nil, e
	}
	return b, nil
}

// ---- normalized payloads ----

type tmdbPerson struct {
	Name    string `json:"name"`
	Role    string `json:"role,omitempty"`
	Profile string `json:"profile,omitempty"`
}

type tmdbSeasonInfo struct {
	Number  int    `json:"number"`
	Name    string `json:"name,omitempty"`
	Poster  string `json:"poster,omitempty"`
	AirDate string `json:"air_date,omitempty"`
}

type tmdbMeta struct {
	Media         string           `json:"media"`
	ID            int64            `json:"id"`
	Title         string           `json:"title,omitempty"`
	OriginalTitle string           `json:"original_title,omitempty"`
	Overview      string           `json:"overview,omitempty"`
	Tagline       string           `json:"tagline,omitempty"`
	Genres        []string         `json:"genres,omitempty"`
	Studios       []string         `json:"studios,omitempty"`
	Rating        float64          `json:"rating,omitempty"`
	Runtime       int              `json:"runtime,omitempty"`
	Premiere      string           `json:"premiere,omitempty"`
	Year          int              `json:"year,omitempty"`
	IMDB          string           `json:"imdb,omitempty"`
	Poster        string           `json:"poster,omitempty"`
	Backdrop      string           `json:"backdrop,omitempty"`
	Cast          []tmdbPerson     `json:"cast,omitempty"`
	Directors     []tmdbPerson     `json:"directors,omitempty"`
	Seasons       []tmdbSeasonInfo `json:"seasons,omitempty"`
}

type tmdbEpisode struct {
	Number   int     `json:"number"`
	Name     string  `json:"name,omitempty"`
	Overview string  `json:"overview,omitempty"`
	Still    string  `json:"still,omitempty"`
	AirDate  string  `json:"air_date,omitempty"`
	Runtime  int     `json:"runtime,omitempty"`
	Rating   float64 `json:"rating,omitempty"`
}

type tmdbSeason struct {
	Episodes []tmdbEpisode `json:"episodes,omitempty"`
}

func (s tmdbSeason) find(n int) (tmdbEpisode, bool) {
	for _, ep := range s.Episodes {
		if ep.Number == n {
			return ep, true
		}
	}
	return tmdbEpisode{}, false
}

func findTMDBSeason(m tmdbMeta, n int) (tmdbSeasonInfo, bool) {
	for _, s := range m.Seasons {
		if s.Number == n {
			return s, true
		}
	}
	return tmdbSeasonInfo{}, false
}

type tmdbRawPerson struct {
	Name        string `json:"name"`
	Character   string `json:"character"`
	Job         string `json:"job"`
	ProfilePath string `json:"profile_path"`
}

type tmdbRawNamed struct {
	Name string `json:"name"`
}

type tmdbRawMovie struct {
	ID                  int64           `json:"id"`
	Title               string          `json:"title"`
	OriginalTitle       string          `json:"original_title"`
	Overview            string          `json:"overview"`
	Tagline             string          `json:"tagline"`
	Genres              []tmdbRawNamed  `json:"genres"`
	ProductionCompanies []tmdbRawNamed  `json:"production_companies"`
	VoteAverage         float64         `json:"vote_average"`
	Runtime             int             `json:"runtime"`
	ReleaseDate         string          `json:"release_date"`
	PosterPath          string          `json:"poster_path"`
	BackdropPath        string          `json:"backdrop_path"`
	IMDBID              string          `json:"imdb_id"`
	Credits             struct {
		Cast []tmdbRawPerson `json:"cast"`
		Crew []tmdbRawPerson `json:"crew"`
	} `json:"credits"`
	ExternalIDs struct {
		IMDBID string `json:"imdb_id"`
	} `json:"external_ids"`
}

type tmdbRawTV struct {
	ID                  int64          `json:"id"`
	Name                string         `json:"name"`
	OriginalName        string         `json:"original_name"`
	Overview            string         `json:"overview"`
	Tagline             string         `json:"tagline"`
	Genres              []tmdbRawNamed `json:"genres"`
	ProductionCompanies []tmdbRawNamed `json:"production_companies"`
	Networks            []tmdbRawNamed `json:"networks"`
	VoteAverage         float64        `json:"vote_average"`
	EpisodeRunTime      []int          `json:"episode_run_time"`
	FirstAirDate        string         `json:"first_air_date"`
	PosterPath          string         `json:"poster_path"`
	BackdropPath        string         `json:"backdrop_path"`
	CreatedBy           []struct {
		Name        string `json:"name"`
		ProfilePath string `json:"profile_path"`
	} `json:"created_by"`
	Credits struct {
		Cast []tmdbRawPerson `json:"cast"`
		Crew []tmdbRawPerson `json:"crew"`
	} `json:"credits"`
	ExternalIDs struct {
		IMDBID string `json:"imdb_id"`
	} `json:"external_ids"`
	Seasons []struct {
		SeasonNumber int    `json:"season_number"`
		Name         string `json:"name"`
		PosterPath   string `json:"poster_path"`
		AirDate      string `json:"air_date"`
	} `json:"seasons"`
}

type tmdbRawSeason struct {
	Episodes []struct {
		EpisodeNumber int     `json:"episode_number"`
		Name          string  `json:"name"`
		Overview      string  `json:"overview"`
		StillPath     string  `json:"still_path"`
		AirDate       string  `json:"air_date"`
		Runtime       int     `json:"runtime"`
		VoteAverage   float64 `json:"vote_average"`
	} `json:"episodes"`
}

func appendUniqueString(list []string, v string) []string {
	v = strings.TrimSpace(v)
	if v == "" {
		return list
	}
	for _, x := range list {
		if strings.EqualFold(x, v) {
			return list
		}
	}
	return append(list, v)
}

func appendUniquePerson(list []tmdbPerson, v tmdbPerson) []tmdbPerson {
	if strings.TrimSpace(v.Name) == "" {
		return list
	}
	for _, x := range list {
		if strings.EqualFold(x.Name, v.Name) {
			return list
		}
	}
	return append(list, v)
}

func yearOf(date string) int {
	if len(date) >= 4 {
		if y, e := strconv.Atoi(date[:4]); e == nil && y > 1800 {
			return y
		}
	}
	return 0
}

func normalizeMovie(raw tmdbRawMovie) tmdbMeta {
	m := tmdbMeta{
		Media: "movie", ID: raw.ID, Title: raw.Title, OriginalTitle: raw.OriginalTitle,
		Overview: strings.TrimSpace(raw.Overview), Tagline: raw.Tagline,
		Rating: raw.VoteAverage, Runtime: raw.Runtime, Premiere: raw.ReleaseDate,
		Year: yearOf(raw.ReleaseDate), Poster: raw.PosterPath, Backdrop: raw.BackdropPath,
		IMDB: raw.IMDBID,
	}
	if m.IMDB == "" {
		m.IMDB = raw.ExternalIDs.IMDBID
	}
	for _, g := range raw.Genres {
		m.Genres = appendUniqueString(m.Genres, g.Name)
	}
	for _, c := range raw.ProductionCompanies {
		m.Studios = appendUniqueString(m.Studios, c.Name)
	}
	for i, c := range raw.Credits.Cast {
		if i >= 20 {
			break
		}
		m.Cast = append(m.Cast, tmdbPerson{Name: c.Name, Role: c.Character, Profile: c.ProfilePath})
	}
	for _, c := range raw.Credits.Crew {
		if strings.EqualFold(c.Job, "Director") {
			m.Directors = appendUniquePerson(m.Directors, tmdbPerson{Name: c.Name, Profile: c.ProfilePath})
		}
	}
	return m
}

func normalizeTV(raw tmdbRawTV) tmdbMeta {
	m := tmdbMeta{
		Media: "tv", ID: raw.ID, Title: raw.Name, OriginalTitle: raw.OriginalName,
		Overview: strings.TrimSpace(raw.Overview), Tagline: raw.Tagline,
		Rating: raw.VoteAverage, Premiere: raw.FirstAirDate, Year: yearOf(raw.FirstAirDate),
		Poster: raw.PosterPath, Backdrop: raw.BackdropPath, IMDB: raw.ExternalIDs.IMDBID,
	}
	if len(raw.EpisodeRunTime) > 0 {
		m.Runtime = raw.EpisodeRunTime[0]
	}
	for _, g := range raw.Genres {
		m.Genres = appendUniqueString(m.Genres, g.Name)
	}
	for _, c := range raw.ProductionCompanies {
		m.Studios = appendUniqueString(m.Studios, c.Name)
	}
	for _, c := range raw.Networks {
		m.Studios = appendUniqueString(m.Studios, c.Name)
	}
	for i, c := range raw.Credits.Cast {
		if i >= 20 {
			break
		}
		m.Cast = append(m.Cast, tmdbPerson{Name: c.Name, Role: c.Character, Profile: c.ProfilePath})
	}
	for _, c := range raw.CreatedBy {
		m.Directors = appendUniquePerson(m.Directors, tmdbPerson{Name: c.Name, Profile: c.ProfilePath})
	}
	for _, c := range raw.Credits.Crew {
		if strings.EqualFold(c.Job, "Director") || strings.EqualFold(c.Job, "Series Director") {
			m.Directors = appendUniquePerson(m.Directors, tmdbPerson{Name: c.Name, Profile: c.ProfilePath})
		}
	}
	for _, s := range raw.Seasons {
		m.Seasons = append(m.Seasons, tmdbSeasonInfo{Number: s.SeasonNumber, Name: s.Name, Poster: s.PosterPath, AirDate: s.AirDate})
	}
	return m
}

func normalizeSeason(raw tmdbRawSeason) tmdbSeason {
	out := tmdbSeason{Episodes: make([]tmdbEpisode, 0, len(raw.Episodes))}
	for _, ep := range raw.Episodes {
		out.Episodes = append(out.Episodes, tmdbEpisode{
			Number: ep.EpisodeNumber, Name: ep.Name, Overview: strings.TrimSpace(ep.Overview),
			Still: ep.StillPath, AirDate: ep.AirDate, Runtime: ep.Runtime, Rating: ep.VoteAverage,
		})
	}
	return out
}

// ---- fetch: meta / season / search ----

func (a *App) tmdbMetaCached(media string, id int64) (tmdbMeta, bool) {
	if id <= 0 || media == "" {
		return tmdbMeta{}, false
	}
	key := fmt.Sprintf("meta:%s:%d:%s", media, id, a.tmdb.cfg.lang)
	raw, _, ok := a.tmdbCacheGet(key)
	if !ok {
		return tmdbMeta{}, false
	}
	var m tmdbMeta
	if json.Unmarshal([]byte(raw), &m) != nil {
		return tmdbMeta{}, false
	}
	return m, true
}

func (a *App) tmdbMetaFetch(media string, id int64) (tmdbMeta, error) {
	if id <= 0 || (media != "movie" && media != "tv") {
		return tmdbMeta{}, errTMDBNoMatch
	}
	if m, ok := a.tmdbMetaCached(media, id); ok {
		return m, nil
	}
	key := fmt.Sprintf("meta:%s:%d:%s", media, id, a.tmdb.cfg.lang)
	if a.tmdbBackoff(key) {
		return tmdbMeta{}, errTMDBBackoff
	}
	e := a.tmdbDo(key, func() error {
		if _, ok := a.tmdbMetaCached(media, id); ok {
			return nil
		}
		if a.tmdbBackoff(key) {
			return errTMDBBackoff
		}
		path := "/movie/" + strconv.FormatInt(id, 10)
		if media == "tv" {
			path = "/tv/" + strconv.FormatInt(id, 10)
		}
		b, e := a.tmdbGet(path, url.Values{"append_to_response": {"credits,external_ids"}})
		if e != nil {
			a.tmdbMarkFail(key)
			return e
		}
		var out tmdbMeta
		if media == "movie" {
			var raw tmdbRawMovie
			if e := json.Unmarshal(b, &raw); e != nil {
				a.tmdbMarkFail(key)
				return e
			}
			out = normalizeMovie(raw)
		} else {
			var raw tmdbRawTV
			if e := json.Unmarshal(b, &raw); e != nil {
				a.tmdbMarkFail(key)
				return e
			}
			out = normalizeTV(raw)
		}
		if out.ID == 0 {
			out.ID = id
		}
		out.Media = media
		jb, _ := json.Marshal(out)
		a.tmdbCachePut(key, string(jb), a.tmdbCacheTTL())
		return nil
	})
	if e != nil {
		return tmdbMeta{}, e
	}
	m, ok := a.tmdbMetaCached(media, id)
	if !ok {
		return tmdbMeta{}, errors.New("tmdb meta unavailable")
	}
	return m, nil
}

func (a *App) tmdbSeasonCached(tvID int64, season int) (tmdbSeason, bool) {
	if tvID <= 0 || season <= 0 {
		return tmdbSeason{}, false
	}
	key := fmt.Sprintf("season:tv:%d:%d:%s", tvID, season, a.tmdb.cfg.lang)
	raw, _, ok := a.tmdbCacheGet(key)
	if !ok {
		return tmdbSeason{}, false
	}
	var s tmdbSeason
	if json.Unmarshal([]byte(raw), &s) != nil {
		return tmdbSeason{}, false
	}
	return s, true
}

func (a *App) tmdbSeasonFetch(tvID int64, season int) (tmdbSeason, error) {
	if tvID <= 0 || season <= 0 {
		return tmdbSeason{}, errTMDBNoMatch
	}
	if s, ok := a.tmdbSeasonCached(tvID, season); ok {
		return s, nil
	}
	key := fmt.Sprintf("season:tv:%d:%d:%s", tvID, season, a.tmdb.cfg.lang)
	if a.tmdbBackoff(key) {
		return tmdbSeason{}, errTMDBBackoff
	}
	e := a.tmdbDo(key, func() error {
		if _, ok := a.tmdbSeasonCached(tvID, season); ok {
			return nil
		}
		if a.tmdbBackoff(key) {
			return errTMDBBackoff
		}
		path := "/tv/" + strconv.FormatInt(tvID, 10) + "/season/" + strconv.Itoa(season)
		b, e := a.tmdbGet(path, nil)
		if e != nil {
			a.tmdbMarkFail(key)
			return e
		}
		var raw tmdbRawSeason
		if e := json.Unmarshal(b, &raw); e != nil {
			a.tmdbMarkFail(key)
			return e
		}
		jb, _ := json.Marshal(normalizeSeason(raw))
		a.tmdbCachePut(key, string(jb), a.tmdbCacheTTL())
		return nil
	})
	if e != nil {
		return tmdbSeason{}, e
	}
	s, ok := a.tmdbSeasonCached(tvID, season)
	if !ok {
		return tmdbSeason{}, errors.New("tmdb season unavailable")
	}
	return s, nil
}

func (a *App) tmdbSearchCached(key string) (int64, bool) {
	raw, _, ok := a.tmdbCacheGet(key)
	if !ok {
		return 0, false
	}
	var r struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal([]byte(raw), &r) != nil {
		return 0, false
	}
	return r.ID, true
}

func (a *App) tmdbSearchRequest(media, query string, year int) (int64, error) {
	params := url.Values{"query": {query}}
	if year > 0 {
		if media == "movie" {
			params.Set("year", strconv.Itoa(year))
		} else {
			params.Set("first_air_date_year", strconv.Itoa(year))
		}
	}
	b, e := a.tmdbGet("/search/"+media, params)
	if e != nil {
		return 0, e
	}
	var raw struct {
		Results []struct {
			ID           int64  `json:"id"`
			ReleaseDate  string `json:"release_date"`
			FirstAirDate string `json:"first_air_date"`
		} `json:"results"`
	}
	if e := json.Unmarshal(b, &raw); e != nil {
		return 0, e
	}
	for _, r := range raw.Results {
		if r.ID <= 0 {
			continue
		}
		if year > 0 {
			date := r.ReleaseDate
			if media == "tv" {
				date = r.FirstAirDate
			}
			if yearOf(date) != year {
				continue
			}
		}
		return r.ID, nil
	}
	return 0, nil
}

var (
	tmdbPathID         = regexp.MustCompile(`(?i)[{]tmdb(?:id)?-([0-9]+)[}]`)
	tmdbBracketPattern = regexp.MustCompile(`[\[\(（【][^\]\)）】]*[\]\)）】]`)
	tmdbYearInBracket  = regexp.MustCompile(`[\(（\[]((?:19|20)[0-9]{2})[\)）\]]`)
	tmdbYearTail       = regexp.MustCompile(`(?:^|[ ._\-])((?:19|20)[0-9]{2})(?:$|[ ._\-])`)
	tmdbQualityToken   = regexp.MustCompile(`^(?:480p|576p|720p|1080p|1080i|2160p|4k|uhd|hdr|hdr10|hdr10\+|dv|dolby|vision|atmos|dts|dtshd|dts-hd|truehd|aac|ac3|eac3|ddp|dd5|dd2|flac|web|web-dl|webdl|webrip|bluray|blu-ray|bdrip|brrip|remux|hdtv|x264|x265|h264|h265|hevc|avc|xvid|divx|10bit|8bit|repack|proper|internal|nf|multi|chs|cht|sub|subs|eng|chi)$`)
)

var tmdbSkipTokens = map[string]bool{"movie": true, "film": true, "index": true, "video": true, "main": true, "mv": true}

func tmdbCleanName(name string) string {
	s := tmdbPathID.ReplaceAllString(name, " ")
	s = tmdbBracketPattern.ReplaceAllString(s, " ")
	s = strings.NewReplacer("_", " ", ".", " ").Replace(s)
	tokens := strings.Fields(s)
	out := make([]string, 0, len(tokens))
	for _, t := range tokens {
		low := strings.ToLower(t)
		if tmdbQualityToken.MatchString(low) {
			continue
		}
		if tmdbYearTail.MatchString(" " + t + " ") && len(t) == 4 {
			if _, e := strconv.Atoi(t); e == nil {
				continue
			}
		}
		out = append(out, t)
	}
	return strings.TrimSpace(strings.Join(out, " "))
}

func tmdbYearFromName(name string) int {
	if m := tmdbYearInBracket.FindStringSubmatch(name); len(m) == 2 {
		y, _ := strconv.Atoi(m[1])
		return y
	}
	if m := tmdbYearTail.FindStringSubmatch(name); len(m) == 2 {
		y, _ := strconv.Atoi(m[1])
		return y
	}
	return 0
}

func (a *App) tmdbSearch(media, name string, year int) (int64, error) {
	q := tmdbCleanName(name)
	if q == "" {
		q = strings.TrimSpace(name)
	}
	if q == "" {
		return 0, errTMDBNoMatch
	}
	if year == 0 {
		year = tmdbYearFromName(name)
	}
	key := fmt.Sprintf("search:%s:%s:%d:%s", media, strings.ToLower(q), year, a.tmdb.cfg.lang)
	if id, ok := a.tmdbSearchCached(key); ok {
		if id > 0 {
			return id, nil
		}
		return 0, errTMDBNoMatch
	}
	if a.tmdbBackoff(key) {
		return 0, errTMDBBackoff
	}
	e := a.tmdbDo(key, func() error {
		if _, ok := a.tmdbSearchCached(key); ok {
			return nil
		}
		if a.tmdbBackoff(key) {
			return errTMDBBackoff
		}
		id, e := a.tmdbSearchRequest(media, q, year)
		if e != nil {
			a.tmdbMarkFail(key)
			return e
		}
		if id == 0 && year > 0 {
			if id, e = a.tmdbSearchRequest(media, q, 0); e != nil {
				a.tmdbMarkFail(key)
				return e
			}
		}
		ttl := 7 * 24 * time.Hour
		if id == 0 {
			ttl = 24 * time.Hour
		}
		jb, _ := json.Marshal(map[string]int64{"id": id})
		a.tmdbCachePut(key, string(jb), ttl)
		return nil
	})
	if e != nil {
		return 0, e
	}
	id, ok := a.tmdbSearchCached(key)
	if !ok || id <= 0 {
		return 0, errTMDBNoMatch
	}
	return id, nil
}

// ---- item resolution ----

func tmdbKindSupported(kind string) bool {
	switch kind {
	case "Movie", "Series", "Season", "Episode":
		return true
	}
	return false
}

func tmdbIDFromPath(p string) int64 {
	if m := tmdbPathID.FindStringSubmatch(p); len(m) == 2 {
		if id, e := strconv.ParseInt(m[1], 10, 64); e == nil && id > 0 {
			return id
		}
	}
	return 0
}

func (a *App) tmdbIDFromMetadata(x Item) int64 {
	n := a.metadata(x)
	if v := strings.TrimSpace(n.TMDB); v != "" {
		if id, e := strconv.ParseInt(v, 10, 64); e == nil && id > 0 {
			return id
		}
	}
	for _, u := range n.UniqueIDs {
		if strings.EqualFold(strings.TrimSpace(u.Type), "tmdb") {
			if id, e := strconv.ParseInt(strings.TrimSpace(u.Value), 10, 64); e == nil && id > 0 {
				return id
			}
		}
	}
	return 0
}

func (a *App) tmdbTarget(x Item) (string, Item, error) {
	switch x.Kind {
	case "Movie":
		return "movie", x, nil
	case "Series":
		return "tv", x, nil
	case "Season", "Episode":
		cur := x
		for i := 0; i < 6; i++ {
			if cur.Parent == "" || cur.Parent == cur.Lib || cur.Parent == cur.ID {
				break
			}
			p, e := a.item(cur.Parent)
			if e != nil {
				break
			}
			if p.Kind == "Series" {
				return "tv", p, nil
			}
			cur = p
		}
	}
	return "", Item{}, errors.New("no tmdb target")
}

func (a *App) tmdbSeasonOf(x Item) int {
	if x.Season > 0 {
		return x.Season
	}
	if x.Kind == "Episode" || x.Kind == "Season" {
		if p, e := a.item(x.Parent); e == nil && p.Kind == "Season" {
			return p.Season
		}
	}
	return 0
}

func tmdbSearchSource(x Item) string {
	name := strings.TrimSpace(x.Name)
	clean := tmdbCleanName(name)
	if clean == "" || tmdbSkipTokens[strings.ToLower(clean)] {
		dir := filepath.Base(filepath.Dir(x.Path))
		if dir != "" && dir != "." && dir != "/" && dir != x.Path && dir != "media" {
			if c2 := tmdbCleanName(dir); c2 != "" {
				return dir
			}
		}
	}
	return name
}

func (a *App) tmdbMarkItemFail(item, media string, tid int64, seconds int64) {
	a.logExec("mark tmdb item failure", "INSERT INTO tmdb_items(item,media,tmdb_id,failed_until) VALUES(?,?,?,?) ON CONFLICT(item) DO UPDATE SET failed_until=excluded.failed_until", item, media, tid, time.Now().Unix()+seconds)
}

func (a *App) tmdbResolve(x Item) (string, int64, error) {
	var media string
	var tid, failed int64
	if a.db.QueryRow("SELECT media,tmdb_id,failed_until FROM tmdb_items WHERE item=?", x.ID).Scan(&media, &tid, &failed) == nil {
		if failed > time.Now().Unix() {
			return "", 0, errTMDBBackoff
		}
		if tid > 0 {
			return media, tid, nil
		}
	}
	media, target, e := a.tmdbTarget(x)
	if e != nil {
		a.tmdbMarkItemFail(x.ID, "", 0, 3600)
		return "", 0, e
	}
	id := a.tmdbIDFromMetadata(target)
	if id == 0 {
		id = tmdbIDFromPath(x.Path)
	}
	if id == 0 && target.ID != x.ID {
		id = tmdbIDFromPath(target.Path)
	}
	if id == 0 {
		got, e := a.tmdbSearch(media, tmdbSearchSource(target), target.Year)
		if e != nil {
			if errors.Is(e, errTMDBNoMatch) {
				a.tmdbMarkItemFail(x.ID, "", 0, 6*3600)
			} else {
				a.tmdbMarkItemFail(x.ID, "", 0, 600)
			}
			return "", 0, e
		}
		id = got
	}
	if id <= 0 {
		a.tmdbMarkItemFail(x.ID, "", 0, 6*3600)
		return "", 0, errTMDBNoMatch
	}
	if _, e := a.db.Exec("INSERT INTO tmdb_items(item,media,tmdb_id,updated,failed_until) VALUES(?,?,?,0,0) ON CONFLICT(item) DO UPDATE SET media=excluded.media,tmdb_id=excluded.tmdb_id,updated=0,failed_until=0", x.ID, media, id); e != nil {
		return "", 0, e
	}
	return media, id, nil
}

// ---- merge & apply ----

func (a *App) tmdbImageURL(size, path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	return a.tmdbImageBase() + "/" + size + path
}

func (a *App) tmdbImageBase() string {
	if a.tmdb.cfg.imageBase != "" {
		return a.tmdb.cfg.imageBase
	}
	return "https://image.tmdb.org/t/p"
}

func (a *App) isTMDBImageURL(p string) bool {
	if strings.HasPrefix(p, "https://image.tmdb.org/") {
		return true
	}
	base := a.tmdbImageBase()
	return base != "" && strings.HasPrefix(p, base+"/")
}

func (a *App) mergeTMDBMeta(n *sidecar, m tmdbMeta, kind string) {
	if n.Plot == "" && m.Overview != "" {
		n.Plot = m.Overview
	}
	if n.Tagline == "" && m.Tagline != "" {
		n.Tagline = m.Tagline
	}
	if n.OriginalTitle == "" && m.OriginalTitle != "" {
		n.OriginalTitle = m.OriginalTitle
	}
	if len(n.Genres) == 0 && len(m.Genres) > 0 {
		n.Genres = append([]string{}, m.Genres...)
	}
	if len(n.Studios) == 0 && len(m.Studios) > 0 {
		n.Studios = append([]string{}, m.Studios...)
	}
	if n.Rating == 0 && m.Rating > 0 {
		n.Rating = m.Rating
	}
	if n.Runtime == 0 && m.Runtime > 0 {
		n.Runtime = float64(m.Runtime)
	}
	if n.Premiered == "" && m.Premiere != "" {
		n.Premiered = m.Premiere
	}
	if n.Year == 0 && m.Year > 0 {
		n.Year = m.Year
	}
	if n.TMDB == "" && kind != "Episode" && kind != "Season" && m.ID > 0 {
		n.TMDB = strconv.FormatInt(m.ID, 10)
	}
	if n.IMDB == "" && m.IMDB != "" {
		n.IMDB = m.IMDB
	}
	if len(n.Actors) == 0 && len(m.Cast) > 0 {
		for _, p := range m.Cast {
			if strings.TrimSpace(p.Name) == "" {
				continue
			}
			n.Actors = append(n.Actors, sidecarActor{Name: p.Name, Role: p.Role, Thumb: a.tmdbImageURL("w185", p.Profile)})
		}
	}
	if len(n.Directors) == 0 && len(m.Directors) > 0 {
		for _, p := range m.Directors {
			if strings.TrimSpace(p.Name) != "" {
				n.Directors = append(n.Directors, p.Name)
			}
		}
	}
}

func (a *App) tmdbMergeCached(x Item, n *sidecar) {
	if !a.tmdb.enabled || n == nil || !tmdbKindSupported(x.Kind) {
		return
	}
	var media string
	var tid int64
	if a.db.QueryRow("SELECT media,tmdb_id FROM tmdb_items WHERE item=?", x.ID).Scan(&media, &tid) != nil || tid == 0 {
		return
	}
	switch x.Kind {
	case "Movie", "Series":
		if meta, ok := a.tmdbMetaCached(media, tid); ok {
			a.mergeTMDBMeta(n, meta, x.Kind)
		}
	case "Season":
		if meta, ok := a.tmdbMetaCached(media, tid); ok {
			if si, ok := findTMDBSeason(meta, a.tmdbSeasonOf(x)); ok {
				if n.Premiered == "" && si.AirDate != "" {
					n.Premiered = si.AirDate
				}
				if n.Year == 0 {
					n.Year = yearOf(si.AirDate)
				}
			}
		}
	case "Episode":
		if se, ok := a.tmdbSeasonCached(tid, a.tmdbSeasonOf(x)); ok {
			if ep, ok := se.find(x.Episode); ok {
				if n.Plot == "" && ep.Overview != "" {
					n.Plot = ep.Overview
				}
				if n.Premiered == "" && ep.AirDate != "" {
					n.Premiered = ep.AirDate
				}
				if n.Year == 0 {
					n.Year = yearOf(ep.AirDate)
				}
				if n.Runtime == 0 && ep.Runtime > 0 {
					n.Runtime = float64(ep.Runtime)
				}
				if n.Rating == 0 && ep.Rating > 0 {
					n.Rating = ep.Rating
				}
			}
		}
		if n.Plot == "" {
			var ov string
			if a.db.QueryRow("SELECT overview FROM tmdb_items WHERE item=?", x.ID).Scan(&ov) == nil && ov != "" {
				n.Plot = ov
			}
		}
	}
}

func (a *App) tmdbAny() bool {
	var n int
	return a.db.QueryRow("SELECT 1 FROM tmdb_items LIMIT 1").Scan(&n) == nil
}

func (a *App) tmdbApplyIfNeeded(x Item) {
	if !a.tmdb.enabled || !tmdbKindSupported(x.Kind) {
		return
	}
	var need bool
	if a.db.QueryRow("SELECT applied<updated FROM tmdb_items WHERE item=?", x.ID).Scan(&need) == nil && need {
		a.tmdbApply(x)
	}
}

func (a *App) tmdbApply(x Item) {
	if !a.tmdb.enabled || !tmdbKindSupported(x.Kind) {
		return
	}
	var media string
	var tid, updated int64
	if a.db.QueryRow("SELECT media,tmdb_id,updated FROM tmdb_items WHERE item=?", x.ID).Scan(&media, &tid, &updated) != nil || tid == 0 {
		return
	}
	n := a.metadata(x)
	a.tmdbMergeCached(x, &n)
	tx, e := a.db.Begin()
	if e != nil {
		return
	}
	if e = a.saveItemSidecar(tx, x, n); e != nil {
		rollbackTx(tx)
		return
	}
	if e = tx.Commit(); e != nil {
		return
	}
	a.logExec("mark tmdb item applied", "UPDATE tmdb_items SET applied=? WHERE item=?", updated, x.ID)
}

// ---- lazy fetch orchestration ----

type tmdbItemUpdate struct {
	media, poster, backdrop, still, overview string
	id, updated, year                        int64
}

func (a *App) tmdbFetchItemLocked(x Item) error {
	if !a.tmdb.enabled || !tmdbKindSupported(x.Kind) {
		return nil
	}
	now := time.Now().Unix()
	ttl := int64(a.tmdb.cfg.cacheDays) * 86400
	var failed, updated, tid int64
	have := a.db.QueryRow("SELECT failed_until,updated,tmdb_id FROM tmdb_items WHERE item=?", x.ID).Scan(&failed, &updated, &tid) == nil
	if have {
		if failed > now {
			return errTMDBBackoff
		}
		if tid > 0 && updated+ttl > now {
			return nil
		}
	}
	media, id, e := a.tmdbResolve(x)
	if e != nil {
		return e
	}
	meta, e := a.tmdbMetaFetch(media, id)
	if e != nil {
		a.tmdbMarkItemFail(x.ID, media, id, 600)
		return e
	}
	row := tmdbItemUpdate{media: media, id: id, updated: now, year: int64(meta.Year)}
	switch x.Kind {
	case "Movie", "Series":
		row.poster = a.tmdbImageURL("w500", meta.Poster)
		row.backdrop = a.tmdbImageURL("w1280", meta.Backdrop)
		row.overview = meta.Overview
	case "Season":
		if si, ok := findTMDBSeason(meta, a.tmdbSeasonOf(x)); ok {
			row.poster = a.tmdbImageURL("w342", si.Poster)
			if y := yearOf(si.AirDate); y > 0 {
				row.year = int64(y)
			}
		}
		row.backdrop = a.tmdbImageURL("w1280", meta.Backdrop)
	case "Episode":
		if season := a.tmdbSeasonOf(x); season > 0 {
			if se, e := a.tmdbSeasonFetch(id, season); e == nil {
				if ep, ok := se.find(x.Episode); ok {
					row.still = a.tmdbImageURL("w300", ep.Still)
					row.overview = ep.Overview
					if y := yearOf(ep.AirDate); y > 0 {
						row.year = int64(y)
					}
				}
			}
		}
	}
	_, e = a.db.Exec(`INSERT INTO tmdb_items(item,media,tmdb_id,poster,backdrop,still,year,overview,updated,failed_until) VALUES(?,?,?,?,?,?,?,?,?,0)
 ON CONFLICT(item) DO UPDATE SET media=excluded.media,tmdb_id=excluded.tmdb_id,poster=excluded.poster,backdrop=excluded.backdrop,still=excluded.still,year=excluded.year,overview=excluded.overview,updated=excluded.updated,failed_until=0`,
		x.ID, row.media, row.id, row.poster, row.backdrop, row.still, row.year, row.overview, row.updated)
	if e != nil {
		return e
	}
	a.tmdbApply(x)
	return nil
}

func (a *App) tmdbItemStale(x Item) bool {
	if !a.tmdb.enabled || !tmdbKindSupported(x.Kind) {
		return false
	}
	now := time.Now().Unix()
	ttl := int64(a.tmdb.cfg.cacheDays) * 86400
	var failed, updated, tid int64
	if a.db.QueryRow("SELECT failed_until,updated,tmdb_id FROM tmdb_items WHERE item=?", x.ID).Scan(&failed, &updated, &tid) != nil {
		return true
	}
	if failed > now {
		return false
	}
	return !(tid > 0 && updated+ttl > now)
}

// tmdbEnsureItem synchronously waits (bounded) for an item's TMDB metadata when
// its detail page is opened. The fetch itself keeps running in the background
// if the request deadline is reached, so the next request hits the cache.
func (a *App) tmdbEnsureItem(ctx context.Context, x Item) {
	if !a.tmdbItemStale(x) {
		a.tmdbApplyIfNeeded(x)
		return
	}
	c := a.tmdbCallAsync("item:"+x.ID, func() error { return a.tmdbFetchItemLocked(x) })
	timer := time.NewTimer(a.tmdb.cfg.timeout)
	defer timer.Stop()
	select {
	case <-c.done:
	case <-timer.C:
	case <-ctx.Done():
	}
	a.tmdbApplyIfNeeded(x)
}

// tmdbEnsureList warms TMDB metadata for list entries missing local artwork
// (poster wall, episode lists). It waits at most listBudget for the page; the
// remaining fetches finish in the background and are cached for the next view.
func (a *App) tmdbEnsureList(ctx context.Context, items []Item) {
	if !a.tmdb.enabled || len(items) == 0 {
		return
	}
	now := time.Now().Unix()
	ttl := int64(a.tmdb.cfg.cacheDays) * 86400
	type rowInfo struct {
		failed, updated, tid int64
	}
	known := map[string]rowInfo{}
	args := make([]any, 0, len(items))
	for _, x := range items {
		args = append(args, x.ID)
	}
	if rows, e := a.db.Query("SELECT item,failed_until,updated,tmdb_id FROM tmdb_items WHERE item IN ("+placeholders(len(items))+")", args...); e == nil {
		for rows.Next() {
			var id string
			var r rowInfo
			if rows.Scan(&id, &r.failed, &r.updated, &r.tid) == nil {
				known[id] = r
			}
		}
		closeQuietly(rows)
	}
	need := make([]Item, 0, len(items))
	for _, x := range items {
		if !tmdbKindSupported(x.Kind) {
			continue
		}
		if x.Kind != "Episode" && x.Poster != "" {
			continue
		}
		if x.Kind == "Episode" && episodeThumb(x) != "" {
			continue
		}
		if r, ok := known[x.ID]; ok {
			if r.failed > now {
				continue
			}
			if r.tid > 0 && r.updated+ttl > now {
				continue
			}
		}
		need = append(need, x)
	}
	if len(need) == 0 {
		return
	}
	done := make(chan struct{}, len(need))
	for _, x := range need {
		go func(x Item) {
			if err := a.tmdbDo("item:"+x.ID, func() error { return a.tmdbFetchItemLocked(x) }); err != nil && !errors.Is(err, errTMDBBackoff) {
				logErr("fetch tmdb item", err)
			}
			done <- struct{}{}
		}(x)
	}
	timer := time.NewTimer(a.tmdb.cfg.listBudget)
	defer timer.Stop()
	for range need {
		select {
		case <-done:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// ---- images ----

type tmdbListImage struct {
	Poster, Backdrop, Still, Overview string
	Year                              int64
}

func (a *App) tmdbListImages(items []Item) map[string]tmdbListImage {
	if !a.tmdb.enabled || len(items) == 0 {
		return nil
	}
	args := make([]any, 0, len(items))
	for _, x := range items {
		args = append(args, x.ID)
	}
	rows, e := a.db.Query("SELECT item,poster,backdrop,still,overview,year FROM tmdb_items WHERE item IN ("+placeholders(len(items))+")", args...)
	if e != nil {
		return nil
	}
	defer closeQuietly(rows)
	out := make(map[string]tmdbListImage, len(items))
	for rows.Next() {
		var id string
		var v tmdbListImage
		if rows.Scan(&id, &v.Poster, &v.Backdrop, &v.Still, &v.Overview, &v.Year) == nil {
			out[id] = v
		}
	}
	return out
}

func (a *App) tmdbImagePath(i, kind string) string {
	if !a.tmdb.enabled {
		return ""
	}
	var poster, backdrop, still string
	if a.db.QueryRow("SELECT poster,backdrop,still FROM tmdb_items WHERE item=?", i).Scan(&poster, &backdrop, &still) != nil {
		return ""
	}
	switch kind {
	case "Primary":
		if still != "" {
			return still
		}
		return poster
	case "Thumb":
		return still
	case "Backdrop":
		return backdrop
	}
	return ""
}

func (a *App) serveTMDBImage(w http.ResponseWriter, r *http.Request, item, src string) {
	b, e := a.tmdbImageBytes(r.Context(), src)
	if e != nil {
		if strings.HasPrefix(item, "person-") {
			a.markActorImageFailure(item, src)
		}
		fail(w, 502, "图片暂不可用")
		return
	}
	w.Header().Set("Content-Type", http.DetectContentType(b))
	if serveThumbnail(w, r, bytes.NewReader(b)) {
		return
	}
	http.ServeContent(w, r, "tmdb-image", time.Time{}, bytes.NewReader(b))
}

func (a *App) tmdbImageDir() string {
	return filepath.Join(a.tmdb.cfg.cacheDir, "img")
}

func (a *App) tmdbImageBytes(ctx context.Context, src string) ([]byte, error) {
	dir := a.tmdbImageDir()
	fp := filepath.Join(dir, digest(src))
	if b, e := os.ReadFile(fp); e == nil && len(b) > 0 {
		return b, nil
	}
	select {
	case a.tmdb.sem <- struct{}{}:
		defer func() { <-a.tmdb.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if b, e := os.ReadFile(fp); e == nil && len(b) > 0 {
		return b, nil
	}
	req, e := http.NewRequestWithContext(ctx, "GET", src, nil)
	if e != nil {
		return nil, e
	}
	res, e := posterHTTP.Do(req)
	if e != nil {
		return nil, e
	}
	defer closeQuietly(res.Body)
	if res.StatusCode != http.StatusOK || !strings.HasPrefix(res.Header.Get("Content-Type"), "image/") {
		return nil, errors.New("tmdb image unavailable")
	}
	b, e := io.ReadAll(io.LimitReader(res.Body, 5<<20+1))
	if e != nil || len(b) > 5<<20 {
		return nil, errors.New("tmdb image too large")
	}
	if e := os.MkdirAll(dir, 0755); e == nil {
		if tmp, e := os.CreateTemp(dir, ".tmp-*"); e == nil {
			if _, e = tmp.Write(b); e == nil {
				if e = tmp.Close(); e == nil {
					if os.Rename(tmp.Name(), fp) == nil {
						a.tmdbNoteCacheWrite(int64(len(b)))
					} else {
						_ = os.Remove(tmp.Name())
					}
				} else {
					_ = os.Remove(tmp.Name())
				}
			} else {
				_ = tmp.Close()
				_ = os.Remove(tmp.Name())
			}
		}
	}
	return b, nil
}

func (a *App) tmdbNoteCacheWrite(n int64) {
	s := &a.tmdb
	s.cacheMu.Lock()
	s.cacheBytes += n
	need := s.cfg.cacheMax > 0 && s.cacheBytes > s.cfg.cacheMax && time.Since(s.lastPrune) > time.Minute
	s.cacheMu.Unlock()
	if need {
		go a.tmdbPruneImages()
	}
}

func (a *App) tmdbPruneImages() {
	dir := a.tmdbImageDir()
	entries, e := os.ReadDir(dir)
	if e != nil {
		return
	}
	type fileInfo struct {
		name string
		size int64
		mod  time.Time
	}
	files := make([]fileInfo, 0, len(entries))
	var total int64
	cutoff := time.Now().Add(-time.Duration(a.tmdb.cfg.imageDays) * 24 * time.Hour)
	for _, en := range entries {
		if en.IsDir() || strings.HasPrefix(en.Name(), ".") {
			continue
		}
		info, e := en.Info()
		if e != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			logErr("remove expired tmdb image", os.Remove(filepath.Join(dir, en.Name())))
			continue
		}
		files = append(files, fileInfo{en.Name(), info.Size(), info.ModTime()})
		total += info.Size()
	}
	if max := a.tmdb.cfg.cacheMax; max > 0 && total > max {
		sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
		target := max * 9 / 10
		for _, f := range files {
			if total <= target {
				break
			}
			if os.Remove(filepath.Join(dir, f.name)) == nil {
				total -= f.size
			}
		}
	}
	a.tmdb.cacheMu.Lock()
	a.tmdb.cacheBytes = total
	a.tmdb.lastPrune = time.Now()
	a.tmdb.cacheMu.Unlock()
}

// ---- cleanup / admin ----

func (a *App) tmdbCleanup() {
	if a.tmdb.cfg.cacheDir == "" {
		return
	}
	now := time.Now().Unix()
	a.logExec("prune tmdb cache", "DELETE FROM tmdb_cache WHERE expires<?", now)
	a.logExec("trim tmdb cache rows", "DELETE FROM tmdb_cache WHERE key IN (SELECT key FROM tmdb_cache ORDER BY updated DESC OFFSET 20000)")
	a.logExec("prune tmdb failures", "DELETE FROM tmdb_items WHERE tmdb_id=0 AND failed_until>0 AND failed_until<?", now-7*86400)
	a.tmdbPruneImages()
}

func (a *App) tmdbAdmin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		var rows, items int
		logErr("count tmdb cache", a.db.QueryRow("SELECT count(*) FROM tmdb_cache").Scan(&rows))
		logErr("count tmdb items", a.db.QueryRow("SELECT count(*) FROM tmdb_items WHERE tmdb_id>0").Scan(&items))
		var files, bytes int64
		if entries, e := os.ReadDir(a.tmdbImageDir()); e == nil {
			for _, en := range entries {
				if info, e := en.Info(); e == nil && !info.IsDir() {
					files++
					bytes += info.Size()
				}
			}
		}
		respond(w, M{
			"Enabled": a.tmdb.enabled, "Language": a.tmdb.cfg.lang, "ApiBase": a.tmdb.cfg.apiBase,
			"CacheDir": a.tmdb.cfg.cacheDir, "CacheRows": rows, "Items": items,
			"ImageFiles": files, "ImageBytes": bytes,
			"CacheDays": a.tmdb.cfg.cacheDays, "ImageDays": a.tmdb.cfg.imageDays,
			"MaxMB": a.tmdb.cfg.cacheMax >> 20, "Concurrency": a.tmdb.cfg.concurrency,
			"TimeoutMs": a.tmdb.cfg.timeout.Milliseconds(), "ListBudgetMs": a.tmdb.cfg.listBudget.Milliseconds(),
		})
	case http.MethodDelete:
		if strings.EqualFold(q(r, "Mode"), "all") {
			a.logExec("clear tmdb cache", "DELETE FROM tmdb_cache")
			a.logExec("clear tmdb items", "DELETE FROM tmdb_items")
			logErr("remove tmdb image cache", os.RemoveAll(a.tmdbImageDir()))
			a.tmdb.cacheMu.Lock()
			a.tmdb.cacheBytes = 0
			a.tmdb.cacheMu.Unlock()
		} else {
			a.tmdbCleanup()
		}
		respond(w, M{"ok": true})
	default:
		fail(w, 405, "method")
	}
}
