package main

import (
	"math"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// processStartedAt is used for the uptime shown on the ops console.
var processStartedAt = time.Now()

// opsBackupDir matches backup()'s output directory; a variable so tests can
// point it at a temporary directory.
var opsBackupDir = "/app/backups"

type opsCPU struct {
	total, idle, proc uint64
}

type opsState struct {
	mu       sync.Mutex
	cpuPrev  opsCPU
	cpuReady bool
	cpuPct   float64
	procPct  float64
	cpuAt    time.Time
}

func pctClamp(v float64) float64 {
	if v < 0 || math.IsNaN(v) {
		return 0
	}
	if v > 100 {
		return 100
	}
	return math.Round(v*10) / 10
}

func readCPUSample() (opsCPU, bool) {
	raw, err := os.ReadFile("/proc/stat")
	if err != nil {
		return opsCPU{}, false
	}
	line, _, _ := strings.Cut(string(raw), "\n")
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return opsCPU{}, false
	}
	var total, idle uint64
	for i := 1; i < len(f) && i <= 8; i++ {
		v, e := strconv.ParseUint(f[i], 10, 64)
		if e != nil {
			return opsCPU{}, false
		}
		total += v
		if i == 4 || i == 5 {
			idle += v
		}
	}
	s := opsCPU{total: total, idle: idle}
	if rawProc, err := os.ReadFile("/proc/self/stat"); err == nil {
		txt := string(rawProc)
		if idx := strings.LastIndex(txt, ")"); idx >= 0 {
			rest := strings.Fields(txt[idx+1:])
			if len(rest) > 12 {
				u, _ := strconv.ParseUint(rest[11], 10, 64)
				k, _ := strconv.ParseUint(rest[12], 10, 64)
				s.proc = u + k
			}
		}
	}
	return s, true
}

func cpuDelta(prev, cur opsCPU, dt float64) float64 {
	if cur.total > prev.total {
		var idle float64
		if cur.idle > prev.idle {
			idle = float64(cur.idle - prev.idle)
		}
		return pctClamp((1 - idle/float64(cur.total-prev.total)) * 100)
	}
	return 0
}

func procDelta(prev, cur uint64, dt float64) float64 {
	if cur > prev && dt > 0 {
		v := float64(cur-prev) / 100 / dt * 100
		max := 100 * float64(runtime.NumCPU())
		if v > max {
			v = max
		}
		return math.Round(v*10) / 10
	}
	return 0
}

// opsCPUSnapshot returns system-wide and process CPU usage percentages. The
// first call samples twice so the initial paint is meaningful; later calls
// reuse the cached value when polled faster than every 150ms.
func (a *App) opsCPUSnapshot() (float64, float64) {
	start := time.Now()
	first, ok := readCPUSample()
	if !ok {
		return 0, 0
	}
	a.ops.mu.Lock()
	if !a.ops.cpuReady {
		a.ops.mu.Unlock()
		time.Sleep(120 * time.Millisecond)
		second, ok2 := readCPUSample()
		if !ok2 {
			return 0, 0
		}
		now := time.Now()
		dt := now.Sub(start).Seconds()
		cpu := cpuDelta(first, second, dt)
		proc := procDelta(first.proc, second.proc, dt)
		a.ops.mu.Lock()
		a.ops.cpuPrev, a.ops.cpuReady, a.ops.cpuAt = second, true, now
		a.ops.cpuPct, a.ops.procPct = cpu, proc
		a.ops.mu.Unlock()
		return cpu, proc
	}
	now := time.Now()
	if now.Sub(a.ops.cpuAt) < 150*time.Millisecond {
		cpu, proc := a.ops.cpuPct, a.ops.procPct
		a.ops.mu.Unlock()
		return cpu, proc
	}
	dt := now.Sub(a.ops.cpuAt).Seconds()
	prev := a.ops.cpuPrev
	if first.total > prev.total {
		a.ops.cpuPct = cpuDelta(prev, first, dt)
	}
	if first.proc > prev.proc {
		a.ops.procPct = procDelta(prev.proc, first.proc, dt)
	}
	a.ops.cpuPrev, a.ops.cpuAt = first, now
	cpu, proc := a.ops.cpuPct, a.ops.procPct
	a.ops.mu.Unlock()
	return cpu, proc
}

