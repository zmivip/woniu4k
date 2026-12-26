package main

import (
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

var playbackObservationID uint64

// Only fixed field names and enums enter logs. Never log raw request/response
// values, unknown field names, identities, paths, URLs or upstream errors.
type playbackFields struct {
	Known         []string `json:"known"`
	Unknown       int      `json:"unknown"`
	DirectPlay    string   `json:"enable_direct_play"`
	DirectStream  string   `json:"enable_direct_stream"`
	DeviceProfile bool     `json:"device_profile_present"`
}

func newPlaybackFields() playbackFields {
	return playbackFields{Known: []string{}, DirectPlay: "absent", DirectStream: "absent"}
}
func (f *playbackFields) add(key string, raw json.RawMessage) {
	key = strings.ToLower(key)
	switch key {
	case "userid", "mediasourceid", "enabledirectplay", "enabledirectstream", "api_key", "apikey", "api-key", "isplayback", "deviceprofile", "maxstreamingbitrate", "starttimeticks", "audiostreamindex", "subtitlestreamindex", "livestreamid", "autoopenlivestream":
		f.Known = append(f.Known, key)
	default:
		f.Unknown++
	}
	if key == "deviceprofile" {
		f.DeviceProfile = true
	}
	if key == "enabledirectplay" || key == "enabledirectstream" {
		value := "invalid"
		var b bool
		var s string
		if json.Unmarshal(raw, &b) == nil && string(raw) != "null" {
			if b {
				value = "true"
			} else {
				value = "false"
			}
		} else if json.Unmarshal(raw, &s) == nil && (s == "true" || s == "false") {
			value = s
		}
		if key == "enabledirectplay" {
			f.DirectPlay = value
		} else {
			f.DirectStream = value
		}
	}
}

type playbackObservation struct {
	ID        uint64         `json:"request_id"`
	Method    string         `json:"method"`
	Item      string         `json:"item_id"`
	Outcome   string         `json:"outcome"`
	Reason    string         `json:"reason"`
	Query     playbackFields `json:"query_fields"`
	Body      playbackFields `json:"body_fields"`
	BodyState string         `json:"body_state"`
	Container string         `json:"response_container"`
	Tracks    int            `json:"response_tracks"`
	Sources   int            `json:"response_sources"`
	ElapsedMS int64          `json:"elapsed_ms"`
}

func observePlayback(r *http.Request, item string) *playbackObservation {
	o := &playbackObservation{ID: atomic.AddUint64(&playbackObservationID, 1), Method: r.Method, Item: item, Outcome: "fallback", Reason: "request_ineligible", Query: newPlaybackFields(), Body: newPlaybackFields(), BodyState: "unread", Container: "unobserved", Tracks: -1, Sources: -1}
	for k, values := range r.URL.Query() {
		raw := json.RawMessage(`null`)
		if len(values) == 1 {
			raw, _ = json.Marshal(values[0])
		}
		o.Query.add(k, raw)
	}
	return o
}
func (o *playbackObservation) emit(start time.Time) {
	sort.Strings(o.Query.Known)
	sort.Strings(o.Body.Known)
	o.ElapsedMS = time.Since(start).Milliseconds()
	data, _ := json.Marshal(o)
	log.Printf("playback_info %s", data)
}
func (o *playbackObservation) response(source map[string]json.RawMessage) {
	o.Outcome = "hit"
	o.Reason = "verified_metadata"
	o.Sources = 1
	var container string
	logErr("decode media source container", json.Unmarshal(source["Container"], &container))
	switch strings.ToLower(container) {
	case "mkv", "matroska":
		o.Container = "matroska"
	case "mp4", "mov", "m4v":
		o.Container = "mp4"
	case "ts", "mpegts":
		o.Container = "mpegts"
	case "webm":
		o.Container = "webm"
	case "avi":
		o.Container = "avi"
	default:
		o.Container = "other"
	}
	var streams []json.RawMessage
	if json.Unmarshal(source["MediaStreams"], &streams) == nil {
		o.Tracks = len(streams)
	}
}
