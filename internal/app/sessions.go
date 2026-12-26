package app

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
)

const sessionLeaseSeconds = int64(180)

// sessionID derives a stable Emby-style session id from the plays lease key
// (user_id, device), so /Sessions/{id}/Playing/Stop can map back to the row.
func sessionID(userID, device string) string {
	return digest("session|" + userID + "|" + device)[:32]
}

func ticksValue(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	case json.Number:
		i, _ := n.Int64()
		return i
	}
	return 0
}

// nowPlayingItem builds the lightweight Item DTO carried in /Sessions and
// webhook payloads (Id/Name/Type/MediaType/SeriesName/RunTimeTicks...).
func (a *App) nowPlayingItem(x Item) M {
	m := M{
		"Id": x.ID, "ServerId": a.serverID, "ParentId": x.Parent,
		"Name": x.Name, "SortName": x.Name, "Type": x.Kind,
		"MediaType": "Video", "IsFolder": x.Kind == "Series" || x.Kind == "Season",
		"Overview": x.Overview, "ProductionYear": x.Year,
		"Path": x.Path, "LocationType": "FileSystem",
	}
	if x.Kind == "Episode" {
		m["IndexNumber"] = x.Episode
		m["ParentIndexNumber"] = x.Season
		parent, err := a.item(x.Parent)
		if err == nil && parent.Kind == "Season" {
			m["SeasonId"] = parent.ID
			m["SeasonName"] = parent.Name
			parent, err = a.item(parent.Parent)
		}
		if err == nil && parent.Kind == "Series" {
			m["SeriesId"] = parent.ID
			m["SeriesName"] = parent.Name
		}
	}
	ticks := ticksValue(a.cachedMedia(x)["RunTimeTicks"])
	if ticks <= 0 {
		n := a.metadata(x)
		if n.Runtime > 0 {
			ticks = int64(n.Runtime * 60 * 1e7)
		}
		for _, v := range n.Streams.Video {
			if v.Duration > 0 {
				ticks = int64(v.Duration * 1e7)
				break
			}
		}
	}
	if ticks > 0 {
		m["RunTimeTicks"] = ticks
	}
	return m
}

// playbackActivity returns the newest in-memory playback activity entry for a
// session, providing client name, device label and remote IP not stored in plays.
func (a *App) playbackActivity(uid, device, item string) (activityEntry, bool) {
	a.activity.mu.Lock()
	defer a.activity.mu.Unlock()
	var best activityEntry
	found := false
	for i := len(a.activity.entries) - 1; i >= 0; i-- {
		v := a.activity.entries[i]
		if v.Category != "playback" || v.Hidden {
			continue
		}
		if v.UserID != uid || v.DeviceKey != device {
			continue
		}
		if item != "" && v.ItemID != item {
			continue
		}
		if !found || v.Updated.After(best.Updated) {
			best = *v
			found = true
		}
	}
	return best, found
}

