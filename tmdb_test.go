package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func tmdbTestPNG(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	if e := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 6))); e != nil {
		t.Fatal(e)
	}
	return buf.Bytes()
}

// tmdbFakeServer mimics the subset of the TMDB v3 API used by the server.
func tmdbFakeServer(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	img := tmdbTestPNG(t)
	movie := map[string]any{
		"id": 535167, "title": "流浪地球", "original_title": "The Wandering Earth",
		"overview": "太阳即将毁灭，人类启动流浪地球计划。", "tagline": "希望是我们回家的方向",
		"genres":              []map[string]string{{"name": "科幻"}, {"name": "冒险"}},
		"production_companies": []map[string]string{{"name": "中国电影股份有限公司"}},
		"vote_average": 7.9, "runtime": 125, "release_date": "2019-02-05",
		"poster_path": "/p1.jpg", "backdrop_path": "/b1.jpg", "imdb_id": "tt7605074",
		"credits": map[string]any{
			"cast": []map[string]string{{"name": "吴京", "character": "刘培强", "profile_path": "/a1.jpg"}},
			"crew": []map[string]string{{"name": "郭帆", "job": "Director"}},
		},
	}
	tv := map[string]any{
		"id": 1399, "name": "权力的游戏", "original_name": "Game of Thrones",
		"overview": "维斯特洛大陆的权力斗争。", "tagline": "凛冬将至",
		"genres": []map[string]string{{"name": "剧情"}},
		"networks": []map[string]string{{"name": "HBO"}},
		"vote_average": 8.4, "episode_run_time": []int{60}, "first_air_date": "2011-04-17",
		"poster_path": "/tv1.jpg", "backdrop_path": "/tvb1.jpg",
		"created_by": []map[string]string{{"name": "大卫·贝尼奥夫"}},
		"credits": map[string]any{
			"cast": []map[string]string{{"name": "艾米莉亚·克拉克", "character": "丹妮莉丝", "profile_path": "/tva1.jpg"}},
			"crew": []map[string]string{},
		},
		"seasons": []map[string]any{{"season_number": 1, "name": "第 1 季", "poster_path": "/s1.jpg", "air_date": "2011-04-17"}},
	}
	season := map[string]any{
		"episodes": []map[string]any{{
			"episode_number": 1, "name": "凛冬将至", "overview": "史塔克家族迎来国王的到访。",
			"still_path": "/e1.jpg", "air_date": "2011-04-17", "runtime": 62, "vote_average": 8.1,
		}},
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		p := r.URL.Path
		switch {
		case strings.HasPrefix(p, "/img/"):
			w.Header().Set("Content-Type", "image/png")
			w.Write(img)
		case p == "/search/movie":
			if r.URL.Query().Get("query") == "流浪地球" {
				fmt.Fprint(w, `{"results":[{"id":535167,"release_date":"2019-02-05"}]}`)
			} else {
				fmt.Fprint(w, `{"results":[]}`)
			}
		case p == "/search/tv":
			if r.URL.Query().Get("query") == "权力的游戏" {
				fmt.Fprint(w, `{"results":[{"id":1399,"first_air_date":"2011-04-17"}]}`)
			} else {
				fmt.Fprint(w, `{"results":[]}`)
			}
		case p == "/movie/535167":
			json.NewEncoder(w).Encode(movie)
		case p == "/tv/1399":
			json.NewEncoder(w).Encode(tv)
		case p == "/tv/1399/season/1":
			json.NewEncoder(w).Encode(season)
		default:
			http.NotFound(w, r)
		}
	})
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv, &hits
}

func tmdbTestApp(t *testing.T, srv *httptest.Server) *App {
	t.Helper()
	t.Setenv("TMDB_API_KEY", "test-key")
	t.Setenv("TMDB_API_BASE", srv.URL)
	t.Setenv("TMDB_IMAGE_BASE", srv.URL+"/img")
	t.Setenv("TMDB_LANG", "zh-CN")
	t.Setenv("TMDB_TIMEOUT_MS", "3000")
	t.Setenv("TMDB_LIST_BUDGET_MS", "2000")
	return testApp(t)
}