func readMemInfo() (total, avail uint64, ok bool) {
	raw, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, false
	}
	var totalKB, availKB, freeKB, buffersKB, cachedKB uint64
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, e := strconv.ParseUint(f[1], 10, 64)
		if e != nil {
			continue
		}
		switch f[0] {
		case "MemTotal:":
			totalKB = v
		case "MemAvailable:":
			availKB = v
		case "MemFree:":
			freeKB = v
		case "Buffers:":
			buffersKB = v
		case "Cached:":
			cachedKB = v
		}
	}
	if totalKB == 0 {
		return 0, 0, false
	}
	if availKB == 0 {
		availKB = freeKB + buffersKB + cachedKB
	}
	if availKB > totalKB {
		availKB = totalKB
	}
	return totalKB * 1024, availKB * 1024, true
}

func readProcessRSS() uint64 {
	raw, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	f := strings.Fields(string(raw))
	if len(f) < 2 {
		return 0
	}
	pages, e := strconv.ParseUint(f[1], 10, 64)
	if e != nil {
		return 0
	}
	return pages * uint64(os.Getpagesize())
}

func diskUsage(path string) (total, free, used uint64, ok bool) {
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, 0, 0, false
	}
	total = fs.Blocks * uint64(fs.Bsize)
	free = fs.Bavail * uint64(fs.Bsize)
	if free > total {
		free = total
	}
	used = total - free
	return total, free, used, true
}

func readLoadAvg() []float64 {
	raw, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return []float64{}
	}
	f := strings.Fields(string(raw))
	if len(f) < 3 {
		return []float64{}
	}
	out := make([]float64, 0, 3)
	for i := 0; i < 3; i++ {
		v, e := strconv.ParseFloat(f[i], 64)
		if e != nil {
			return []float64{}
		}
		out = append(out, math.Round(v*100)/100)
	}
	return out
}

func (a *App) scanPaused() bool {
	a.scanControlMu.Lock()
	defer a.scanControlMu.Unlock()
	return a.scanResume != nil
}

func (a *App) opsActivitySummary() M {
	a.activity.mu.Lock()
	defer a.activity.mu.Unlock()
	online := map[string]bool{}
	runningScans, waitingScans, probeRun, probeWait, errors := 0, 0, 0, 0, 0
	for _, v := range a.activity.entries {
		if v.Hidden {
			continue
		}
		switch v.Category {
		case "playback":
			if v.State == "requested" && time.Since(v.Updated) < 90*time.Second {
				online[v.UserID+":"+v.DeviceKey] = true
			}
		case "probe":
			if v.State == "running" {
				probeRun++
			} else if v.State == "waiting" {
				probeWait++
			}
		case "scan", "update":
			switch v.State {
			case "running", "indexing", "cleaning", "counting":
				runningScans++
			case "waiting":
				waitingScans++
			}
		}
		if v.State == "error" {
			errors++
		}
	}
	return M{
		"OnlinePlayback": len(online),
		"RunningScans":   runningScans,
		"WaitingScans":   waitingScans,
		"ProbeRunning":   probeRun,
		"ProbeWaiting":   probeWait,
		"Errors":         errors,
	}
}

func (a *App) opsRecentErrors(limit int) []M {
	a.activity.mu.Lock()
	defer a.activity.mu.Unlock()
	out := []M{}
	for i := len(a.activity.entries) - 1; i >= 0 && len(out) < limit; i-- {
		v := a.activity.entries[i]
		if v.Hidden || (v.Category != "error" && v.State != "error") {
			continue
		}
		out = append(out, M{
			"Name": v.Name, "Error": v.Error, "Current": v.Current,
			"IP": v.IP, "Client": v.Client, "Started": v.Started.Unix(),
			"State": v.State,
		})
	}
	return out
}

