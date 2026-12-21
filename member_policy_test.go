package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func memberToken(t *testing.T, a *App, u User) string {
	t.Helper()
	tok := "member-policy-" + u.Name + "-" + id()
	if _, err := a.db.Exec("INSERT INTO tokens VALUES(?,?,?,?)", digest(tok), u.ID, "member-policy-device", time.Now().Unix()+600); err != nil {
		t.Fatalf("token %s: %v", u.Name, err)
	}
	return tok
}

func memberReq(a *App, tok, method, target string, body any) *httptest.ResponseRecorder {
	var r *http.Request
	if body != nil {
		raw, _ := json.Marshal(body)
		r = httptest.NewRequest(method, target, bytes.NewReader(raw))
		r.Header.Set("Content-Type", "application/json")
	} else {
		r = httptest.NewRequest(method, target, nil)
	}
	r.Header.Set("X-Emby-Token", tok)
	w := httptest.NewRecorder()
	a.serve(w, r)
	return w
}

func bindMember115(t *testing.T, a *App, u User) {
	t.Helper()
	w := callMember(t, func(w http.ResponseWriter, r *http.Request) { a.memberRoute(w, r, u, "/member/bind/115/cookie") },
		http.MethodPost, "/member/bind/115/cookie", M{"Cookie": "UID=1; CID=2; SEID=3"})
	if w.Code != http.StatusOK {
		t.Fatalf("bind 115 %s: %d %s", u.Name, w.Code, w.Body.String())
	}
}

func bindMemberGY(t *testing.T, a *App, u User, access, refresh string) {
	t.Helper()
	record := M{
		"state":  M{"token_endpoint": gyTokenEndpoint, "headers": M{"x-device-name": "PC-Policy"}},
		"tokens": M{"access_token": access, "refresh_token": refresh},
	}
	w := callMember(t, func(w http.ResponseWriter, r *http.Request) {
		a.memberRoute(w, r, u, "/member/bind/guangya/credential")
	},
		http.MethodPost, "/member/bind/guangya/credential", M{"Record": record})
	if w.Code != http.StatusOK {
		t.Fatalf("bind gy %s: %d %s", u.Name, w.Code, w.Body.String())
	}
}

func listIDs(m M) []string {
	raw, _ := m["Items"].([]any)
	out := make([]string, 0, len(raw))
	for _, x := range raw {
		switch v := x.(type) {
		case map[string]any:
			if s, ok := v["Id"].(string); ok {
				out = append(out, s)
			}
		case string:
			out = append(out, v)
		}
	}
	return out
}

