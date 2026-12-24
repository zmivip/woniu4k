package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestTranslatePlaybackSQL(t *testing.T) {
	okCases := []struct {
		name    string
		raw     string
		wantCol []string
		contain []string
	}{
		{
			name:    "select star",
			raw:     "SELECT * FROM PlaybackActivity LIMIT 1",
			wantCol: playbackActivityColumns,
			contain: []string{"SELECT * FROM PlaybackActivity LIMIT 1"},
		},
		{
			name:    "count",
			raw:     "SELECT COUNT(*) as c FROM PlaybackActivity WHERE DateCreated >= '2026-01-01 00:00:00'",
			wantCol: []string{"c"},
			contain: []string{"COUNT(*) as c", "FROM PlaybackActivity"},
		},
		{
			name:    "rowid",
			raw:     "SELECT rowid FROM PlaybackActivity ORDER BY rowid DESC LIMIT 10",
			wantCol: []string{"rowid"},
			contain: []string{"SELECT id FROM PlaybackActivity ORDER BY id DESC LIMIT 10"},
		},
		{
			name:    "group by item adds selected columns",
			raw:     "SELECT ItemName, ItemId, ItemType, COUNT(*) as C, COALESCE(SUM(PlayDuration),0) as Duration FROM PlaybackActivity WHERE 1=1 GROUP BY ItemName ORDER BY Duration DESC LIMIT 100",
			wantCol: []string{"ItemName", "ItemId", "ItemType", "C", "Duration"},
			contain: []string{"GROUP BY ItemName, ItemId, ItemType ORDER BY Duration DESC LIMIT 100"},
		},
		{
			name:    "like becomes ilike",
			raw:     "SELECT COALESCE(Client, DeviceName) as Client, COUNT(*) as cnt FROM PlaybackActivity WHERE ItemName LIKE '%电影%' GROUP BY COALESCE(Client, DeviceName)",
			wantCol: []string{"Client", "cnt"},
			contain: []string{"ItemName ILIKE '%电影%'"},
		},
		{
			name:    "month bucket",
			raw:     "SELECT substr(replace(DateCreated,'T',' '),1,7) as Month, COUNT(*) as c FROM PlaybackActivity GROUP BY Month ORDER BY Month DESC",
			wantCol: []string{"Month", "c"},
			contain: []string{"as Month", "GROUP BY Month ORDER BY Month DESC"},
		},
		{
			name:    "strftime week",
			raw:     "SELECT strftime('%Y-%W', substr(replace(DateCreated,'T',' '),1,19)) as Label, COUNT(*) as c FROM PlaybackActivity GROUP BY Label",
			wantCol: []string{"Label", "c"},
			contain: []string{"to_char(CAST(substr(replace(DateCreated,'T',' '),1,19) AS timestamp),'IYYY-IW') as Label"},
		},
		{
			name:    "date now and date column",
			raw:     "SELECT date(DateCreated) as day, COUNT(DISTINCT date(DateCreated)) as active_days FROM PlaybackActivity WHERE DateCreated >= date('now','localtime','-30 days') AND DateCreated < date('now','localtime','start of day') GROUP BY day",
			wantCol: []string{"day", "active_days"},
			contain: []string{"substr(replace(DateCreated,'T',' '),1,10) as day", "substr(replace(DateCreated,'T',' '),1,10)", "GROUP BY day"},
		},
		{
			name:    "in list and hour cast",
			raw:     "SELECT UserId, SUM(PlayDuration) as total FROM PlaybackActivity WHERE UserId IN ('u1','u2') AND CAST(substr(replace(DateCreated,'T',' '),12,2) AS INTEGER) BETWEEN 1 AND 5 GROUP BY UserId",
			wantCol: []string{"UserId", "total"},
			contain: []string{"UserId IN ('u1','u2')", "BETWEEN 1 AND 5", "GROUP BY UserId"},
		},
		{
			name:    "select alias with string literal",
			raw:     "SELECT COUNT(DISTINCT UserId) as 'c' FROM PlaybackActivity",
			wantCol: []string{"c"},
			contain: []string{"COUNT(DISTINCT UserId)"},
		},
		{
			name:    "not in and like",
			raw:     "SELECT COUNT(*) as c FROM PlaybackActivity WHERE UserId NOT IN ('u1') AND ItemName NOT LIKE '%x%'",
			wantCol: []string{"c"},
			contain: []string{"NOT IN ('u1')", "NOT ILIKE '%x%'"},
		},
	}
	for _, tc := range okCases {
		t.Run(tc.name, func(t *testing.T) {
			sqlText, cols, err := translatePlaybackSQL(tc.raw)
			if err != nil {
				t.Fatalf("translate failed: %v", err)
			}
			if len(cols) != len(tc.wantCol) {
				t.Fatalf("cols=%v want=%v", cols, tc.wantCol)
			}
			for i := range cols {
				if cols[i] != tc.wantCol[i] {
					t.Fatalf("col[%d]=%q want %q (all=%v)", i, cols[i], tc.wantCol[i], cols)
				}
			}
			for _, s := range tc.contain {
				if !strings.Contains(sqlText, s) {
					t.Fatalf("sql %q missing %q", sqlText, s)
				}
			}
		})
	}

	// date('now', ...) must be replaced with a concrete date literal.
	sqlText, _, err := translatePlaybackSQL("SELECT COUNT(*) as c FROM PlaybackActivity WHERE DateCreated >= date('now','localtime','-30 days')")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sqlText, "date(") || !strings.Contains(sqlText, "'20") {
		t.Fatalf("date(now) not translated: %s", sqlText)
	}

	badCases := []string{
		"",
		"DELETE FROM PlaybackActivity",
		"UPDATE PlaybackActivity SET UserName='x'",
		"SELECT * FROM PlaybackActivity; DROP TABLE users",
		"SELECT * FROM users",
		"SELECT * FROM PlaybackActivity WHERE UserId = ?",
		"SELECT * FROM PlaybackActivity -- comment",
		"SELECT * FROM PlaybackActivity /* comment */",
		"SELECT * FROM pg_catalog.pg_tables",
		"SELECT * FROM information_schema.tables",
		"SELECT * FROM PlaybackActivity UNION SELECT * FROM users",
		"SELECT * FROM PlaybackActivity WHERE DateCreated = date('now','localtime','bad modifier')",
		"SELECT * FROM PlaybackActivity WHERE strftime('%Q', DateCreated) = 'x'",
	}
	for _, raw := range badCases {
		if sqlText, _, err := translatePlaybackSQL(raw); err == nil {
			t.Fatalf("accepted %q -> %s", raw, sqlText)
		}
	}
}

