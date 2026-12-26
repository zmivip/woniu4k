package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
)

// compatRoute implements the remaining Emby-compatible endpoints EmbyHub relies
// on: user lifecycle (create/policy/delete/password/avatar), /Devices,
// /ScheduledTasks, /Items/{id}/Ancestors, /Collections (BoxSet) and
// /System/Restart. It is called right after authentication.
func (a *App) compatRoute(w http.ResponseWriter, r *http.Request, u User, p string) bool {
	l := strings.ToLower(p)
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case l == "/users/new":
		a.compatUserNew(w, r, u)
		return true
	case l == "/devices":
		a.compatDevices(w, r, u)
		return true
	case l == "/scheduledtasks":
		a.compatScheduledTasks(w, r, u)
		return true
	case len(parts) == 3 && strings.EqualFold(parts[0], "scheduledtasks") && strings.EqualFold(parts[1], "running"):
		a.compatScheduledTaskRunning(w, r, u, parts[2])
		return true
	case l == "/system/restart":
		a.compatSystemRestart(w, r, u)
		return true
	case l == "/user_usage_stats/submit_custom_query":
		a.compatSubmitCustomQuery(w, r, u)
		return true
	case l == "/system/activitylog/entries":
		a.compatActivityLog(w, r, u)
		return true
	case len(parts) == 2 && strings.EqualFold(parts[0], "items") && r.Method == http.MethodDelete:
		if a.compatCollectionDeleteItem(w, r, u, parts[1]) {
			return true
		}
	case len(parts) == 3 && strings.EqualFold(parts[0], "items") && strings.EqualFold(parts[2], "ancestors"):
		a.compatItemAncestors(w, r, u, parts[1])
		return true
	case len(parts) == 3 && strings.EqualFold(parts[0], "users") && strings.EqualFold(parts[2], "policy"):
		a.compatUserPolicy(w, r, u, parts[1])
		return true
	case len(parts) == 4 && strings.EqualFold(parts[0], "users") && strings.EqualFold(parts[2], "images") && strings.EqualFold(parts[3], "primary"):
		a.compatUserAvatar(w, r, u, parts[1])
		return true
	case len(parts) == 2 && strings.EqualFold(parts[0], "users") && r.Method == http.MethodDelete:
		a.compatUserDelete(w, r, u, parts[1])
		return true
	case l == "/collections":
		a.compatCollections(w, r, u)
		return true
	case len(parts) == 2 && strings.EqualFold(parts[0], "collections") && r.Method == http.MethodDelete:
		a.compatCollectionDelete(w, r, u, parts[1])
		return true
	case len(parts) == 3 && strings.EqualFold(parts[0], "collections") && strings.EqualFold(parts[2], "items"):
		a.compatCollectionItems(w, r, u, parts[1])
		return true
	}
	return false
}

func (a *App) compatUserByID(uid string) (User, error) {
	var x User
	e := a.db.QueryRow("SELECT id,name,hash,admin,first_admin,max_devices FROM users WHERE id=?", uid).
		Scan(&x.ID, &x.Name, &x.Hash, &x.Admin, &x.First, &x.Max)
	return x, e
}

// ---- User lifecycle ----