func (a *App) opsSystemStatus(r *http.Request) M {
	cpuPct, procPct := a.opsCPUSnapshot()
	memTotal, memAvail, memOK := readMemInfo()
	var memUsed uint64
	memPct := 0.0
	if memOK && memTotal > 0 {
		memUsed = memTotal - memAvail
		memPct = pctClamp(float64(memUsed) / float64(memTotal) * 100)
	}
	diskPath := "/app"
	var dTotal, dFree, dUsed uint64
	dOK := false
	for _, p := range []string{"/app", "/app/data", "/"} {
		if dTotal, dFree, dUsed, dOK = diskUsage(p); dOK {
			diskPath = p
			break
		}
	}
	diskPct := 0.0
	if dOK && dTotal > 0 {
		diskPct = pctClamp(float64(dUsed) / float64(dTotal) * 100)
	}
	dbStart := time.Now()
	var one int
	dbErr := a.db.QueryRow("SELECT 1").Scan(&one)
	dbLatency := float64(time.Since(dbStart).Microseconds()) / 1000
	var dbSize int64
	if dbErr == nil {
		a.db.QueryRow("SELECT pg_database_size(current_database())").Scan(&dbSize)
	}
	dbStatus, dbError := "ok", ""
	if dbErr != nil {
		dbStatus, dbError = "error", dbErr.Error()
	} else if dbLatency > 250 {
		dbStatus = "degraded"
	}
	var items, users, libs int
	if dbErr == nil {
		a.db.QueryRow("SELECT count(*) FROM items").Scan(&items)
		a.db.QueryRow("SELECT count(*) FROM users").Scan(&users)
		a.db.QueryRow("SELECT count(*) FROM libraries").Scan(&libs)
	}
	memberEnabled := a.member != nil
	memberCached := 0
	if a.member != nil {
		a.member.statusMu.Lock()
		memberCached = len(a.member.statusCache)
		a.member.statusMu.Unlock()
	}
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	uptime := time.Since(processStartedAt)
	return M{
		"Service": M{
			"UptimeSeconds": int64(uptime.Seconds()), "StartedAt": processStartedAt.Unix(),
			"Goroutines": runtime.NumGoroutine(), "GoVersion": runtime.Version(),
			"NumCPU": runtime.NumCPU(), "PID": os.Getpid(),
			"HeapAllocBytes": ms.HeapAlloc, "HeapSysBytes": ms.HeapSys,
			"SysBytes": ms.Sys, "GCCount": ms.NumGC,
			"ProcessRSSBytes": readProcessRSS(),
		},
		"CPU": M{
			"Percent": cpuPct, "ProcessPercent": procPct,
			"Cores": runtime.NumCPU(), "Load": readLoadAvg(),
		},
		"Memory": M{
			"TotalBytes": memTotal, "UsedBytes": memUsed, "AvailableBytes": memAvail,
			"Percent": memPct, "ProcessRSSBytes": readProcessRSS(),
		},
		"Disk": M{
			"Path": diskPath, "TotalBytes": dTotal, "UsedBytes": dUsed,
			"FreeBytes": dFree, "Percent": diskPct, "Available": dOK,
		},
		"Database": M{
			"Status": dbStatus, "LatencyMs": math.Round(dbLatency*100) / 100,
			"SizeBytes": dbSize, "Error": dbError,
		},
		"Counts":     M{"Items": items, "Users": users, "Libraries": libs},
		"Playback":   a.playbackStatus(r.Context()),
		"Member":     M{"Enabled": memberEnabled, "CachedStatuses": memberCached},
		"Activity":   a.opsActivitySummary(),
		"ScanPaused": a.scanPaused(),
		"Site": M{
			"ServerName": a.displayName(), "Notice": a.siteNotice(),
			"PublicURL": os.Getenv("PUBLIC_URL"),
		},
		"ServerTime": time.Now().Unix(),
	}
}

