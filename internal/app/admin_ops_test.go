package app

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func opsDecode(t *testing.T, w *httptest.ResponseRecorder) M {
	t.Helper()
	var m M
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("invalid json: %v body=%s", err, w.Body.String())
	}
	return m
}

func opsAdmin(t *testing.T, a *App, method, path, body string) (*httptest.ResponseRecorder, M) {
	t.Helper()
	var r = httptest.NewRequest(method, path, nil)
	if body != "" {
		r = httptest.NewRequest(method, path, strings.NewReader(body))
	}
	w := httptest.NewRecorder()
	a.admin(w, r, User{ID: "admin", Name: "admin", Admin: true, First: true}, strings.TrimPrefix(path, "/emby"))
	if w.Code != 200 {
		return w, nil
	}
	return w, opsDecode(t, w)
}

func TestAdminSystemStatus(t *testing.T) {
	a := testApp(t)
	w, m := opsAdmin(t, a, "GET", "/emby/admin/system", "")
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	svc := m["Service"].(map[string]any)
	if svc["UptimeSeconds"].(float64) < 0 || svc["Goroutines"].(float64) < 1 {
		t.Fatalf("unexpected service info: %v", svc)
	}
	if svc["GoVersion"] == "" || svc["PID"].(float64) < 1 {
		t.Fatalf("unexpected service info: %v", svc)
	}
	cpu := m["CPU"].(map[string]any)
	if int(cpu["Cores"].(float64)) != runtime.NumCPU() {
		t.Fatalf("cores mismatch: %v", cpu)
	}
	if p := cpu["Percent"].(float64); p < 0 || p > 100 {
		t.Fatalf("cpu percent out of range: %v", p)
	}
	mem := m["Memory"].(map[string]any)
	if p := mem["Percent"].(float64); p < 0 || p > 100 {
		t.Fatalf("memory percent out of range: %v", p)
	}
	disk := m["Disk"].(map[string]any)
	if disk["Available"].(bool) {
		if disk["TotalBytes"].(float64) <= 0 || disk["Percent"].(float64) < 0 || disk["Percent"].(float64) > 100 {
			t.Fatalf("unexpected disk info: %v", disk)
		}
	}
	db := m["Database"].(map[string]any)
	if db["Status"] != "ok" || db["LatencyMs"].(float64) < 0 {
		t.Fatalf("unexpected database info: %v", db)
	}
	counts := m["Counts"].(map[string]any)
	if counts["Items"].(float64) != 0 || counts["Users"].(float64) < 1 {
		t.Fatalf("unexpected counts: %v", counts)
	}
	if _, ok := m["Member"]; ok {
		t.Fatal("member center status should be removed")
	}
	if m["ScanPaused"].(bool) {
		t.Fatal("scan should not be paused")
	}
	if m["Site"].(map[string]any)["ServerName"] != "woniu4k" {
		t.Fatalf("unexpected site: %v", m["Site"])
	}
	activity := m["Activity"].(map[string]any)
	for _, k := range []string{"OnlinePlayback", "RunningScans", "WaitingScans", "ProbeRunning", "ProbeWaiting", "Errors"} {
		if _, ok := activity[k]; !ok {
			t.Fatalf("activity missing %s: %v", k, activity)
		}
	}
	// Second call uses cached CPU baseline; must still succeed.
	if w, _ = opsAdmin(t, a, "GET", "/emby/admin/system", ""); w.Code != 200 {
		t.Fatalf("second call status=%d", w.Code)
	}
	if w, _ = opsAdmin(t, a, "POST", "/emby/admin/system", "{}"); w.Code != 405 {
		t.Fatalf("POST status=%d", w.Code)
	}
}