// compatUserNew handles POST /Users/New (EmbyHub creates accounts through it).
func (a *App) compatUserNew(w http.ResponseWriter, r *http.Request, u User) {
	if r.Method != http.MethodPost {
		fail(w, 405, "POST required")
		return
	}
	if !u.Admin && !u.apiScope("user") {
		fail(w, 403, "需要管理员或API密钥")
		return
	}
	var b struct{ Name string }
	if !body(w, r, &b) {
		return
	}
	b.Name = strings.TrimSpace(b.Name)
	if !validMemberName(b.Name) {
		fail(w, 400, "用户名需为 2–24 位字母、数字、中文、下划线、短横线、@ 或 .")
		return
	}
	// Emby clients always set a password separately through /Users/{id}/Password;
	// store a random high-entropy hash so the account cannot be logged into until
	// a password is assigned.
	pw := id() + id()
	h, e := bcrypt.GenerateFromPassword([]byte(pw), 12)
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
	_, e = tx.Exec("INSERT INTO users VALUES(?,?,?,?,?,?)", uid, b.Name, string(h), false, false, 2)
	if e == nil {
		e = tx.Commit()
	}
	if e != nil {
		fail(w, 409, "用户名重复或保存失败")
		return
	}
	x, e := a.compatUserByID(uid)
	if e != nil {
		fail(w, 500, "读取失败")
		return
	}
	respond(w, a.userDTO(x))
}