func (a *App) opsPlaybackCenter() M {
	now := time.Now().Unix()
	const lease = int64(180)
	sessions := []M{}
	usersPlaying := map[string]bool{}
	rows, e := a.db.Query(`SELECT p.user_id, COALESCE(u.name,''), p.device, p.item, COALESCE(i.name,''), COALESCE(i.kind,''), p.updated, COALESCE(d.position,0), COALESCE(d.played,0)
		FROM plays p
		LEFT JOIN users u ON u.id=p.user_id
		LEFT JOIN items i ON i.id=p.item
		LEFT JOIN userdata d ON d.user_id=p.user_id AND d.item=p.item
		WHERE p.updated>? ORDER BY p.updated DESC LIMIT 50`, now-lease)
	if e == nil {
		defer rows.Close()
		for rows.Next() {
			var uid, uname, dev, item, name, kind string
			var updated, pos, played int64
			if rows.Scan(&uid, &uname, &dev, &item, &name, &kind, &updated, &pos, &played) != nil {
				continue
			}
			idle := now - updated
			if idle < 0 {
				idle = 0
			}
			state := "idle"
			if idle <= 90 {
				state = "playing"
			}
			if uname == "" {
				uname = "已删除用户"
			}
			if name == "" {
				name = "未知媒体"
			}
			usersPlaying[uid] = true
			sessions = append(sessions, M{
				"UserId": uid, "UserName": uname, "Device": dev,
				"ItemId": item, "ItemName": name, "Kind": kind,
				"Position": pos, "Played": played != 0,
				"Updated": updated, "IdleSeconds": idle,
				"LeaseRemaining": lease - idle, "State": state,
			})
		}
	}
	recent := []M{}
	rows2, e := a.db.Query(`SELECT r.user_id, COALESCE(u.name,''), r.item, COALESCE(i.name,''), COALESCE(i.kind,''), r.updated, COALESCE(d.position,0), COALESCE(d.played,0)
		FROM resume_activity r
		LEFT JOIN users u ON u.id=r.user_id
		LEFT JOIN items i ON i.id=r.item
		LEFT JOIN userdata d ON d.user_id=r.user_id AND d.item=r.item
		ORDER BY r.updated DESC LIMIT 24`)
	if e == nil {
		defer rows2.Close()
		for rows2.Next() {
			var uid, uname, item, name, kind string
			var updated, pos, played int64
			if rows2.Scan(&uid, &uname, &item, &name, &kind, &updated, &pos, &played) != nil {
				continue
			}
			// resume_activity.updated is written as Unix nanoseconds; normalise
			// to seconds so the UI can mix it with other timestamps.
			if updated > 1e15 {
				updated /= 1e9
			}
			if uname == "" {
				uname = "已删除用户"
			}
			if name == "" {
				name = "未知媒体"
			}
			recent = append(recent, M{
				"UserId": uid, "UserName": uname, "ItemId": item, "ItemName": name,
				"Kind": kind, "Position": pos, "Played": played != 0, "Updated": updated,
			})
		}
	}
	var resumeCount, watchedCount, inProgressCount int64
	a.db.QueryRow("SELECT count(*) FROM resume_activity").Scan(&resumeCount)
	a.db.QueryRow("SELECT count(*) FROM userdata WHERE played=1").Scan(&watchedCount)
	a.db.QueryRow("SELECT count(*) FROM userdata WHERE position>0 AND played=0").Scan(&inProgressCount)
	return M{
		"LeaseSeconds": lease,
		"Sessions":     sessions,
		"Recent":       recent,
		"Summary": M{
			"ActiveSessions": len(sessions), "UsersPlaying": len(usersPlaying),
			"ResumeCount": resumeCount, "WatchedCount": watchedCount,
			"InProgressCount": inProgressCount,
		},
		"Errors":     a.opsRecentErrors(12),
		"ServerTime": now,
	}
}

func taskPercent(v *activityEntry) int {
	switch v.State {
	case "complete":
		return 100
	case "cleaning":
		return 97
	case "indexing":
		return 90
	}
	if v.Total > 0 {
		p := int(int64(v.Done) * 85 / int64(v.Total))
		if p > 85 {
			p = 85
		}
		return p
	}
	return 0
}

var taskStateText = map[string]string{
	"waiting": "等待中", "running": "处理中", "indexing": "索引元数据", "cleaning": "清理索引",
	"counting": "统计媒体数量", "paused": "已暂停", "complete": "已完成", "error": "失败",
	"cancelled": "已取消", "requested": "请求播放", "login": "登录成功",
}

func (a *App) opsBackups() []M {
	out := []M{}
	files, _ := filepath.Glob(filepath.Join(opsBackupDir, "emby-*.dump"))
	sort.Sort(sort.Reverse(sort.StringSlice(files)))
	for i, f := range files {
		if i >= 14 {
			break
		}
		st, err := os.Stat(f)
		if err != nil {
			continue
		}
		out = append(out, M{"Name": filepath.Base(f), "Size": st.Size(), "Modified": st.ModTime().Unix()})
	}
	return out
}

func (a *App) opsTaskCenter() M {
	now := time.Now()
	tasks := []M{}
	counts := map[string]int{"running": 0, "waiting": 0, "paused": 0, "complete": 0, "error": 0}
	a.activity.mu.Lock()
	for i := len(a.activity.entries) - 1; i >= 0 && len(tasks) < 80; i-- {
		v := a.activity.entries[i]
		if v.Hidden {
			continue
		}
		switch v.Category {
		case "playback", "login", "proxy", "redirect", "warning":
			continue
		}
		switch v.State {
		case "running", "indexing", "cleaning", "counting":
			counts["running"]++
		case "waiting":
			counts["waiting"]++
		case "paused":
			counts["paused"]++
		case "complete":
			counts["complete"]++
		case "error":
			counts["error"]++
		}
		text := taskStateText[v.State]
		if text == "" {
			text = v.State
		}
		tasks = append(tasks, M{
			"ID": v.ID, "Category": v.Category, "Name": v.Name, "ItemID": v.ItemID,
			"State": v.State, "StateText": text, "Current": v.Current, "Error": v.Error,
			"Total": v.Total, "Done": v.Done, "Percent": taskPercent(v),
			"Started": v.Started.Unix(), "Updated": v.Updated.Unix(),
			"Elapsed": int64(v.Updated.Sub(v.Started).Seconds()),
		})
	}
	a.activity.mu.Unlock()
	a.libraryConfig.Lock()
	sched := a.getScanSchedule()
	a.libraryConfig.Unlock()
	return M{
		"Tasks":  tasks,
		"Counts": counts, "Paused": a.scanPaused(),
		"Schedule": M{
			"Enabled": sched.Enabled, "Frequency": sched.Frequency, "Time": sched.Time,
			"Weekday": sched.Weekday, "Minutes": sched.Minutes, "Next": sched.Next,
		},
		"Backups": a.opsBackups(), "BackupDir": opsBackupDir,
		"Errors":     a.opsRecentErrors(20),
		"Retention":  "最近 1000 条任务，服务重启清空",
		"ServerTime": now.Unix(),
	}
}