func TestCompatSubmitCustomQueryEndpoint(t *testing.T) {
	a := testApp(t)
	if _, err := a.db.Exec(`INSERT INTO playbackactivity(userid,username,itemid,itemname,playduration,datecreated,client,clientname,devicename,remoteendpoint,itemtype)
		VALUES('u1','alice','i1','流浪地球',120,'2026-01-02 03:04:05','Emby Web','Emby Web','Chrome','1.2.3.4','Movie')`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.db.Exec(`INSERT INTO playbackactivity(userid,username,itemid,itemname,playduration,datecreated,client,clientname,devicename,remoteendpoint,itemtype)
		VALUES('u2','bob','i2','测试影片',60,'2026-02-03 04:05:06','Infuse','Infuse','Apple TV','5.6.7.8','Movie')`); err != nil {
		t.Fatal(err)
	}
	call := func(method, raw string, u User) *httptest.ResponseRecorder {
		var bodyBytes []byte
		if raw != "" {
			bodyBytes, _ = json.Marshal(M{"CustomQueryString": raw})
		}
		r := httptest.NewRequest(method, "/emby/user_usage_stats/submit_custom_query", bytes.NewReader(bodyBytes))
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		a.compatSubmitCustomQuery(w, r, u)
		return w
	}
	// Non-admin is rejected.
	if w := call(http.MethodPost, "SELECT COUNT(*) as c FROM PlaybackActivity", User{ID: "u1"}); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin status=%d", w.Code)
	}
	if w := call(http.MethodGet, "", User{Admin: true}); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET status=%d", w.Code)
	}
	// SELECT * returns the Emby column names in order.
	w := call(http.MethodPost, "SELECT * FROM PlaybackActivity ORDER BY Id ASC LIMIT 1", User{Admin: true})
	if w.Code != http.StatusOK {
		t.Fatalf("select * status=%d body=%s", w.Code, w.Body.String())
	}
	var out struct {
		Columns []string `json:"columns"`
		Results [][]any  `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("invalid json: %v body=%s", err, w.Body.String())
	}
	if len(out.Columns) != len(playbackActivityColumns) || out.Columns[0] != "Id" || out.Columns[5] != "PlayDuration" {
		t.Fatalf("columns=%v", out.Columns)
	}
	if len(out.Results) != 1 || out.Results[0][1] != "u1" || out.Results[0][4] != "流浪地球" || out.Results[0][5] != float64(120) || out.Results[0][6] != "2026-01-02 03:04:05" {
		t.Fatalf("results=%v", out.Results)
	}
	// Aggregates and GROUP BY work and preserve aliases.
	w = call(http.MethodPost, "SELECT ItemName, ItemId, ItemType, COUNT(*) as C, COALESCE(SUM(PlayDuration),0) as Duration FROM PlaybackActivity WHERE 1=1 GROUP BY ItemName ORDER BY Duration DESC LIMIT 100", User{Admin: true})
	if w.Code != http.StatusOK {
		t.Fatalf("group status=%d body=%s", w.Code, w.Body.String())
	}
	out.Results = nil
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 2 || out.Results[0][0] != "流浪地球" || out.Results[0][3] != float64(1) || out.Results[0][4] != float64(120) {
		t.Fatalf("group results=%v cols=%v", out.Results, out.Columns)
	}
	// rowid selects the surrogate id.
	w = call(http.MethodPost, "SELECT rowid FROM PlaybackActivity ORDER BY rowid DESC LIMIT 1", User{Admin: true})
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"rowid"`) {
		t.Fatalf("rowid status=%d body=%s", w.Code, w.Body.String())
	}
	// date functions execute on PostgreSQL.
	for _, raw := range []string{
		"SELECT substr(replace(DateCreated,'T',' '),1,7) as Month, COUNT(*) as c FROM PlaybackActivity GROUP BY Month ORDER BY Month DESC",
		"SELECT date(DateCreated) as day, COUNT(DISTINCT date(DateCreated)) as active_days FROM PlaybackActivity WHERE DateCreated >= date('now','localtime','-30 days') AND DateCreated < date('now','localtime','start of day') GROUP BY day",
		"SELECT strftime('%Y-%W', substr(replace(DateCreated,'T',' '),1,19)) as Label, COUNT(*) as c FROM PlaybackActivity GROUP BY Label",
		"SELECT COALESCE(Client, DeviceName) as Client, COUNT(*) as cnt FROM PlaybackActivity WHERE ItemName LIKE '%电影%' GROUP BY COALESCE(Client, DeviceName)",
	} {
		if w := call(http.MethodPost, raw, User{Admin: true}); w.Code != http.StatusOK {
			t.Fatalf("query %q status=%d body=%s", raw, w.Code, w.Body.String())
		}
	}
	// Write attempts and unbound parameters are rejected.
	for _, raw := range []string{"DELETE FROM PlaybackActivity", "SELECT * FROM PlaybackActivity WHERE UserId = ?"} {
		if w := call(http.MethodPost, raw, User{Admin: true}); w.Code != http.StatusBadRequest {
			t.Fatalf("bad query %q status=%d", raw, w.Code)
		}
	}
}

