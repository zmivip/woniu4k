package main

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// Outbound webhooks mirror the Emby Webhooks plugin payload shape so EmbyHub
// (and other Emby webhook consumers) can receive item.added / playback.start /
// playback.stop events. Configure with WEBHOOK_URL (optional WEBHOOK_TOKEN).

type outboundWebhookState struct {
	once    sync.Once
	ch      chan []byte
	logMu   sync.Mutex
	lastLog time.Time
}

var outboundWebhooks outboundWebhookState

func webhookTarget() (string, string) {
	return strings.TrimSpace(os.Getenv("WEBHOOK_URL")), strings.TrimSpace(os.Getenv("WEBHOOK_TOKEN"))
}

func (s *outboundWebhookState) logThrottled(format string, args ...any) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	if time.Since(s.lastLog) < 30*time.Second {
		return
	}
	s.lastLog = time.Now()
	log.Printf(format, args...)
}

func (a *App) emitWebhook(event string, data M) {
	target, _ := webhookTarget()
	if target == "" {
		return
	}
	payload := M{"Event": event, "Server": M{"Id": a.serverID, "Name": a.displayName()}}
	for k, v := range data {
		payload[k] = v
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	outboundWebhooks.once.Do(func() {
		outboundWebhooks.ch = make(chan []byte, 256)
		go func() {
			client := &http.Client{Timeout: 8 * time.Second}
			for body := range outboundWebhooks.ch {
				url, token := webhookTarget()
				if url == "" {
					continue
				}
				req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
				if err != nil {
					continue
				}
				req.Header.Set("Content-Type", "application/json")
				if token != "" {
					req.Header.Set("X-Webhook-Token", token)
				}
				resp, err := client.Do(req)
				if err != nil {
					outboundWebhooks.logThrottled("outbound webhook failed: %v", err)
					continue
				}
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				closeQuietly(resp.Body)
				if resp.StatusCode >= 300 {
					outboundWebhooks.logThrottled("outbound webhook rejected: HTTP %d", resp.StatusCode)
				}
			}
		}()
	})
	select {
	case outboundWebhooks.ch <- raw:
	default:
		outboundWebhooks.logThrottled("outbound webhook queue full, dropping %s", event)
	}
}

func requestIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	peer := net.ParseIP(ip)
	if peer != nil && (peer.IsLoopback() || ip == "172.18.0.1") {
		parts := strings.Split(r.Header.Get("X-Forwarded-For"), ",")
		candidate := strings.TrimSpace(parts[len(parts)-1])
		if net.ParseIP(candidate) != nil {
			ip = candidate
		}
	}
	return ip
}

func (a *App) requestSession(r *http.Request, u User) M {
	deviceName := field(r, "Device")
	if deviceName == "" {
		deviceName = r.Header.Get("X-Emby-Device-Name")
	}
	if deviceName == "" {
		deviceName = u.Device
	}
	client := field(r, "Client")
	if client == "" {
		client = r.Header.Get("X-Emby-Client")
	}
	if client == "" {
		client = r.UserAgent()
	}
	return M{
		"Id":             sessionID(u.ID, u.Device),
		"UserId":         u.ID,
		"UserName":       u.Name,
		"DeviceId":       u.Device,
		"DeviceName":     deviceName,
		"Client":         client,
		"RemoteEndPoint": requestIP(r),
	}
}

func (a *App) emitPlaybackStart(r *http.Request, u User, x Item, deviceName, client, ip string) {
	if url, _ := webhookTarget(); url == "" {
		return
	}
	item := a.nowPlayingItem(x)
	session := M{
		"Id":             sessionID(u.ID, u.Device),
		"UserId":         u.ID,
		"UserName":       u.Name,
		"DeviceId":       u.Device,
		"DeviceName":     deviceName,
		"Client":         client,
		"RemoteEndPoint": ip,
		"NowPlayingItem": item,
		"PlayState":      M{"PositionTicks": 0, "CanSeek": true, "IsPaused": false},
	}
	a.emitWebhook("PlaybackStart", M{
		"User":           M{"Id": u.ID, "Name": u.Name},
		"Item":           item,
		"Session":        session,
		"RemoteEndPoint": ip,
	})
}

func (a *App) emitPlaybackStop(r *http.Request, u User, x Item) {
	if url, _ := webhookTarget(); url == "" {
		return
	}
	session := a.requestSession(r, u)
	if act, ok := a.playbackActivity(u.ID, u.Device, x.ID); ok {
		if act.Device != "" {
			session["DeviceName"] = act.Device
		}
		if act.Client != "" {
			session["Client"] = act.Client
		}
		if act.IP != "" {
			session["RemoteEndPoint"] = act.IP
		}
	}
	var pos int64
	if err := a.db.QueryRow("SELECT position FROM userdata WHERE user_id=? AND item=?", u.ID, x.ID).Scan(&pos); err != nil && !errors.Is(err, sql.ErrNoRows) {
		logErr("load playback position for webhook", err)
	}
	item := a.nowPlayingItem(x)
	session["NowPlayingItem"] = item
	session["PlayState"] = M{"PositionTicks": pos, "CanSeek": true, "IsPaused": false}
	a.emitWebhook("PlaybackStop", M{
		"User":           M{"Id": u.ID, "Name": u.Name},
		"Item":           item,
		"Session":        session,
		"RemoteEndPoint": session["RemoteEndPoint"],
	})
}

// emitPlaybackStopFor emits PlaybackStop without an incoming player request
// (used when EmbyHub stops a session via /Sessions/{id}/Playing/Stop).
func (a *App) emitPlaybackStopFor(uid, device, itemID, ip string) {
	if url, _ := webhookTarget(); url == "" {
		return
	}
	var uname string
	if err := a.db.QueryRow("SELECT name FROM users WHERE id=?", uid).Scan(&uname); err != nil && !errors.Is(err, sql.ErrNoRows) {
		logErr("load user name for webhook", err)
	}
	if uname == "" {
		uname = "已删除用户"
	}
	x, err := a.item(itemID)
	if err != nil {
		return
	}
	deviceName := device
	client := "woniu4k"
	if act, ok := a.playbackActivity(uid, device, itemID); ok {
		if act.Device != "" {
			deviceName = act.Device
		}
		if act.Client != "" {
			client = act.Client
		}
		if ip == "" {
			ip = act.IP
		}
	}
	var pos int64
	if err := a.db.QueryRow("SELECT position FROM userdata WHERE user_id=? AND item=?", uid, itemID).Scan(&pos); err != nil && !errors.Is(err, sql.ErrNoRows) {
		logErr("load playback position for webhook", err)
	}
	item := a.nowPlayingItem(x)
	session := M{
		"Id":             sessionID(uid, device),
		"UserId":         uid,
		"UserName":       uname,
		"DeviceId":       device,
		"DeviceName":     deviceName,
		"Client":         client,
		"RemoteEndPoint": ip,
		"NowPlayingItem": item,
		"PlayState":      M{"PositionTicks": pos, "CanSeek": true, "IsPaused": false},
	}
	a.emitWebhook("PlaybackStop", M{
		"User":           M{"Id": uid, "Name": uname},
		"Item":           item,
		"Session":        session,
		"RemoteEndPoint": ip,
	})
}

func (a *App) emitLibraryChanged(libID, libName string, itemIDs []string) {
	if len(itemIDs) == 0 {
		return
	}
	if url, _ := webhookTarget(); url == "" {
		return
	}
	a.emitWebhook("LibraryChanged", M{
		"ItemsAdded": itemIDs,
		"Library":    M{"Id": libID, "Name": libName},
	})
}