func (a *App) siteNotice() string {
	var v string
	a.db.QueryRow("SELECT v FROM settings WHERE k='site_notice'").Scan(&v)
	return v
}

// validSiteName validates the display name shared by the site and enhancement
// settings endpoints.
func validSiteName(raw string) (string, bool) {
	name := strings.TrimSpace(raw)
	if name == "" || len(name) > 128 || strings.ContainsAny(name, "\r\n\x00<>") {
		return "", false
	}
	return name, true
}

func (a *App) opsSiteSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		respond(w, M{
			"ServerName":         a.displayName(),
			"Notice":             a.siteNotice(),
			"RegisterOpen":       a.registrationOpen(),
			"MemberCenter":       a.member != nil,
			"RegisterEnv":        !envOff("MEMBER_REGISTER"),
			"PlaybackRewrite":    a.playFront != nil,
			"PublicURL":          os.Getenv("PUBLIC_URL"),
			"DeviceLeaseSeconds": 180,
			"DataDir":            mediaInfoRoot(),
			"BackupDir":          opsBackupDir,
			"Version":            "4.8.0.80",
			"ServerId":           a.serverID,
		})
	case http.MethodPut:
		var b struct {
			ServerName   *string
			Notice       *string
			RegisterOpen *bool
		}
		if !body(w, r, &b) {
			return
		}
		if b.ServerName != nil {
			name, ok := validSiteName(*b.ServerName)
			if !ok {
				fail(w, 400, "站点名称需为 1–128 个字符，且不能包含换行或尖括号")
				return
			}
			b.ServerName = &name
		}
		if b.Notice != nil {
			n := strings.TrimSpace(*b.Notice)
			if len([]rune(n)) > 1000 || strings.ContainsRune(n, 0) {
				fail(w, 400, "站点公告不能超过 1000 个字符")
				return
			}
			b.Notice = &n
		}
		tx, e := a.db.Begin()
		if e != nil {
			fail(w, 500, "数据库繁忙")
			return
		}
		defer tx.Rollback()
		if b.ServerName != nil {
			if _, e = tx.Exec("INSERT INTO settings(k,v) VALUES('server_name',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", *b.ServerName); e != nil {
				fail(w, 500, "保存失败")
				return
			}
		}
		if b.Notice != nil {
			if _, e = tx.Exec("INSERT INTO settings(k,v) VALUES('site_notice',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", *b.Notice); e != nil {
				fail(w, 500, "保存失败")
				return
			}
		}
		if b.RegisterOpen != nil {
			v := "0"
			if *b.RegisterOpen {
				v = "1"
			}
			if _, e = tx.Exec("INSERT INTO settings(k,v) VALUES('member_register_open',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", v); e != nil {
				fail(w, 500, "保存失败")
				return
			}
		}
		if e = tx.Commit(); e != nil {
			fail(w, 500, "保存失败")
			return
		}
		respond(w, M{
			"ok": true, "ServerName": a.displayName(), "Notice": a.siteNotice(),
			"RegisterOpen": a.registrationOpen(),
		})
	default:
		fail(w, 405, "GET or PUT required")
	}
}

func (a *App) adminOps(w http.ResponseWriter, r *http.Request, p string) {
	switch p {
	case "/admin/system":
		if r.Method != "GET" {
			fail(w, 405, "GET required")
			return
		}
		respond(w, a.opsSystemStatus(r))
	case "/admin/playback":
		if r.Method != "GET" {
			fail(w, 405, "GET required")
			return
		}
		respond(w, a.opsPlaybackCenter())
	case "/admin/tasks":
		if r.Method != "GET" {
			fail(w, 405, "GET required")
			return
		}
		respond(w, a.opsTaskCenter())
	case "/admin/site":
		a.opsSiteSettings(w, r)
	default:
		fail(w, 404, "not found")
	}
}