func TestMemberLibraryVisibilityPolicy(t *testing.T) {
	a := testApp(t)
	a.member = testMemberCenter(t)
	stubMemberValidators(t, func(string) error { return nil }, func(map[string]string, string) error { return nil })
	for _, x := range []struct{ id, name string }{
		{"lib115", "115-主库"}, {"libgy", "光鸭-主库"}, {"libother", "其他-影片"}, {"lib1150", "1150-近名"},
	} {
		if _, err := a.db.Exec("INSERT INTO libraries(id,name,path,kind) VALUES(?,?,?,?)", x.id, x.name, "/media/"+x.id, "movies"); err != nil {
			t.Fatal(err)
		}
	}
	for _, x := range []struct{ id, lib, name string }{
		{"i115", "lib115", "115电影"}, {"igy", "libgy", "光鸭电影"}, {"iother", "libother", "其他电影"}, {"inear", "lib1150", "近名电影"},
	} {
		if _, err := a.db.Exec("INSERT INTO items(id,lib,parent,name,kind,path,url,seen) VALUES(?,?,?,?,?,?,?,?)", x.id, x.lib, x.lib, x.name, "Movie", "/media/"+x.lib+"/"+x.id+".strm", "http://example.invalid/"+x.id+".mkv", "g"); err != nil {
			t.Fatal(err)
		}
		if _, err := a.db.Exec("INSERT INTO item_genres(item,genre) VALUES(?,?)", x.id, "类型-"+x.lib); err != nil {
			t.Fatal(err)
		}
		if _, err := a.db.Exec("INSERT INTO item_people(item,person,name,role,type,thumb) VALUES(?,?,?,?,?,?)", x.id, "person-"+x.lib, "演员-"+x.lib, "", "Actor", "/media/thumb-"+x.lib+".jpg"); err != nil {
			t.Fatal(err)
		}
	}
	alice := registerMember(t, a, "alice")
	alice = memberUser(t, a, "alice")
	tok := memberToken(t, a, alice)

	// Unbound ordinary members see nothing.
	if set, restricted := a.memberAllowedLibrarySet(alice); !restricted || len(set) != 0 {
		t.Fatalf("unbound member allowed=%v restricted=%v", set, restricted)
	}
	if a.memberSeeLibrary(alice, "lib115") {
		t.Fatal("unbound member can see library")
	}

	// Bind 115 only: only "115-" prefixed libraries are visible.
	bindMember115(t, a, alice)
	wantSet := map[string]bool{"lib115": true}
	if set, restricted := a.memberAllowedLibrarySet(alice); !restricted || !reflect.DeepEqual(set, wantSet) {
		t.Fatalf("115-bound allowed=%v restricted=%v", set, restricted)
	}
	for _, id := range []string{"lib1150", "libgy", "libother"} {
		if a.memberSeeLibrary(alice, id) {
			t.Fatalf("115-bound member sees %s", id)
		}
	}
	if got := listIDs(decodeM(t, memberReq(a, tok, "GET", "/Users/"+alice.ID+"/Views", nil))); !reflect.DeepEqual(got, []string{"lib115"}) {
		t.Fatalf("views=%v", got)
	}
	if got := listIDs(decodeM(t, memberReq(a, tok, "GET", "/Library/MediaFolders", nil))); !reflect.DeepEqual(got, []string{"lib115"}) {
		t.Fatalf("mediafolders=%v", got)
	}
	if got := listIDs(decodeM(t, memberReq(a, tok, "GET", "/Items?ParentId=lib115", nil))); !reflect.DeepEqual(got, []string{"i115"}) {
		t.Fatalf("lib115 items=%v", got)
	}
	if got := listIDs(decodeM(t, memberReq(a, tok, "GET", "/Items?ParentId=libgy", nil))); len(got) != 0 {
		t.Fatalf("hidden library items leaked: %v", got)
	}
	if got := listIDs(decodeM(t, memberReq(a, tok, "GET", "/Items?Recursive=true&IncludeItemTypes=Movie", nil))); !reflect.DeepEqual(got, []string{"i115"}) {
		t.Fatalf("recursive items=%v", got)
	}
	if m := decodeM(t, memberReq(a, tok, "GET", "/Items/i115", nil)); m["Name"] != "115电影" {
		t.Fatalf("visible detail=%v", m)
	}
	for _, target := range []string{"/Items/igy", "/Items/igy/Similar", "/Items/igy/PlaybackInfo", "/Items/igy/Images/Primary", "/Videos/igy/stream", "/Users/" + alice.ID + "/Items/igy"} {
		if w := memberReq(a, tok, "GET", target, nil); w.Code != http.StatusNotFound {
			t.Fatalf("%s status=%d body=%s", target, w.Code, w.Body.String())
		}
	}
	if w := memberReq(a, tok, "GET", "/Items/libgy/Images/Primary", nil); w.Code != http.StatusNotFound {
		t.Fatalf("hidden library image status=%d", w.Code)
	}
	if w := memberReq(a, tok, "POST", "/Sessions/Playing/Progress", M{"ItemId": "igy"}); w.Code != http.StatusForbidden {
		t.Fatalf("hidden progress status=%d body=%s", w.Code, w.Body.String())
	}
	if m := decodeM(t, memberReq(a, tok, "GET", "/Items/Counts", nil)); m["MovieCount"] != float64(1) {
		t.Fatalf("counts=%v", m)
	}
	if m := decodeM(t, memberReq(a, tok, "GET", "/Genres", nil)); m["TotalRecordCount"] != float64(1) || m["Items"].([]any)[0].(map[string]any)["Name"] != "类型-lib115" {
		t.Fatalf("genres=%v", m)
	}
	if m := decodeM(t, memberReq(a, tok, "GET", "/Persons", nil)); !reflect.DeepEqual(listIDs(m), []string{"person-lib115"}) {
		t.Fatalf("persons=%v", m)
	}
	if m := decodeM(t, memberReq(a, tok, "GET", "/Users/"+alice.ID+"/Items/Root", nil)); m["ChildCount"] != float64(1) {
		t.Fatalf("root=%v", m)
	}
	me := decodeM(t, memberReq(a, tok, "GET", "/Users/me", nil))
	policy := me["Policy"].(map[string]any)
	if policy["EnableAllFolders"] != false || !reflect.DeepEqual(policy["EnabledFolders"], []any{"lib115"}) {
		t.Fatalf("policy=%v", policy)
	}
	if cfg := me["Configuration"].(map[string]any); !reflect.DeepEqual(cfg["OrderedViews"], []any{"lib115"}) {
		t.Fatalf("orderedViews=%v", cfg["OrderedViews"])
	}

	// Bind Guangya too: both prefixed families become visible.
	bindMemberGY(t, a, alice, "tok-1", "ref-1")
	wantSet = map[string]bool{"lib115": true, "libgy": true}
	if set, _ := a.memberAllowedLibrarySet(alice); !reflect.DeepEqual(set, wantSet) {
		t.Fatalf("both-bound allowed=%v", set)
	}
	got := listIDs(decodeM(t, memberReq(a, tok, "GET", "/Users/"+alice.ID+"/Views", nil)))
	if len(got) != 2 || !(got[0] == "lib115" && got[1] == "libgy" || got[0] == "libgy" && got[1] == "lib115") {
		t.Fatalf("both views=%v", got)
	}
	if got := listIDs(decodeM(t, memberReq(a, tok, "GET", "/Items/i115/Similar", nil))); !reflect.DeepEqual(got, []string{"igy"}) {
		t.Fatalf("similar=%v", got)
	}
	if got := listIDs(decodeM(t, memberReq(a, tok, "GET", "/Items/igy/Similar", nil))); !reflect.DeepEqual(got, []string{"i115"}) {
		t.Fatalf("similar reverse=%v", got)
	}
	if m := decodeM(t, memberReq(a, tok, "GET", "/Items/Counts", nil)); m["MovieCount"] != float64(2) {
		t.Fatalf("counts both=%v", m)
	}

	// Expired members see nothing.
	expired := time.Now().Add(-time.Hour).Unix()
	if err := a.updateMemberProfile(alice.ID, &expired, nil, nil); err != nil {
		t.Fatal(err)
	}
	if set, restricted := a.memberAllowedLibrarySet(alice); !restricted || len(set) != 0 {
		t.Fatalf("expired allowed=%v", set)
	}
	if w := memberReq(a, tok, "GET", "/Users/"+alice.ID+"/Views", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("expired token still authorized: %d %s", w.Code, w.Body.String())
	}
	if policy := a.userDTO(alice)["Policy"].(M); policy["EnableAllFolders"] != false || len(policy["EnabledFolders"].([]string)) != 0 || policy["EnableMediaPlayback"] != false {
		t.Fatalf("expired policy=%v", policy)
	}
	// Disabled members see nothing either.
	zero := int64(0)
	disabled := true
	if err := a.updateMemberProfile(alice.ID, &zero, &disabled, nil); err != nil {
		t.Fatal(err)
	}
	if set, restricted := a.memberAllowedLibrarySet(alice); !restricted || len(set) != 0 {
		t.Fatalf("disabled allowed=%v", set)
	}
	// Restored members see their bound providers again.
	enabled := false
	if err := a.updateMemberProfile(alice.ID, &zero, &enabled, nil); err != nil {
		t.Fatal(err)
	}
	if set, _ := a.memberAllowedLibrarySet(alice); !reflect.DeepEqual(set, wantSet) {
		t.Fatalf("restored allowed=%v", set)
	}
	// Unbinding 115 leaves only Guangya libraries.
	w := callMember(t, func(w http.ResponseWriter, r *http.Request) { a.memberRoute(w, r, alice, "/member/unbind") },
		http.MethodPost, "/member/unbind", M{"Provider": "115"})
	if w.Code != http.StatusOK {
		t.Fatalf("unbind 115: %d %s", w.Code, w.Body.String())
	}
	if set, _ := a.memberAllowedLibrarySet(alice); !reflect.DeepEqual(set, map[string]bool{"libgy": true}) {
		t.Fatalf("after unbind allowed=%v", set)
	}

	// Without a configured membership center legacy users stay unrestricted.
	if _, restricted := (&App{}).memberAllowedLibrarySet(User{Name: "legacy"}); restricted {
		t.Fatal("nil member center must not restrict libraries")
	}
	// Admins, first admins and API keys are unrestricted.
	for _, u := range []User{{Admin: true}, {First: true}, {API: true}} {
		if _, restricted := a.memberAllowedLibrarySet(u); restricted || !a.memberSeeLibrary(u, "libother") {
			t.Fatalf("privileged user restricted: %+v", u)
		}
	}
	var admin User
	if err := a.db.QueryRow("SELECT id,name,hash,admin,first_admin,max_devices FROM users WHERE admin=1 LIMIT 1").Scan(&admin.ID, &admin.Name, &admin.Hash, &admin.Admin, &admin.First, &admin.Max); err != nil {
		t.Fatal(err)
	}
	at := memberToken(t, a, admin)
	if got := listIDs(decodeM(t, memberReq(a, at, "GET", "/Users/"+alice.ID+"/Views", nil))); len(got) != 4 {
		t.Fatalf("admin views=%v", got)
	}
	ame := decodeM(t, memberReq(a, at, "GET", "/Users/me", nil))
	if p := ame["Policy"].(map[string]any); p["EnableAllFolders"] != true || len(p["EnabledFolders"].([]any)) != 0 {
		t.Fatalf("admin policy=%v", p)
	}
	if cfg := ame["Configuration"].(map[string]any); len(cfg["OrderedViews"].([]any)) != 4 {
		t.Fatalf("admin orderedViews=%v", cfg["OrderedViews"])
	}
}

