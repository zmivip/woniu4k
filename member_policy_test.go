package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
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
	writeMember115Credential(t, a.member, u.Name, "UID=1; CID=2; SEID=3")
	rec, _ := a.member.readBinding(u.Name)
	if rec.Providers == nil {
		rec.Providers = map[string]bindingProvider{}
	}
	rec.Member = u.Name
	rec.Providers["115"] = bindingProvider{BoundAt: time.Now().Unix()}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicPrivateFile(a.member.bindingPath(u.Name), raw); err != nil {
		t.Fatal(err)
	}
}

func bindMemberGY(t *testing.T, a *App, u User) {
	t.Helper()
	writeMemberGYCredential(t, a.member, u.Name)
	rec, _ := a.member.readBinding(u.Name)
	if rec.Providers == nil {
		rec.Providers = map[string]bindingProvider{}
	}
	rec.Member = u.Name
	rec.Providers["guangya"] = bindingProvider{BoundAt: time.Now().Unix()}
	raw, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := atomicPrivateFile(a.member.bindingPath(u.Name), raw); err != nil {
		t.Fatal(err)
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
	alice := createMemberUser(t, a, "alice", "secret12345")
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
	bindMemberGY(t, a, alice)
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

	// Disabled members see nothing and their tokens stop working.
	if err := a.setMemberDisabled(alice.ID, true); err != nil {
		t.Fatal(err)
	}
	if set, restricted := a.memberAllowedLibrarySet(alice); !restricted || len(set) != 0 {
		t.Fatalf("disabled allowed=%v", set)
	}
	if w := memberReq(a, tok, "GET", "/Users/"+alice.ID+"/Views", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("disabled token still authorized: %d %s", w.Code, w.Body.String())
	}
	dto := a.userDTO(alice)
	if policy := dto["Policy"].(M); policy["EnableAllFolders"] != false || len(policy["EnabledFolders"].([]string)) != 0 || policy["EnableMediaPlayback"] != false {
		t.Fatalf("disabled policy=%v", policy)
	}
	if dto["Disabled"] != true {
		t.Fatalf("disabled user dto=%v", dto)
	}
	// Restored members see their bound providers again.
	if err := a.setMemberDisabled(alice.ID, false); err != nil {
		t.Fatal(err)
	}
	if dto := a.userDTO(alice); dto["Disabled"] != false {
		t.Fatalf("restored user dto=%v", dto)
	}
	if set, _ := a.memberAllowedLibrarySet(alice); !reflect.DeepEqual(set, wantSet) {
		t.Fatalf("restored allowed=%v", set)
	}
	// Removing the 115 binding leaves only Guangya libraries.
	if err := os.Remove(a.member.cookie115Path(alice.Name)); err != nil {
		t.Fatal(err)
	}
	rec, _ := a.member.readBinding(alice.Name)
	delete(rec.Providers, "115")
	raw, _ := json.Marshal(rec)
	if err := atomicPrivateFile(a.member.bindingPath(alice.Name), raw); err != nil {
		t.Fatal(err)
	}
	if set, _ := a.memberAllowedLibrarySet(alice); !reflect.DeepEqual(set, map[string]bool{"libgy": true}) {
		t.Fatalf("after unbind allowed=%v", set)
	}

	// Without a configured member center legacy users stay unrestricted.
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