func TestCompatActivityLog(t *testing.T) {
	a := testApp(t)
	base := time.Now().Add(-time.Hour).UTC()
	a.activity.entries = []*activityEntry{
		{ID: "a1", Category: "playback", State: "requested", ItemID: "i1", Name: "流浪地球", UserID: "u1", Username: "alice", Device: "Chrome", IP: "1.2.3.4", Started: base, Updated: base.Add(2 * time.Minute)},
		{ID: "a2", Category: "playback", State: "complete", ItemID: "i1", Name: "流浪地球", UserID: "u1", Username: "alice", Started: base, Updated: base.Add(time.Minute)},
		{ID: "a3", Category: "warning", Name: "登录失败", Error: "密码错误", Username: "bob", IP: "5.6.7.8", Started: base, Updated: base.Add(3 * time.Minute)},
		{ID: "a4", Category: "scan", Name: "电影库", Current: "扫描中", Started: base, Updated: base.Add(4 * time.Minute)},
		{ID: "a5", Category: "error", Name: "播放请求错误", Error: "HTTP 502", Started: base, Updated: base.Add(5 * time.Minute)},
	}
	call := func(method, target string, u User) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, target, nil)
		w := httptest.NewRecorder()
		a.compatActivityLog(w, r, u)
		return w
	}
	if w := call(http.MethodGet, "/emby/System/ActivityLog/Entries", User{ID: "u1"}); w.Code != http.StatusForbidden {
		t.Fatalf("non-admin status=%d", w.Code)
	}
	if w := call(http.MethodPost, "/emby/System/ActivityLog/Entries", User{Admin: true}); w.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d", w.Code)
	}
	for _, target := range []string{
		"/emby/System/ActivityLog/Entries?Limit=abc",
		"/emby/System/ActivityLog/Entries?Limit=1001",
		"/emby/System/ActivityLog/Entries?StartIndex=-1",
		"/emby/System/ActivityLog/Entries?MinDate=not-a-date",
	} {
		if w := call(http.MethodGet, target, User{Admin: true}); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "InvalidQuery") {
			t.Fatalf("bad query %s status=%d body=%s", target, w.Code, w.Body.String())
		}
	}
	w := call(http.MethodGet, "/emby/System/ActivityLog/Entries?Limit=20", User{Admin: true})
	if w.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", w.Code, w.Body.String())
	}
	var out struct {
		Items            []map[string]any `json:"Items"`
		TotalRecordCount int              `json:"TotalRecordCount"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.TotalRecordCount != 5 || len(out.Items) != 5 {
		t.Fatalf("total=%d items=%d", out.TotalRecordCount, len(out.Items))
	}
	// Newest updated first.
	if out.Items[0]["Name"] != "播放请求错误" || out.Items[0]["Type"] != "Error" || out.Items[0]["Severity"] != "Error" {
		t.Fatalf("first item=%v", out.Items[0])
	}
	if out.Items[1]["Type"] != "LibraryScan" || out.Items[1]["Severity"] != "Info" {
		t.Fatalf("scan item=%v", out.Items[1])
	}
	warn := out.Items[2]
	if warn["Type"] != "AuthenticationFailure" || warn["Severity"] != "Warn" || warn["Overview"] == "" {
		t.Fatalf("warn item=%v", warn)
	}
	play := out.Items[3]
	if play["Type"] != "VideoPlayback" || play["ItemId"] != "i1" {
		t.Fatalf("active item=%v", play)
	}
	active := out.Items[4]
	if active["Type"] != "VideoPlaybackStopped" || active["ItemId"] != "i1" || active["UserId"] != "u1" {
		t.Fatalf("stopped item=%v", active)
	}
	if date, ok := active["Date"].(string); !ok || len(date) != len("2006-01-02T15:04:05.000000000Z") || !strings.HasSuffix(date, "Z") {
		t.Fatalf("date format=%v", active["Date"])
	}
	// Pagination.
	w = call(http.MethodGet, "/emby/System/ActivityLog/Entries?StartIndex=1&Limit=2", User{Admin: true})
	out.Items, out.TotalRecordCount = nil, 0
	json.Unmarshal(w.Body.Bytes(), &out)
	if out.TotalRecordCount != 5 || len(out.Items) != 2 || out.Items[0]["Name"] != "媒体库扫描" {
		t.Fatalf("page=%+v", out)
	}
	// HasUserId filters login/playback entries with a user id.
	w = call(http.MethodGet, "/emby/System/ActivityLog/Entries?HasUserId=true", User{Admin: true})
	out.Items, out.TotalRecordCount = nil, 0
	json.Unmarshal(w.Body.Bytes(), &out)
	if out.TotalRecordCount != 2 {
		t.Fatalf("hasuser total=%d", out.TotalRecordCount)
	}
	w = call(http.MethodGet, "/emby/System/ActivityLog/Entries?HasUserId=false", User{Admin: true})
	out.Items, out.TotalRecordCount = nil, 0
	json.Unmarshal(w.Body.Bytes(), &out)
	if out.TotalRecordCount != 3 {
		t.Fatalf("nouser total=%d", out.TotalRecordCount)
	}
	// MinDate excludes older entries.
	cut := base.Add(3*time.Minute + 30*time.Second).Format(time.RFC3339Nano)
	w = call(http.MethodGet, "/emby/System/ActivityLog/Entries?MinDate="+cut, User{Admin: true})
	out.Items, out.TotalRecordCount = nil, 0
	json.Unmarshal(w.Body.Bytes(), &out)
	if out.TotalRecordCount != 2 {
		t.Fatalf("mindate total=%d", out.TotalRecordCount)
	}
	// Hidden entries are excluded.
	a.activity.entries[0].Hidden = true
	w = call(http.MethodGet, "/emby/System/ActivityLog/Entries", User{Admin: true})
	out.Items, out.TotalRecordCount = nil, 0
	json.Unmarshal(w.Body.Bytes(), &out)
	if out.TotalRecordCount != 4 {
		t.Fatalf("hidden total=%d", out.TotalRecordCount)
	}
}