func (a *App) sessionsFor(u User) []M {
	out := []M{}
	now := time.Now().Unix()
	rows, err := a.db.Query(`SELECT p.user_id, COALESCE(u.name,''), p.device, p.item, p.updated, COALESCE(d.position,0)
		FROM plays p
		LEFT JOIN users u ON u.id=p.user_id
		LEFT JOIN userdata d ON d.user_id=p.user_id AND d.item=p.item
		WHERE p.updated>? ORDER BY p.updated DESC LIMIT 50`, now-sessionLeaseSeconds)
	if err != nil {
		return out
	}
	defer closeQuietly(rows)
	for rows.Next() {
		var uid, uname, dev, itemID string
		var updated, pos int64
		if rows.Scan(&uid, &uname, &dev, &itemID, &updated, &pos) != nil {
			continue
		}
		if !u.API && !u.Admin && uid != u.ID {
			continue
		}
		if uname == "" {
			uname = "已删除用户"
		}
		x, err := a.item(itemID)
		if err != nil {
			continue
		}
		deviceName := dev
		client := "woniu4k"
		ip := ""
		if act, ok := a.playbackActivity(uid, dev, itemID); ok {
			if act.Device != "" {
				deviceName = act.Device
			}
			if act.Client != "" {
				client = act.Client
			}
			if act.IP != "" {
				ip = act.IP
			}
			if act.PositionTicks > pos {
				pos = act.PositionTicks
			}
		}
		if deviceName == "" {
			deviceName = dev
		}
		out = append(out, M{
			"Id":                    sessionID(uid, dev),
			"ServerId":              a.serverID,
			"UserId":                uid,
			"UserName":              uname,
			"DeviceId":              dev,
			"DeviceName":            deviceName,
			"Client":                client,
			"ApplicationVersion":    "",
			"RemoteEndPoint":        ip,
			"NowPlayingItem":        a.nowPlayingItem(x),
			"PlayState":             M{"PositionTicks": pos, "CanSeek": true, "IsPaused": false, "IsMuted": false, "PlayMethod": "DirectPlay", "RepeatMode": "RepeatNone", "PlaybackOrder": "Default"},
			"LastActivityDate":      time.Unix(updated, 0).UTC().Format(time.RFC3339Nano),
			"IsActive":              true,
			"SupportsRemoteControl": true,
			"SupportsMediaControl":  true,
			"PlayableMediaTypes":    []string{"Video"},
			"AdditionalUsers":       []M{},
		})
	}
	return out
}

func (a *App) sessionRow(sid string) (uid, dev, itemID string, ok bool) {
	now := time.Now().Unix()
	rows, err := a.db.Query("SELECT user_id, device, item FROM plays WHERE updated>?", now-sessionLeaseSeconds)
	if err != nil {
		return
	}
	defer closeQuietly(rows)
	for rows.Next() {
		var u, d, it string
		if rows.Scan(&u, &d, &it) != nil {
			continue
		}
		if sessionID(u, d) == sid {
			return u, d, it, true
		}
	}
	return
}

func (a *App) stopActivityBySession(uid, device, item string) {
	a.activity.mu.Lock()
	defer a.activity.mu.Unlock()
	for _, v := range a.activity.entries {
		if v.Category == "playback" && v.UserID == uid && v.DeviceKey == device && v.ItemID == item && v.State == "requested" {
			v.State = "complete"
			v.Updated = time.Now()
		}
	}
}

func (a *App) dropSession(uid, device, itemID string) {
	a.logExec("delete plays for dropped session", "DELETE FROM plays WHERE user_id=? AND device=?", uid, device)
	a.stopActivityBySession(uid, device, itemID)
	a.emitPlaybackStopFor(uid, device, itemID, "")
}

// sessionStop handles POST /Sessions/{id}/Playing/Stop.
func (a *App) sessionStop(w http.ResponseWriter, r *http.Request, u User, sid string) {
	if r.Method != "POST" && r.Method != "DELETE" {
		fail(w, 405, "POST required")
		return
	}
	uid, dev, itemID, ok := a.sessionRow(sid)
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if !u.Admin && !u.apiScope("user") && u.ID != uid {
		fail(w, 403, "无权限")
		return
	}
	a.dropSession(uid, dev, itemID)
	w.WriteHeader(http.StatusNoContent)
}

// sessionCommand handles POST /Sessions/{id}/Command (DisplayMessage and Stop).
func (a *App) sessionCommand(w http.ResponseWriter, r *http.Request, u User, sid string) {
	if r.Method != "POST" {
		fail(w, 405, "POST required")
		return
	}
	var b struct {
		Name      string
		Arguments M
	}
	logErr("decode session command body", json.NewDecoder(io.LimitReader(r.Body, 64<<10)).Decode(&b))
	if uid, dev, itemID, ok := a.sessionRow(sid); ok {
		if u.Admin || u.apiScope("user") || u.ID == uid {
			if strings.EqualFold(strings.TrimSpace(b.Name), "Stop") {
				a.dropSession(uid, dev, itemID)
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