func waitMemberStatus(t *testing.T, m *memberCenter, member, provider, want string) M {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	var last M
	for time.Now().Before(deadline) {
		if c := m.statusCached(member, provider); c != nil {
			last = c
			if toString(c["status"]) == want {
				return c
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("status %s/%s did not reach %s; last=%v", member, provider, want, last)
	return nil
}

func TestMemberProviderStatus115(t *testing.T) {
	var mu sync.Mutex
	mode := "vip"
	seenCookie, seenUA := false, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/base_info" {
			w.WriteHeader(404)
			return
		}
		mu.Lock()
		m := mode
		mu.Unlock()
		if r.Header.Get("Cookie") == "UID=1; CID=2; SEID=3" {
			mu.Lock()
			seenCookie = true
			mu.Unlock()
		}
		if r.Header.Get("User-Agent") == ua115 {
			mu.Lock()
			seenUA = true
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		switch m {
		case "vip":
			w.Write([]byte(`{"state":1,"data":{"vip_info":{"level_name":"超级会员","expire_date":"2026-12-31"}}}`))
		case "nonvip":
			w.Write([]byte(`{"state":1,"data":{"vip_info":{"level_name":"非会员"}}}`))
		case "errno":
			w.Write([]byte(`{"state":0,"errno":40101032}`))
		case "http401":
			w.WriteHeader(http.StatusUnauthorized)
		case "unknown":
			w.Write([]byte(`{"state":0,"errno":999}`))
		default:
			w.Write([]byte(`not-json`))
		}
	}))
	defer srv.Close()
	oldURL := member115BaseInfoURL
	member115BaseInfoURL = srv.URL + "/base_info"
	t.Cleanup(func() { member115BaseInfoURL = oldURL })

	a := testApp(t)
	a.member = testMemberCenter(t)
	stubMemberValidators(t, func(string) error { return nil }, func(map[string]string, string) error { return nil })
	alice := registerMember(t, a, "alice")
	bindMember115(t, a, alice)

	setMode := func(s string) { mu.Lock(); mode = s; mu.Unlock() }

	setMode("vip")
	v := a.member.query115Membership("alice")
	if v["status"] != "vip" || v["level"] != "超级会员" || v["expire"] != "2026-12-31" {
		t.Fatalf("vip status=%v", v)
	}
	if !seenCookie || !seenUA {
		t.Fatalf("cookie/UA not sent: %v %v", seenCookie, seenUA)
	}
	setMode("nonvip")
	if v := a.member.query115Membership("alice"); v["status"] != "non_vip" {
		t.Fatalf("nonvip=%v", v)
	}
	setMode("errno")
	if v := a.member.query115Membership("alice"); v["status"] != "expired" {
		t.Fatalf("errno expired=%v", v)
	}
	setMode("http401")
	if v := a.member.query115Membership("alice"); v["status"] != "expired" {
		t.Fatalf("http401 expired=%v", v)
	}
	setMode("unknown")
	if v := a.member.query115Membership("alice"); v["status"] != "unknown" {
		t.Fatalf("unknown=%v", v)
	}
	if v := a.member.query115Membership("nobody"); v["status"] != "unknown" {
		t.Fatalf("unbound query=%v", v)
	}

	// Async status lookup: first call reports checking, then caches for 6h.
	setMode("vip")
	first := a.memberProviderStatuses("alice", false)
	if first["115"].(M)["status"] != "checking" {
		t.Fatalf("first status=%v", first)
	}
	waitMemberStatus(t, a.member, "alice", "115", "vip")
	if got := a.memberProviderStatuses("alice", false); got["115"].(M)["status"] != "vip" || got["115"].(M)["level"] != "超级会员" {
		t.Fatalf("cached status=%v", got)
	}
	// Cached result survives upstream changes until TTL/refresh.
	setMode("nonvip")
	if got := a.memberProviderStatuses("alice", false); got["115"].(M)["status"] != "vip" {
		t.Fatalf("cache not honored: %v", got)
	}
	if got := a.memberProviderStatuses("alice", true); got["115"].(M)["status"] != "checking" {
		t.Fatalf("refresh status=%v", got)
	}
	waitMemberStatus(t, a.member, "alice", "115", "non_vip")

	// Unbound providers remain marked unbound.
	bob := registerMember(t, a, "bob")
	out := a.memberProviderStatuses(bob.Name, false)
	if out["115"].(M)["status"] != "unbound" || out["guangya"].(M)["status"] != "unbound" {
		t.Fatalf("unbound statuses=%v", out)
	}

	// Profile exposes status metadata but never credential values.
	setMode("vip")
	w := callMember(t, func(w http.ResponseWriter, r *http.Request) { a.memberRoute(w, r, alice, "/member/profile") }, http.MethodGet, "/member/profile", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"Providers"`) || strings.Contains(w.Body.String(), "UID=1") {
		t.Fatalf("profile=%d %s", w.Code, w.Body.String())
	}
}

func TestMemberProviderStatusGuangya(t *testing.T) {
	var mu sync.Mutex
	mode := "vip"
	tokenForAssets := func(r *http.Request) string {
		return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	refreshCalls := 0
	badHeaders := []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		mu.Lock()
		m := mode
		mu.Unlock()
		switch r.URL.Path {
		case "/assets":
			if r.Header.Get("X-Client-Id") != gyClient || r.Header.Get("dt") != "4" || r.Header.Get("X-Device-Name") != "PC-Policy" {
				mu.Lock()
				badHeaders = append(badHeaders, "assets:"+r.Header.Get("X-Client-Id")+":"+r.Header.Get("dt")+":"+r.Header.Get("X-Device-Name"))
				mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			tok := tokenForAssets(r)
			if tok == "tok-expired" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			switch m {
			case "vip":
				w.Write([]byte(`{"code":0,"data":{"vipStatus":2,"svipStatus":0,"vipExpireTime":1798732800}}`))
			case "nonvip":
				w.Write([]byte(`{"code":0,"data":{"vipStatus":1,"svipStatus":0}}`))
			case "expired":
				w.Write([]byte(`{"code":0,"data":{"vipStatus":3}}`))
			case "svip":
				w.Write([]byte(`{"code":0,"data":{"vipStatus":1,"svipStatus":2}}`))
			default:
				w.Write([]byte(`{"code":1,"data":{}}`))
			}
		case "/token":
			mu.Lock()
			refreshCalls++
			m := mode
			mu.Unlock()
			if r.Header.Get("X-Client-Id") != gyClient {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var body M
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["grant_type"] != "refresh_token" || body["refresh_token"] != "ref-1" || body["client_id"] != gyClient {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if m == "refresh-fail" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.Write([]byte(`{"access_token":"tok-new","refresh_token":"ref-2"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	oldAssets, oldToken := memberGyAssetsURL, gyTokenURL
	memberGyAssetsURL, gyTokenURL = srv.URL+"/assets", srv.URL+"/token"
	t.Cleanup(func() { memberGyAssetsURL, gyTokenURL = oldAssets, oldToken })

	a := testApp(t)
	a.member = testMemberCenter(t)
	stubMemberValidators(t, func(string) error { return nil }, func(map[string]string, string) error { return nil })
	setMode := func(s string) { mu.Lock(); mode = s; mu.Unlock() }

	bob := registerMember(t, a, "bob")
	bindMemberGY(t, a, bob, "tok-1", "ref-1")
	setMode("vip")
	v := a.member.queryGuangyaMembership("bob")
	if v["status"] != "vip" {
		t.Fatalf("vip=%v", v)
	}
	// vipExpireTime 1798732800 = 2027-01-01 00:00:00 UTC+8.
	if v["expire"] != "2027-01-01" {
		t.Fatalf("expire=%v", v)
	}
	setMode("nonvip")
	if v := a.member.queryGuangyaMembership("bob"); v["status"] != "non_vip" {
		t.Fatalf("nonvip=%v", v)
	}
	setMode("expired")
	if v := a.member.queryGuangyaMembership("bob"); v["status"] != "expired" {
		t.Fatalf("expired=%v", v)
	}
	setMode("svip")
	if v := a.member.queryGuangyaMembership("bob"); v["status"] != "vip" {
		t.Fatalf("svip=%v", v)
	}
	setMode("unknown")
	if v := a.member.queryGuangyaMembership("bob"); v["status"] != "unknown" {
		t.Fatalf("unknown=%v", v)
	}

	// 401 triggers a token refresh and retry.
	setMode("vip")
	carol := registerMember(t, a, "carol")
	bindMemberGY(t, a, carol, "tok-expired", "ref-1")
	mu.Lock()
	beforeRefresh := refreshCalls
	mu.Unlock()
	if v := a.member.queryGuangyaMembership("carol"); v["status"] != "vip" {
		t.Fatalf("refreshed=%v", v)
	}
	mu.Lock()
	if refreshCalls != beforeRefresh+1 {
		t.Fatalf("refresh calls=%d want %d", refreshCalls, beforeRefresh+1)
	}
	mu.Unlock()

	// Failed refresh marks the account expired.
	setMode("refresh-fail")
	dave := registerMember(t, a, "dave")
	bindMemberGY(t, a, dave, "tok-expired", "ref-1")
	if v := a.member.queryGuangyaMembership("dave"); v["status"] != "expired" {
		t.Fatalf("refresh fail=%v", v)
	}

	// Async cache + refresh for Guangya.
	setMode("vip")
	first := a.memberProviderStatuses("bob", false)
	if first["guangya"].(M)["status"] != "checking" || first["115"].(M)["status"] != "unbound" {
		t.Fatalf("first guangya=%v", first)
	}
	waitMemberStatus(t, a.member, "bob", "guangya", "vip")
	setMode("nonvip")
	if got := a.memberProviderStatuses("bob", false); got["guangya"].(M)["status"] != "vip" {
		t.Fatalf("guangya cache not honored: %v", got)
	}
	if got := a.memberProviderStatuses("bob", true); got["guangya"].(M)["status"] != "checking" {
		t.Fatalf("guangya refresh=%v", got)
	}
	waitMemberStatus(t, a.member, "bob", "guangya", "non_vip")

	mu.Lock()
	bad := append([]string(nil), badHeaders...)
	mu.Unlock()
	if len(bad) > 0 {
		t.Fatalf("guangya device headers wrong: %v", bad)
	}

	// Admin user listing includes provider status without leaking credentials.
	info := a.memberAdminInfo(bob, false)
	raw, _ := json.Marshal(info)
	if !strings.Contains(string(raw), `"Providers"`) || strings.Contains(string(raw), "tok-") || strings.Contains(string(raw), "ref-") {
		t.Fatalf("admin info=%s", raw)
	}
	if users := a.usersWithRefresh(false); len(users) == 0 {
		t.Fatal("no users returned")
	} else {
		b, _ := json.Marshal(users)
		if !strings.Contains(string(b), `"Providers"`) || strings.Contains(string(b), "tok-1") || strings.Contains(string(b), "ref-1") {
			t.Fatalf("users leaked credential or missing providers")
		}
	}
	// HTTP admin listing with ?refresh=1 succeeds and returns status metadata.
	var au User
	if err := a.db.QueryRow("SELECT id,name,hash,admin,first_admin,max_devices FROM users WHERE admin=1 LIMIT 1").Scan(&au.ID, &au.Name, &au.Hash, &au.Admin, &au.First, &au.Max); err != nil {
		t.Fatal(err)
	}
	at := memberToken(t, a, au)
	w := memberReq(a, at, "GET", "/admin/users?refresh=1", nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"Providers"`) || strings.Contains(w.Body.String(), "tok-") || strings.Contains(w.Body.String(), "ref-") {
		t.Fatalf("admin users refresh=%d %s", w.Code, w.Body.String())
	}
	// Drain any status refresh triggered by the admin request before closing servers.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		a.member.statusMu.Lock()
		pending := len(a.member.statusPending)
		a.member.statusMu.Unlock()
		if pending == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}