// compatUserPolicy handles POST /Users/{id}/Policy.
func (a *App) compatUserPolicy(w http.ResponseWriter, r *http.Request, u User, uid string) {
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		fail(w, 405, "POST required")
		return
	}
	if !u.Admin && !u.apiScope("user") {
		fail(w, 403, "需要管理员或API密钥")
		return
	}
	if _, e := a.compatUserByID(uid); e != nil {
		fail(w, 404, "用户不存在")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var raw M
	if e := json.NewDecoder(r.Body).Decode(&raw); e != nil {
		fail(w, 400, "无效 JSON")
		return
	}
	if v, ok := raw["IsDisabled"]; ok {
		if disabled, ok := v.(bool); ok {
			if e := a.setMemberDisabled(uid, disabled); e != nil {
				fail(w, 500, "用户状态保存失败")
				return
			}
			if disabled {
				a.logExec("revoke tokens for disabled user", "DELETE FROM tokens WHERE user_id=?", uid)
				a.logExec("clear plays for disabled user", "DELETE FROM plays WHERE user_id=?", uid)
			}
		}
	}
	_, hasAll := raw["EnableAllFolders"]
	_, hasFolders := raw["EnabledFolders"]
	if hasAll || hasFolders {
		enableAll := true
		if v, ok := raw["EnableAllFolders"]; ok {
			if b, ok := v.(bool); ok {
				enableAll = b
			} else {
				enableAll = false
			}
		}
		seen := map[string]bool{}
		folders := []string{}
		if list, ok := raw["EnabledFolders"].([]any); ok {
			for _, item := range list {
				id, ok := item.(string)
				if !ok {
					continue
				}
				id = strings.TrimSpace(id)
				if id == "" || seen[id] {
					continue
				}
				seen[id] = true
				var n int
				if a.db.QueryRow("SELECT 1 FROM libraries WHERE id=?", id).Scan(&n) == nil {
					folders = append(folders, id)
				}
			}
		}
		sort.Strings(folders)
		target, _ := a.compatUserByID(uid)
		base, restricted := a.baseMemberAllowedLibrarySet(target)
		sameAsBase := restricted && len(folders) == len(base)
		if sameAsBase {
			for _, id := range folders {
				if !base[id] {
					sameAsBase = false
					break
				}
			}
		}
		if enableAll || len(folders) == 0 || sameAsBase {
			// Round-tripping the policy EmbyHub read back from GET /Users/{id}
			// must not freeze the computed folder list, and an empty list must
			// not lock the account out of its provider-scoped libraries.
			a.logExec("clear user folder policy", "DELETE FROM user_folder_policy WHERE user_id=?", uid)
		} else {
			rawFolders, _ := json.Marshal(folders)
			enable := int64(0)
			if enableAll {
				enable = 1
			}
			if _, e := a.db.Exec("INSERT INTO user_folder_policy(user_id,enable_all,folders,updated) VALUES(?,?,?,?) ON CONFLICT(user_id) DO UPDATE SET enable_all=excluded.enable_all,folders=excluded.folders,updated=excluded.updated", uid, enable, string(rawFolders), time.Now().Unix()); e != nil {
				fail(w, 500, "媒体库权限保存失败")
				return
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}

// compatUserDelete handles DELETE /Users/{id}.
func (a *App) compatUserDelete(w http.ResponseWriter, r *http.Request, u User, uid string) {
	if !u.Admin && !u.apiScope("user") {
		fail(w, 403, "需要管理员或API密钥")
		return
	}
	var first bool
	var name string
	if e := a.db.QueryRow("SELECT first_admin,name FROM users WHERE id=?", uid).Scan(&first, &name); e != nil {
		fail(w, 404, "用户不存在")
		return
	}
	if first || (!u.API && uid == u.ID) {
		fail(w, 403, "不能删除首位管理员或当前账号")
		return
	}
	a.write.Lock()
	_, e := a.db.Exec("DELETE FROM users WHERE id=?", uid)
	if e == nil {
		_, e = a.db.Exec("DELETE FROM covers WHERE id=?", uid)
	}
	a.write.Unlock()
	if e != nil {
		fail(w, 500, "删除失败")
		return
	}
	a.deleteMemberFiles(name)
	w.WriteHeader(http.StatusNoContent)
}

// compatUserAvatar handles GET/POST/DELETE /Users/{id}/Images/Primary.
func (a *App) compatUserAvatar(w http.ResponseWriter, r *http.Request, u User, uid string) {
	var n int
	if a.db.QueryRow("SELECT 1 FROM users WHERE id=?", uid).Scan(&n) != nil {
		fail(w, 404, "用户不存在")
		return
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if a.db.QueryRow("SELECT 1 FROM covers WHERE id=?", uid).Scan(&n) != nil {
			fail(w, 404, "头像不存在")
			return
		}
		clone := r.Clone(r.Context())
		v := *r.URL
		clone.URL = &v
		clone.URL.Path = "/Items/" + uid + "/Images/Primary"
		a.serveImage(w, clone, uid)
	case http.MethodPost:
		if !u.Admin && !u.apiScope("user") && u.ID != uid {
			fail(w, 403, "无权限")
			return
		}
		const limit = 10 << 20
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(base64.StdEncoding.EncodedLen(limit)+4096)))
		if err != nil {
			fail(w, 413, "头像最大10MB")
			return
		}
		data := bytes.TrimSpace(raw)
		if bytes.HasPrefix(bytes.ToLower(data), []byte("data:")) {
			if i := bytes.IndexByte(data, ','); i > 0 {
				data = bytes.TrimSpace(data[i+1:])
			}
		}
		mime := http.DetectContentType(data)
		if !coverMIME(mime) {
			text := string(bytes.TrimSpace(data))
			decoded, derr := base64.StdEncoding.DecodeString(text)
			if derr != nil {
				decoded, derr = base64.RawStdEncoding.DecodeString(text)
			}
			if derr != nil {
				fail(w, 400, "无效图片或Base64数据")
				return
			}
			data = decoded
			mime = http.DetectContentType(data)
		}
		if len(data) > limit {
			fail(w, 413, "头像最大10MB")
			return
		}
		if !coverMIME(mime) {
			fail(w, 400, "仅支持JPEG、PNG、WebP")
			return
		}
		a.write.Lock()
		_, err = a.db.Exec("INSERT INTO covers(id,mime,data) VALUES(?,?,?) ON CONFLICT(id) DO UPDATE SET mime=excluded.mime,data=excluded.data", uid, mime, data)
		a.write.Unlock()
		if err != nil {
			fail(w, 500, "保存失败")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		if !u.Admin && !u.apiScope("user") && u.ID != uid {
			fail(w, 403, "无权限")
			return
		}
		a.write.Lock()
		_, err := a.db.Exec("DELETE FROM covers WHERE id=?", uid)
		a.write.Unlock()
		if err != nil {
			fail(w, 500, "删除失败")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(w, 405, "method")
	}
}

// ---- Devices ----

// compatDevices handles GET /Devices and DELETE /Devices?Id=.
func (a *App) compatDevices(w http.ResponseWriter, r *http.Request, u User) {
	if !u.Admin && !u.API {
		fail(w, 403, "需要管理员或API密钥")
		return
	}
	switch r.Method {
	case http.MethodGet:
		type devInfo struct {
			id, name, app, uid, uname string
			last                      time.Time
		}
		devs := map[string]*devInfo{}
		get := func(id string) *devInfo {
			if d, ok := devs[id]; ok {
				return d
			}
			d := &devInfo{id: id, name: id, app: "woniu4k"}
			devs[id] = d
			return d
		}
		if rows, err := a.db.Query(`SELECT t.device, t.user_id, COALESCE(u.name,''), t.expires FROM tokens t LEFT JOIN users u ON u.id=t.user_id`); err == nil {
			for rows.Next() {
				var id, uid, uname string
				var expires int64
				if rows.Scan(&id, &uid, &uname, &expires) != nil || strings.TrimSpace(id) == "" {
					continue
				}
				d := get(id)
				if d.uname == "" {
					d.uid, d.uname = uid, uname
				}
				// Tokens live 30 days from login; use that as the last-seen estimate
				// when no playback/login activity is available.
				if t := time.Unix(expires, 0).Add(-30 * 24 * time.Hour); t.After(d.last) {
					d.last = t
				}
			}
			closeQuietly(rows)
		}
		if rows, err := a.db.Query(`SELECT p.device, p.user_id, COALESCE(u.name,''), p.updated FROM plays p LEFT JOIN users u ON u.id=p.user_id`); err == nil {
			for rows.Next() {
				var id, uid, uname string
				var updated int64
				if rows.Scan(&id, &uid, &uname, &updated) != nil || strings.TrimSpace(id) == "" {
					continue
				}
				d := get(id)
				t := time.Unix(updated, 0)
				if !t.Before(d.last) {
					d.uid, d.uname = uid, uname
				}
				if t.After(d.last) {
					d.last = t
				}
			}
			closeQuietly(rows)
		}
		a.activity.mu.Lock()
		for _, v := range a.activity.entries {
			if v.DeviceKey == "" || v.Hidden || v.Category != "playback" {
				continue
			}
			d := get(v.DeviceKey)
			if v.Device != "" {
				d.name = v.Device
			}
			if v.Client != "" {
				d.app = v.Client
			}
			if v.UserID != "" {
				d.uid, d.uname = v.UserID, v.Username
			}
			if v.Updated.After(d.last) {
				d.last = v.Updated
			}
		}
		a.activity.mu.Unlock()
		out := make([]M, 0, len(devs))
		for _, d := range devs {
			date := ""
			if !d.last.IsZero() {
				date = d.last.UTC().Format("2006-01-02T15:04:05")
			}
			out = append(out, M{
				"Id": d.id, "Name": d.name, "AppName": d.app,
				"LastUserName": d.uname, "LastUserId": d.uid,
				"DateLastActivity": date,
			})
		}
		sort.Slice(out, func(i, j int) bool {
			di, _ := out[i]["DateLastActivity"].(string)
			dj, _ := out[j]["DateLastActivity"].(string)
			if di != dj {
				return di > dj
			}
			ii, _ := out[i]["Id"].(string)
			ij, _ := out[j]["Id"].(string)
			return ii < ij
		})
		respond(w, M{"Items": out, "TotalRecordCount": len(out)})
	case http.MethodDelete:
		if !u.Admin && !u.apiScope("user") {
			fail(w, 403, "需要管理员或API密钥")
			return
		}
		id := strings.TrimSpace(q(r, "Id"))
		if id == "" {
			fail(w, 400, "缺少设备 Id")
			return
		}
		type playRow struct{ uid, item string }
		var list []playRow
		if rows, err := a.db.Query("SELECT user_id, item FROM plays WHERE device=?", id); err == nil {
			for rows.Next() {
				var p playRow
				if rows.Scan(&p.uid, &p.item) == nil {
					list = append(list, p)
				}
			}
			closeQuietly(rows)
		}
		for _, p := range list {
			a.dropSession(p.uid, id, p.item)
		}
		a.activity.mu.Lock()
		for _, v := range a.activity.entries {
			if v.DeviceKey == id {
				v.Hidden = true
			}
		}
		a.activity.mu.Unlock()
		a.logExec("clear plays for device", "DELETE FROM plays WHERE device=?", id)
		a.logExec("revoke tokens for device", "DELETE FROM tokens WHERE device=?", id)
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(w, 405, "method")
	}
}

// ---- Scheduled tasks ----

func (a *App) compatScheduledTasks(w http.ResponseWriter, r *http.Request, u User) {
	if r.Method != http.MethodGet {
		fail(w, 405, "GET required")
		return
	}
	if !u.Admin && !u.API {
		fail(w, 403, "需要管理员或API密钥")
		return
	}
	var scanning int
	logErr("count scanning libraries", a.db.QueryRow("SELECT count(*) FROM libraries WHERE status='scanning'").Scan(&scanning))
	state := "Idle"
	if scanning > 0 {
		state = "Running"
	}
	var lastResult any
	a.activity.mu.Lock()
	var best activityEntry
	found := false
	for _, v := range a.activity.entries {
		if v.Category != "scan" && v.Category != "update" {
			continue
		}
		if v.State != "complete" && v.State != "error" {
			continue
		}
		if !found || v.Updated.After(best.Updated) {
			best = *v
			found = true
		}
	}
	a.activity.mu.Unlock()
	if found {
		status := "Completed"
		if best.State == "error" {
			status = "Failed"
		}
		lastResult = M{
			"Status":       status,
			"StartTimeUtc": best.Started.UTC().Format("2006-01-02T15:04:05.0000000Z"),
			"EndTimeUtc":   best.Updated.UTC().Format("2006-01-02T15:04:05.0000000Z"),
		}
	}
	tasks := []M{
		{
			"Id": "scan-all", "Name": "Scan media library", "Key": "RefreshLibrary",
			"Description": "扫描所有媒体库", "Category": "Library", "State": state,
			"IsHidden": false, "LastExecutionResult": lastResult, "Triggers": []M{},
		},
		{
			"Id": "scan-update", "Name": "Refresh library metadata", "Key": "RefreshLibraryMetadata",
			"Description": "增量刷新媒体库元数据", "Category": "Library", "State": state,
			"IsHidden": false, "LastExecutionResult": nil, "Triggers": []M{},
		},
		{
			"Id": "tmdb-cleanup", "Name": "Clean TMDB cache", "Key": "CleanTMDBMetadata",
			"Description": "清理过期的 TMDB 元数据缓存与图片缓存", "Category": "Library", "State": "Idle",
			"IsHidden": false, "LastExecutionResult": nil, "Triggers": []M{},
		},
	}
	respond(w, tasks)
}

func (a *App) compatScheduledTaskRunning(w http.ResponseWriter, r *http.Request, u User, tid string) {
	if !u.Admin && !u.apiScope("scan") {
		fail(w, 403, "需要管理员或API密钥")
		return
	}
	switch r.Method {
	case http.MethodPost:
		switch tid {
		case "scan-all":
			go a.scanAll()
		case "scan-update":
			go a.scanAllIncremental()
		case "tmdb-cleanup":
			go a.tmdbCleanup()
		default:
			fail(w, 404, "任务不存在")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		// Scanning cannot be cancelled mid-run; accept the stop request so the
		// management UI does not surface an error.
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(w, 405, "method")
	}
}

func (a *App) scanAllIncremental() {
	for _, l := range a.libraries() {
		if id, ok := l["Id"].(string); ok {
			go a.scanLibraryMode(id, true)
		}
	}
}

// ---- System ----

func (a *App) compatSystemRestart(w http.ResponseWriter, r *http.Request, u User) {
	if r.Method != http.MethodPost {
		fail(w, 405, "POST required")
		return
	}
	if !u.Admin || u.API {
		fail(w, 403, "需要管理员账号")
		return
	}
	w.WriteHeader(http.StatusNoContent)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	go func() {
		time.Sleep(1500 * time.Millisecond)
		log.Printf("restart requested via /System/Restart")
		os.Exit(0)
	}()
}

// ---- Ancestors ----

func (a *App) compatItemAncestors(w http.ResponseWriter, r *http.Request, u User, i string) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		fail(w, 405, "GET required")
		return
	}
	x, err := a.item(i)
	if err != nil {
		respond(w, []M{})
		return
	}
	if !a.memberSeeLibrary(u, x.Lib) {
		fail(w, 404, "媒体不存在")
		return
	}
	out := []M{}
	seen := map[string]bool{x.ID: true}
	cur := x
	for depth := 0; depth < 6; depth++ {
		if cur.Parent == "" || cur.Parent == cur.Lib || seen[cur.Parent] {
			break
		}
		p, err := a.item(cur.Parent)
		if err != nil {
			break
		}
		seen[p.ID] = true
		if u.API {
			out = append(out, a.dto(p))
		} else {
			out = append(out, a.viewerDTO(p, r, u))
		}
		cur = p
	}
	respond(w, out)
}

// ---- Collections (BoxSet) ----

func collectionIDs(r *http.Request) []string {
	raw := q(r, "Ids")
	if raw == "" {
		return nil
	}
	seen := map[string]bool{}
	out := []string{}
	for _, v := range strings.Split(raw, ",") {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

func (a *App) compatCollections(w http.ResponseWriter, r *http.Request, u User) {
	if !u.Admin && !u.API {
		fail(w, 403, "需要管理员或API密钥")
		return
	}
	switch r.Method {
	case http.MethodPost:
		if !u.Admin && !u.apiScope("scan") {
			fail(w, 403, "需要管理员或API密钥")
			return
		}
		name := strings.TrimSpace(q(r, "Name"))
		if name == "" {
			var b struct{ Name string }
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			logErr("decode collection name body", json.NewDecoder(r.Body).Decode(&b))
			name = strings.TrimSpace(b.Name)
		}
		if name == "" {
			fail(w, 400, "合集名称不能为空")
			return
		}
		if len(name) > 128 {
			fail(w, 400, "合集名称过长")
			return
		}
		cid := id()
		tx, e := a.db.Begin()
		if e != nil {
			fail(w, 500, "保存失败")
			return
		}
		defer rollbackTx(tx)
		_, e = tx.Exec("INSERT INTO collections(id,name,created) VALUES(?,?,?)", cid, name, time.Now().Unix())
		if e == nil {
			for pos, itemID := range collectionIDs(r) {
				var n int
				if tx.QueryRow("SELECT 1 FROM items WHERE id=?", itemID).Scan(&n) != nil {
					continue
				}
				if _, e = tx.Exec("INSERT INTO collection_items(collection_id,item_id,position) VALUES(?,?,?) ON CONFLICT DO NOTHING", cid, itemID, pos); e != nil {
					break
				}
			}
		}
		if e == nil {
			e = tx.Commit()
		}
		if e != nil {
			fail(w, 500, "保存失败")
			return
		}
		respond(w, M{"Id": cid, "Name": name, "Type": "BoxSet", "IsFolder": true, "ServerId": a.serverID})
	case http.MethodGet:
		rows, e := a.db.Query("SELECT c.id, c.name, (SELECT count(*) FROM collection_items ci WHERE ci.collection_id=c.id) FROM collections c ORDER BY c.name, c.id")
		if e != nil {
			fail(w, 500, "读取失败")
			return
		}
		defer closeQuietly(rows)
		out := []M{}
		for rows.Next() {
			var cid, name string
			var n int
			if rows.Scan(&cid, &name, &n) == nil {
				out = append(out, a.collectionDTO(cid, name, n))
			}
		}
		respond(w, M{"Items": out, "TotalRecordCount": len(out)})
	default:
		fail(w, 405, "method")
	}
}

func (a *App) collectionDTO(cid, name string, count int) M {
	return M{
		"Id": cid, "Name": name, "SortName": name, "Type": "BoxSet", "IsFolder": true,
		"ServerId": a.serverID, "ImageTags": M{}, "BackdropImageTags": []string{},
		"ChildCount": count, "MediaType": "Video",
		"UserData": M{"PlaybackPositionTicks": 0, "Played": false, "IsFavorite": false},
	}
}

func (a *App) compatCollectionItems(w http.ResponseWriter, r *http.Request, u User, cid string) {
	if !u.Admin && !u.apiScope("scan") {
		fail(w, 403, "需要管理员或API密钥")
		return
	}
	var name string
	if a.db.QueryRow("SELECT name FROM collections WHERE id=?", cid).Scan(&name) != nil {
		fail(w, 404, "合集不存在")
		return
	}
	ids := collectionIDs(r)
	switch r.Method {
	case http.MethodPost:
		a.write.Lock()
		var e error
		for i, itemID := range ids {
			var n int
			if a.db.QueryRow("SELECT 1 FROM items WHERE id=?", itemID).Scan(&n) != nil {
				continue
			}
			var maxPos int64
			logErr("load collection max position", a.db.QueryRow("SELECT COALESCE(max(position),-1) FROM collection_items WHERE collection_id=?", cid).Scan(&maxPos))
			if _, e = a.db.Exec("INSERT INTO collection_items(collection_id,item_id,position) VALUES(?,?,?) ON CONFLICT DO NOTHING", cid, itemID, maxPos+1+int64(i)); e != nil {
				break
			}
		}
		a.write.Unlock()
		if e != nil {
			fail(w, 500, "保存失败")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	case http.MethodDelete:
		a.write.Lock()
		var e error
		for _, itemID := range ids {
			if _, e = a.db.Exec("DELETE FROM collection_items WHERE collection_id=? AND item_id=?", cid, itemID); e != nil {
				break
			}
		}
		a.write.Unlock()
		if e != nil {
			fail(w, 500, "删除失败")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(w, 405, "method")
	}
}

func (a *App) compatCollectionDelete(w http.ResponseWriter, r *http.Request, u User, cid string) {
	if !u.Admin && !u.apiScope("scan") {
		fail(w, 403, "需要管理员或API密钥")
		return
	}
	a.write.Lock()
	_, e := a.db.Exec("DELETE FROM collections WHERE id=?", cid)
	a.write.Unlock()
	if e != nil {
		fail(w, 500, "删除失败")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// compatCollectionDeleteItem handles DELETE /Items/{id} for collections only.
func (a *App) compatCollectionDeleteItem(w http.ResponseWriter, r *http.Request, u User, i string) bool {
	var name string
	if a.db.QueryRow("SELECT name FROM collections WHERE id=?", i).Scan(&name) != nil {
		return false
	}
	if !u.Admin && !u.apiScope("scan") {
		fail(w, 403, "需要管理员或API密钥")
		return true
	}
	a.write.Lock()
	_, e := a.db.Exec("DELETE FROM collections WHERE id=?", i)
	a.write.Unlock()
	if e != nil {
		fail(w, 500, "删除失败")
		return true
	}
	w.WriteHeader(http.StatusNoContent)
	return true
}

// compatCollectionsItems intercepts the two collection listing shapes used by
// EmbyHub's smart collections plugin: ParentId=<collection id> and
// IncludeItemTypes=BoxSet searches.
func (a *App) compatCollectionsItems(w http.ResponseWriter, r *http.Request, u User) bool {
	parent := strings.TrimSpace(q(r, "ParentId"))
	isBoxSet := false
	for _, t := range strings.Split(q(r, "IncludeItemTypes"), ",") {
		if strings.EqualFold(strings.TrimSpace(t), "BoxSet") {
			isBoxSet = true
		}
	}
	if parent != "" && !isBoxSet {
		var name string
		if a.db.QueryRow("SELECT name FROM collections WHERE id=?", parent).Scan(&name) != nil {
			return false
		}
		limit := 60
		if n, e := strconv.Atoi(q(r, "Limit")); e == nil && n > 0 {
			limit = n
		}
		if limit > 1000 {
			limit = 1000
		}
		start := 0
		if n, e := strconv.Atoi(q(r, "StartIndex")); e == nil && n > 0 {
			start = n
		}
		allowed, restricted := a.memberAllowedLibrarySet(u)
		where := "ci.collection_id=?"
		args := Args{parent}
		if restricted {
			if len(allowed) == 0 {
				respond(w, M{"Items": []M{}, "TotalRecordCount": 0, "StartIndex": start})
				return true
			}
			ids := make([]string, 0, len(allowed))
			for id := range allowed {
				ids = append(ids, id)
			}
			sort.Strings(ids)
			where += " AND i.lib IN (" + placeholders(len(ids)) + ")"
			for _, id := range ids {
				args = append(args, id)
			}
		}
		var total int
		logErr("count collection items", a.db.QueryRow("SELECT count(*) FROM collection_items ci JOIN items i ON i.id=ci.item_id WHERE "+where, args...).Scan(&total))
		query := "SELECT i." + strings.ReplaceAll(cols, ",", ",i.") + " FROM collection_items ci JOIN items i ON i.id=ci.item_id WHERE " + where + " ORDER BY ci.position, i.name, i.id LIMIT ? OFFSET ?"
		args = append(args, limit, start)
		rows, e := a.db.Query(query, args...)
		if e != nil {
			fail(w, 500, "查询失败")
			return true
		}
		items := []M{}
		for rows.Next() {
			x, err := readItem(rows)
			if err != nil {
				continue
			}
			if u.API {
				items = append(items, a.dto(x))
			} else {
				items = append(items, a.viewerDTO(x, r, u))
			}
		}
		closeQuietly(rows)
		respond(w, M{"Items": items, "TotalRecordCount": total, "StartIndex": start})
		return true
	}
	if !isBoxSet {
		return false
	}
	search := strings.TrimSpace(q(r, "SearchTerm"))
	limit := 20
	if n, e := strconv.Atoi(q(r, "Limit")); e == nil && n > 0 {
		limit = n
	}
	if limit > 1000 {
		limit = 1000
	}
	query := "SELECT c.id, c.name, (SELECT count(*) FROM collection_items ci WHERE ci.collection_id=c.id) FROM collections c"
	args := Args{}
	if search != "" {
		escaped := strings.NewReplacer("\\", "\\\\", "%", "\\%", "_", "\\_").Replace(search)
		query += " WHERE c.name ILIKE ? ESCAPE '\\'"
		args = append(args, "%"+escaped+"%")
	}
	query += " ORDER BY c.name, c.id LIMIT ?"
	args = append(args, limit)
	rows, e := a.db.Query(query, args...)
	if e != nil {
		fail(w, 500, "查询失败")
		return true
	}
	out := []M{}
	for rows.Next() {
		var cid, name string
		var n int
		if rows.Scan(&cid, &name, &n) == nil {
			out = append(out, a.collectionDTO(cid, name, n))
		}
	}
	closeQuietly(rows)
	respond(w, M{"Items": out, "TotalRecordCount": len(out), "StartIndex": 0})
	return true
}