func TestAdminPlaybackCenter(t *testing.T) {
	a := testApp(t)
	var uid string
	if err := a.db.QueryRow("SELECT id FROM users LIMIT 1").Scan(&uid); err != nil {
		t.Fatal(err)
	}
	a.db.Exec("INSERT INTO libraries(id,name,path,kind) VALUES('l1','库','/media','movies')")
	a.db.Exec("INSERT INTO items(id,lib,parent,name,kind,path,seen) VALUES('i1','l1','','测试影片','Movie','/media/a.strm','')")
	now := time.Now().Unix()
	a.db.Exec("INSERT INTO plays(user_id,device,item,updated) VALUES(?,?,?,?)", uid, "dev-1", "i1", now-10)
	a.db.Exec("INSERT INTO plays(user_id,device,item,updated) VALUES(?,?,?,?)", uid, "dev-old", "i1", now-500)
	a.db.Exec("INSERT INTO userdata(user_id,item,position,played) VALUES(?,?,?,?)", uid, "i1", 123, 0)
	a.db.Exec("INSERT INTO resume_activity(user_id,item,updated) VALUES(?,?,?)", uid, "i1", time.Now().UnixNano())
	a.recordError(nil, "播放请求错误", "HTTP 502")

	w, m := opsAdmin(t, a, "GET", "/emby/admin/playback", "")
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	sessions := m["Sessions"].([]any)
	if len(sessions) != 1 {
		t.Fatalf("expected one active session, got %v", sessions)
	}
	s := sessions[0].(map[string]any)
	if s["ItemName"] != "测试影片" || s["State"] != "playing" || s["UserName"] != "admin" {
		t.Fatalf("unexpected session: %v", s)
	}
	if s["Position"].(float64) != 123 || s["IdleSeconds"].(float64) < 9 {
		t.Fatalf("unexpected session progress: %v", s)
	}
	if s["LeaseRemaining"].(float64) <= 0 || s["LeaseRemaining"].(float64) > 180 {
		t.Fatalf("unexpected lease: %v", s)
	}
	recent := m["Recent"].([]any)
	if len(recent) != 1 {
		t.Fatalf("expected one recent item, got %v", recent)
	}
	ru := recent[0].(map[string]any)["Updated"].(float64)
	if ru > float64(now+5) || ru < float64(now-60) {
		t.Fatalf("resume timestamp not normalised to seconds: %v", ru)
	}
	summary := m["Summary"].(map[string]any)
	if summary["ActiveSessions"].(float64) != 1 || summary["UsersPlaying"].(float64) != 1 ||
		summary["ResumeCount"].(float64) != 1 || summary["InProgressCount"].(float64) != 1 ||
		summary["WatchedCount"].(float64) != 0 {
		t.Fatalf("unexpected summary: %v", summary)
	}
	errs := m["Errors"].([]any)
	if len(errs) == 0 || errs[0].(map[string]any)["Name"] != "播放请求错误" {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if w, _ = opsAdmin(t, a, "POST", "/emby/admin/playback", "{}"); w.Code != 405 {
		t.Fatalf("POST status=%d", w.Code)
	}
}

func TestAdminTaskCenter(t *testing.T) {
	a := testApp(t)
	dir := t.TempDir()
	oldDir := opsBackupDir
	opsBackupDir = dir
	t.Cleanup(func() { opsBackupDir = oldDir })
	os.WriteFile(filepath.Join(dir, "emby-20260101T000000.dump"), []byte("12345"), 0600)
	os.WriteFile(filepath.Join(dir, "emby-20260102T000000.dump"), []byte("0123456789"), 0600)

	scanKey := a.newActivity("scan", "lib1", "库A")
	a.changeActivity(scanKey, func(v *activityEntry) {
		v.State = "running"
		v.Total = 100
		v.Done = 50
		v.Current = "扫描文件"
	})
	waitKey := a.newActivity("update", "", "库B")
	a.changeActivity(waitKey, func(v *activityEntry) { v.State = "waiting" })
	errKey := a.newActivity("error", "", "失败任务")
	a.changeActivity(errKey, func(v *activityEntry) { v.State = "error"; v.Error = "boom" })
	a.newActivity("playback", "i1", "播放中的影片")

	w, m := opsAdmin(t, a, "PUT", "/emby/admin/scan-schedule", `{"Enabled":true,"Frequency":"daily","Time":"03:00","Weekday":0,"Minutes":60}`)
	if w.Code != 200 {
		t.Fatalf("schedule status=%d body=%s", w.Code, w.Body.String())
	}
	w, m = opsAdmin(t, a, "GET", "/emby/admin/tasks", "")
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	counts := m["Counts"].(map[string]any)
	if counts["running"].(float64) != 1 || counts["waiting"].(float64) != 1 || counts["error"].(float64) != 1 {
		t.Fatalf("unexpected counts: %v", counts)
	}
	tasks := m["Tasks"].([]any)
	found := map[string]map[string]any{}
	for _, raw := range tasks {
		task := raw.(map[string]any)
		if task["Category"] == "playback" {
			t.Fatalf("playback activity leaked into tasks: %v", task)
		}
		found[task["Name"].(string)] = task
	}
	scanTask := found["库A"]
	if scanTask == nil || scanTask["Percent"].(float64) != 42 || scanTask["StateText"] != "处理中" {
		t.Fatalf("unexpected scan task: %v", scanTask)
	}
	if found["失败任务"] == nil || found["失败任务"]["Error"] != "boom" {
		t.Fatalf("missing error task: %v", found)
	}
	sched := m["Schedule"].(map[string]any)
	if !sched["Enabled"].(bool) || sched["Time"] != "03:00" || sched["Next"].(float64) <= 0 {
		t.Fatalf("unexpected schedule: %v", sched)
	}
	backups := m["Backups"].([]any)
	if len(backups) != 2 || backups[0].(map[string]any)["Name"] != "emby-20260102T000000.dump" ||
		backups[0].(map[string]any)["Size"].(float64) != 10 {
		t.Fatalf("unexpected backups: %v", backups)
	}
	errs := m["Errors"].([]any)
	if len(errs) == 0 || errs[0].(map[string]any)["Name"] != "失败任务" {
		t.Fatalf("unexpected errors: %v", errs)
	}
	if _, m = opsAdmin(t, a, "PUT", "/emby/admin/scan-control", `{"Paused":true}`); m == nil || !m["Paused"].(bool) {
		t.Fatalf("pause failed: %v", m)
	}
	if _, m = opsAdmin(t, a, "GET", "/emby/admin/tasks", ""); !m["Paused"].(bool) {
		t.Fatal("task center did not report paused scan")
	}
	opsAdmin(t, a, "PUT", "/emby/admin/scan-control", `{"Paused":false}`)
}

func TestAdminSiteSettings(t *testing.T) {
	a := testApp(t)
	w, m := opsAdmin(t, a, "GET", "/emby/admin/site", "")
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if m["ServerName"] != "woniu4k" {
		t.Fatalf("unexpected defaults: %v", m)
	}
	if _, ok := m["RegisterOpen"]; ok {
		t.Fatalf("registration switch should be removed: %v", m)
	}
	if _, ok := m["MemberCenter"]; ok {
		t.Fatalf("member center flag should be removed: %v", m)
	}
	if m["Version"] != "4.8.0.80" || m["DeviceLeaseSeconds"].(float64) != 180 {
		t.Fatalf("unexpected meta: %v", m)
	}
	for _, body := range []string{
		`{"ServerName":"  "}`,
		`{"ServerName":"bad\nname"}`,
		`{"ServerName":"<script>"}`,
		`{"Notice":"` + strings.Repeat("长", 1001) + `"}`,
	} {
		if w, _ = opsAdmin(t, a, "PUT", "/emby/admin/site", body); w.Code != 400 {
			t.Fatalf("body %q status=%d", body, w.Code)
		}
	}
	w, m = opsAdmin(t, a, "PUT", "/emby/admin/site", `{"ServerName":"我的影库","Notice":"今晚维护"}`)
	if w.Code != 200 || m["ServerName"] != "我的影库" || m["Notice"] != "今晚维护" {
		t.Fatalf("save failed: status=%d body=%s", w.Code, w.Body.String())
	}
	if a.displayName() != "我的影库" {
		t.Fatal("settings not applied")
	}
	if a.serverInfo()["Notice"] != "今晚维护" {
		t.Fatalf("public info missing notice: %v", a.serverInfo())
	}
	// Partial update keeps untouched fields.
	if w, _ = opsAdmin(t, a, "PUT", "/emby/admin/site", `{"Notice":""}`); w.Code != 200 {
		t.Fatalf("clear notice status=%d", w.Code)
	}
	if _, m = opsAdmin(t, a, "GET", "/emby/admin/site", ""); m["ServerName"] != "我的影库" || m["Notice"] != "" {
		t.Fatalf("partial update broke fields: %v", m)
	}
	if m["AllowAdminPlay"] != false {
		t.Fatalf("admin playback should default to disabled: %v", m)
	}
	if w, m = opsAdmin(t, a, "PUT", "/emby/admin/site", `{"AllowAdminPlay":true}`); w.Code != 200 || m["AllowAdminPlay"] != true {
		t.Fatalf("enable admin play failed: status=%d body=%s", w.Code, w.Body.String())
	}
	if !a.allowAdminPlay() {
		t.Fatal("AllowAdminPlay setting not applied")
	}
	if _, m = opsAdmin(t, a, "GET", "/emby/admin/site", ""); m["AllowAdminPlay"] != true {
		t.Fatalf("AllowAdminPlay not persisted: %v", m)
	}
	if w, m = opsAdmin(t, a, "PUT", "/emby/admin/site", `{"AllowAdminPlay":false}`); w.Code != 200 || m["AllowAdminPlay"] != false {
		t.Fatalf("disable admin play failed: status=%d body=%s", w.Code, w.Body.String())
	}
	if w, _ = opsAdmin(t, a, "DELETE", "/emby/admin/site", ""); w.Code != 405 {
		t.Fatalf("DELETE status=%d", w.Code)
	}
}