func tmdbTestDir(t *testing.T) string {
	t.Helper()
	if e := os.MkdirAll("/media", 0755); e != nil {
		t.Fatal(e)
	}
	dir, e := os.MkdirTemp("/media", "tmdb-")
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestTMDBHelpers(t *testing.T) {
	cases := map[string]string{
		"流浪地球 (2019) 1080p WEB-DL":            "流浪地球",
		"权力的游戏.S01E01.1080p.BluRay.x265":     "权力的游戏 S01E01",
		"Movie {tmdb-550}":                     "Movie",
		"Dune_2021_2160p_HDR":                  "Dune",
		"流浪地球（2019）":                          "流浪地球",
		"The.Matrix.1999.REPACK.10bit":         "The Matrix",
	}
	for in, want := range cases {
		if got := tmdbCleanName(in); got != want {
			t.Errorf("tmdbCleanName(%q) = %q, want %q", in, got, want)
		}
	}
	if y := tmdbYearFromName("流浪地球 (2019)"); y != 2019 {
		t.Errorf("year bracket = %d", y)
	}
	if y := tmdbYearFromName("Dune 2021 1080p"); y != 2021 {
		t.Errorf("year tail = %d", y)
	}
	if y := tmdbYearFromName("No Year Here"); y != 0 {
		t.Errorf("year none = %d", y)
	}
	if id := tmdbIDFromPath("/media/电影/流浪地球 {tmdb-535167}/a.strm"); id != 535167 {
		t.Errorf("path id = %d", id)
	}
	if id := tmdbIDFromPath("/media/电影/流浪地球/a.strm"); id != 0 {
		t.Errorf("path id none = %d", id)
	}
	for _, k := range []string{"Movie", "Series", "Season", "Episode"} {
		if !tmdbKindSupported(k) {
			t.Errorf("kind %s should be supported", k)
		}
	}
	if tmdbKindSupported("Folder") {
		t.Error("Folder should not be supported")
	}
}

func TestTMDBNormalizeAndMerge(t *testing.T) {
	m := normalizeMovie(tmdbRawMovie{
		ID: 535167, Title: "流浪地球", OriginalTitle: "The Wandering Earth", Overview: " 简介 ",
		Genres:              []tmdbRawNamed{{Name: "科幻"}, {Name: "科幻"}},
		ProductionCompanies: []tmdbRawNamed{{Name: "中影"}},
		VoteAverage:         7.9, Runtime: 125, ReleaseDate: "2019-02-05",
		PosterPath: "/p1.jpg", BackdropPath: "/b1.jpg", IMDBID: "tt7605074",
	})
	raw := tmdbRawMovie{ID: 535167, Title: "流浪地球", ReleaseDate: "2019-02-05", PosterPath: "/p1.jpg"}
	raw.Credits.Cast = []tmdbRawPerson{{Name: "吴京", Character: "刘培强", ProfilePath: "/a1.jpg"}}
	raw.Credits.Crew = []tmdbRawPerson{{Name: "郭帆", Job: "Director"}, {Name: "某人", Job: "Producer"}}
	raw.Genres = []tmdbRawNamed{{Name: "科幻"}, {Name: "科幻"}}
	raw.ProductionCompanies = []tmdbRawNamed{{Name: "中影"}}
	raw.ExternalIDs.IMDBID = "tt7605074"
	m = normalizeMovie(raw)
	if m.Year != 2019 || m.IMDB != "tt7605074" || len(m.Genres) != 1 || len(m.Studios) != 1 {
		t.Fatalf("movie normalize: %+v", m)
	}
	if len(m.Cast) != 1 || m.Cast[0].Name != "吴京" || m.Cast[0].Role != "刘培强" {
		t.Fatalf("cast: %+v", m.Cast)
	}
	if len(m.Directors) != 1 || m.Directors[0].Name != "郭帆" {
		t.Fatalf("directors: %+v", m.Directors)
	}

	tvRaw := tmdbRawTV{ID: 1399, Name: "权力的游戏", FirstAirDate: "2011-04-17", EpisodeRunTime: []int{60}, PosterPath: "/tv1.jpg"}
	tvRaw.Networks = []tmdbRawNamed{{Name: "HBO"}}
	tvRaw.CreatedBy = append(tvRaw.CreatedBy, struct {
		Name        string `json:"name"`
		ProfilePath string `json:"profile_path"`
	}{Name: "大卫·贝尼奥夫"})
	tvRaw.Seasons = append(tvRaw.Seasons, struct {
		SeasonNumber int    `json:"season_number"`
		Name         string `json:"name"`
		PosterPath   string `json:"poster_path"`
		AirDate      string `json:"air_date"`
	}{SeasonNumber: 1, Name: "第 1 季", PosterPath: "/s1.jpg", AirDate: "2011-04-17"})
	tv := normalizeTV(tvRaw)
	if tv.Year != 2011 || tv.Runtime != 60 || len(tv.Studios) != 1 || len(tv.Directors) != 1 {
		t.Fatalf("tv normalize: %+v", tv)
	}
	if si, ok := findTMDBSeason(tv, 1); !ok || si.Poster != "/s1.jpg" {
		t.Fatalf("season info: %+v", si)
	}

	rawSeason := tmdbRawSeason{}
	rawSeason.Episodes = append(rawSeason.Episodes, struct {
		EpisodeNumber int     `json:"episode_number"`
		Name          string  `json:"name"`
		Overview      string  `json:"overview"`
		StillPath     string  `json:"still_path"`
		AirDate       string  `json:"air_date"`
		Runtime       int     `json:"runtime"`
		VoteAverage   float64 `json:"vote_average"`
	}{EpisodeNumber: 1, Name: "凛冬将至", Overview: " 剧情 ", StillPath: "/e1.jpg", AirDate: "2011-04-17", Runtime: 62, VoteAverage: 8.1})
	se := normalizeSeason(rawSeason)
	if ep, ok := se.find(1); !ok || ep.Still != "/e1.jpg" || ep.Overview != "剧情" || ep.Runtime != 62 {
		t.Fatalf("episode: %+v", ep)
	}

	a := &App{}
	n := sidecar{Plot: "本地剧情", Actors: []sidecarActor{{Name: "本地演员", Role: "主角", Thumb: "/local/a.jpg"}}}
	a.mergeTMDBMeta(&n, m, "Movie")
	if n.Plot != "本地剧情" || len(n.Actors) != 1 || n.Actors[0].Name != "本地演员" {
		t.Fatalf("local fields overwritten: %+v", n)
	}
	if n.Tagline != "" || n.IMDB != "tt7605074" || n.TMDB != "535167" || n.Year != 2019 || len(n.Genres) != 1 {
		t.Fatalf("missing fields not filled: %+v", n)
	}
	ep := sidecar{}
	a.mergeTMDBMeta(&ep, m, "Episode")
	if ep.TMDB != "" {
		t.Fatalf("episode should not carry tmdb id: %+v", ep)
	}
	if ep.Plot != m.Overview || len(ep.Actors) != 1 || !strings.HasSuffix(ep.Actors[0].Thumb, "/w185/a1.jpg") {
		t.Fatalf("episode merge: %+v", ep)
	}
}

func TestTMDBOnDemandMovie(t *testing.T) {
	srv, hits := tmdbFakeServer(t)
	a := tmdbTestApp(t, srv)
	dir := tmdbTestDir(t)
	if _, e := a.db.Exec("INSERT INTO libraries(id,name,path,kind) VALUES('l','Films',?,'movies')", dir); e != nil {
		t.Fatal(e)
	}
	if _, e := a.db.Exec("INSERT INTO items(id,lib,parent,name,kind,path,url,seen) VALUES('m','l','l','流浪地球 (2019)','Movie',?,'http://example.invalid/v.mkv','g')", filepath.Join(dir, "m.strm")); e != nil {
		t.Fatal(e)
	}
	x, e := a.item("m")
	if e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()
	a.tmdbEnsureItem(ctx, x)
	first := hits.Load()
	if first != 2 {
		t.Fatalf("expected search + meta (2 requests), got %d", first)
	}
	var tid int64
	var poster, overview string
	if e := a.db.QueryRow("SELECT tmdb_id,poster,overview FROM tmdb_items WHERE item='m'").Scan(&tid, &poster, &overview); e != nil {
		t.Fatal(e)
	}
	if tid != 535167 || !strings.HasSuffix(poster, "/w500/p1.jpg") || overview == "" {
		t.Fatalf("tmdb_items: %d %q %q", tid, poster, overview)
	}
	n := a.metadata(x)
	if n.Plot == "" || n.Plot != overview || len(n.Actors) != 1 || n.Actors[0].Name != "吴京" || !strings.HasSuffix(n.Actors[0].Thumb, "/w185/a1.jpg") {
		t.Fatalf("metadata: %+v", n)
	}
	if n.TMDB != "535167" || n.Year != 2019 || len(n.Genres) != 2 || len(n.Directors) != 1 {
		t.Fatalf("metadata fields: %+v", n)
	}
	var people int
	a.db.QueryRow("SELECT count(*) FROM item_people WHERE item='m'").Scan(&people)
	if people != 2 {
		t.Fatalf("people = %d", people)
	}
	// Second open must be served from cache without touching the network.
	a.tmdbEnsureItem(ctx, x)
	if hits.Load() != first {
		t.Fatalf("cache miss on second ensure: %d -> %d", first, hits.Load())
	}
	// Image is downloaded once and then served from the disk cache.
	b, e := a.tmdbImageBytes(ctx, poster)
	if e != nil || len(b) == 0 {
		t.Fatalf("image bytes: %v", e)
	}
	if hits.Load() != first+1 {
		t.Fatalf("image fetch hits = %d, want %d", hits.Load(), first+1)
	}
	if _, e := a.tmdbImageBytes(ctx, poster); e != nil {
		t.Fatal(e)
	}
	if hits.Load() != first+1 {
		t.Fatalf("image not cached on disk: %d", hits.Load())
	}
	if entries, e := os.ReadDir(a.tmdbImageDir()); e != nil || len(entries) != 1 {
		t.Fatalf("image dir: %v %d", e, len(entries))
	}
	w := httptest.NewRecorder()
	a.serveTMDBImage(w, httptest.NewRequest("GET", poster, nil), "m", poster)
	if w.Code != 200 || w.Header().Get("Content-Type") != "image/png" || w.Body.Len() == 0 {
		t.Fatalf("serve image: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	// Admin stats + full purge.
	w = httptest.NewRecorder()
	a.tmdbAdmin(w, httptest.NewRequest("GET", "/admin/tmdb", nil))
	st := decodeM(t, w)
	if st["Enabled"] != true || st["Items"] != float64(1) || st["ImageFiles"] != float64(1) {
		t.Fatalf("admin stats: %v", st)
	}
	w = httptest.NewRecorder()
	a.tmdbAdmin(w, httptest.NewRequest("DELETE", "/admin/tmdb?Mode=all", nil))
	if w.Code != 200 {
		t.Fatalf("purge status %d", w.Code)
	}
	var items int
	a.db.QueryRow("SELECT count(*) FROM tmdb_items").Scan(&items)
	if items != 0 {
		t.Fatalf("items after purge = %d", items)
	}
	if _, e := os.ReadDir(a.tmdbImageDir()); !os.IsNotExist(e) {
		t.Fatalf("image dir still exists: %v", e)
	}
}

func TestTMDBOnDemandEpisode(t *testing.T) {
	srv, hits := tmdbFakeServer(t)
	a := tmdbTestApp(t, srv)
	dir := tmdbTestDir(t)
	a.db.Exec("INSERT INTO libraries(id,name,path,kind) VALUES('l','TV',?,'tvshows')", dir)
	for _, x := range []struct {
		id, parent, name, kind string
		season, episode        int
	}{{"s", "l", "权力的游戏", "Series", 0, 0}, {"s1", "s", "Season 1", "Season", 1, 0}, {"e1", "s1", "凛冬将至", "Episode", 1, 1}} {
		if _, e := a.db.Exec("INSERT INTO items(id,lib,parent,name,kind,path,url,season,episode,seen) VALUES(?,'l',?,?,?,?,'http://example.invalid/v.mkv',?,?,'g')", x.id, x.parent, x.name, x.kind, filepath.Join(dir, x.id+".strm"), x.season, x.episode); e != nil {
			t.Fatal(e)
		}
	}
	ctx := context.Background()
	ep, _ := a.item("e1")
	a.tmdbEnsureItem(ctx, ep)
	if hits.Load() != 3 {
		t.Fatalf("expected search + tv + season (3 requests), got %d", hits.Load())
	}
	var tid int64
	var still, overview string
	if e := a.db.QueryRow("SELECT tmdb_id,still,overview FROM tmdb_items WHERE item='e1'").Scan(&tid, &still, &overview); e != nil {
		t.Fatal(e)
	}
	if tid != 1399 || !strings.HasSuffix(still, "/w300/e1.jpg") || overview == "" {
		t.Fatalf("episode tmdb_items: %d %q %q", tid, still, overview)
	}
	if a.tmdbImagePath("e1", "Thumb") != still || a.tmdbImagePath("e1", "Primary") != still {
		t.Fatalf("episode image path mismatch")
	}
	n := a.metadata(ep)
	if n.Plot != overview || n.Year != 2011 || n.Runtime != 62 || n.Rating != 8.1 {
		t.Fatalf("episode metadata: %+v", n)
	}
	imgs := a.tmdbListImages([]Item{ep})
	if imgs["e1"].Still != still {
		t.Fatalf("list images: %+v", imgs)
	}
	m := a.listDTO(ep, httptest.NewRequest("GET", "/Items", nil), User{API: true}, imgs["e1"])
	if m["ImageTags"].(M)["Thumb"] == nil || m["Overview"] != overview {
		t.Fatalf("episode dto: %v", m)
	}
	// Series and season resolve through the cached search/meta.
	series, _ := a.item("s")
	a.tmdbEnsureItem(ctx, series)
	var poster string
	a.db.QueryRow("SELECT poster FROM tmdb_items WHERE item='s'").Scan(&poster)
	if !strings.HasSuffix(poster, "/w500/tv1.jpg") {
		t.Fatalf("series poster: %q", poster)
	}
	season, _ := a.item("s1")
	a.tmdbEnsureItem(ctx, season)
	var sposter string
	a.db.QueryRow("SELECT poster FROM tmdb_items WHERE item='s1'").Scan(&sposter)
	if !strings.HasSuffix(sposter, "/w342/s1.jpg") {
		t.Fatalf("season poster: %q", sposter)
	}
	// Cached metadata: no additional network calls for the series/season.
	if hits.Load() != 3 {
		t.Fatalf("series/season should reuse cached meta: hits=%d", hits.Load())
	}
}

func TestTMDBListSkipAndLocalPriority(t *testing.T) {
	srv, hits := tmdbFakeServer(t)
	a := tmdbTestApp(t, srv)
	dir := tmdbTestDir(t)
	a.db.Exec("INSERT INTO libraries(id,name,path,kind) VALUES('l','Films',?,'movies')", dir)
	a.db.Exec("INSERT INTO items(id,lib,parent,name,kind,path,url,poster,seen) VALUES('p','l','l','本地电影','Movie',?,'http://example.invalid/v.mkv','/media/poster.png','g')", filepath.Join(dir, "p.strm"))
	a.db.Exec("INSERT INTO items(id,lib,parent,name,kind,path,url,seen) VALUES('q','l','l','流浪地球 {tmdb-535167}','Movie',?,'http://example.invalid/v.mkv','g')", filepath.Join(dir, "流浪地球 {tmdb-535167}", "q.strm"))
	// Simulate a local NFO-backed metadata row that must win over TMDB.
	local := sidecar{Plot: "本地剧情", Actors: []sidecarActor{{Name: "本地演员", Role: "主角"}}}
	jb, _ := json.Marshal(local)
	if _, e := a.db.Exec("INSERT INTO item_metadata VALUES('q',?)", string(jb)); e != nil {
		t.Fatal(e)
	}
	p, _ := a.item("p")
	q, _ := a.item("q")
	a.tmdbEnsureList(context.Background(), []Item{p, q})
	if hits.Load() != 1 {
		t.Fatalf("expected single meta fetch (local poster skipped), got %d", hits.Load())
	}
	var pRows int
	a.db.QueryRow("SELECT count(*) FROM tmdb_items WHERE item='p'").Scan(&pRows)
	if pRows != 0 {
		t.Fatalf("item with local poster should not be fetched: %d", pRows)
	}
	n := a.metadata(q)
	if n.Plot != "本地剧情" || len(n.Actors) != 1 || n.Actors[0].Name != "本地演员" {
		t.Fatalf("local metadata overwritten: %+v", n)
	}
	if len(n.Genres) != 2 || len(n.Directors) != 1 || n.Year != 2019 {
		t.Fatalf("tmdb fields not merged: %+v", n)
	}
	imgs := a.tmdbListImages([]Item{p, q})
	m := a.listDTO(q, httptest.NewRequest("GET", "/Items", nil), User{API: true}, imgs["q"])
	if m["ImageTags"].(M)["Primary"] == nil || m["Overview"] == nil || m["ProductionYear"] != 2019 {
		t.Fatalf("list fallback missing: %v", m)
	}
}

func TestTMDBNoMatchBackoff(t *testing.T) {
	srv, hits := tmdbFakeServer(t)
	a := tmdbTestApp(t, srv)
	dir := tmdbTestDir(t)
	a.db.Exec("INSERT INTO libraries(id,name,path,kind) VALUES('l','Films',?,'movies')", dir)
	a.db.Exec("INSERT INTO items(id,lib,parent,name,kind,path,url,seen) VALUES('u','l','l','不存在的电影 XYZ','Movie',?,'http://example.invalid/v.mkv','g')", filepath.Join(dir, "u.strm"))
	x, _ := a.item("u")
	ctx := context.Background()
	a.tmdbEnsureItem(ctx, x)
	if hits.Load() != 1 {
		t.Fatalf("expected one search, got %d", hits.Load())
	}
	var tid, failed int64
	if e := a.db.QueryRow("SELECT tmdb_id,failed_until FROM tmdb_items WHERE item='u'").Scan(&tid, &failed); e != nil {
		t.Fatal(e)
	}
	if tid != 0 || failed <= time.Now().Unix() {
		t.Fatalf("backoff not recorded: tid=%d failed=%d", tid, failed)
	}
	a.tmdbEnsureItem(ctx, x)
	a.tmdbEnsureList(ctx, []Item{x})
	if hits.Load() != 1 {
		t.Fatalf("backoff ignored: hits=%d", hits.Load())
	}
	// Cleanup removes stale failure rows only after the retention window.
	a.tmdbCleanup()
	var rows int
	a.db.QueryRow("SELECT count(*) FROM tmdb_items WHERE item='u'").Scan(&rows)
	if rows != 1 {
		t.Fatalf("fresh failure row removed: %d", rows)
	}
}

func TestTMDBImagePrune(t *testing.T) {
	srv, hits := tmdbFakeServer(t)
	a := tmdbTestApp(t, srv)
	dir := a.tmdbImageDir()
	if e := os.MkdirAll(dir, 0755); e != nil {
		t.Fatal(e)
	}
	// One expired file and two fresh files exceeding the byte cap.
	old := filepath.Join(dir, "old")
	os.WriteFile(old, make([]byte, 64), 0600)
	past := time.Now().Add(-time.Duration(a.tmdb.cfg.imageDays+1) * 24 * time.Hour)
	os.Chtimes(old, past, past)
	f1 := filepath.Join(dir, "f1")
	f2 := filepath.Join(dir, "f2")
	os.WriteFile(f1, make([]byte, 400), 0600)
	os.WriteFile(f2, make([]byte, 400), 0600)
	t1 := time.Now().Add(-2 * time.Hour)
	t2 := time.Now().Add(-time.Hour)
	os.Chtimes(f1, t1, t1)
	os.Chtimes(f2, t2, t2)
	a.tmdb.cfg.cacheMax = 500
	a.tmdbPruneImages()
	entries, e := os.ReadDir(dir)
	if e != nil {
		t.Fatal(e)
	}
	var names []string
	for _, en := range entries {
		names = append(names, en.Name())
	}
	if len(names) != 1 || names[0] != "f2" {
		t.Fatalf("prune kept %v", names)
	}
	if hits.Load() != 0 {
		t.Fatalf("prune touched network: %d", hits.Load())
	}
}
