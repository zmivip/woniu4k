package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type frontIdentity struct {
	Id, Name string
	Policy   struct{ IsDisabled bool }
}

// Never cache authorization: both stream lookups and fast PlaybackInfo resolve
// the actual token, rather than a client supplied UserId.
func resolveFrontIdentity(client *http.Client, upstream string, r *http.Request) (frontIdentity, error) {
	var user frontIdentity
	if tokenOf(r) == "" {
		return user, fmt.Errorf("member identity required")
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, strings.TrimRight(upstream, "/")+"/_identity", nil)
	if err != nil {
		return user, err
	}
	req.Header.Set("X-Emby-Token", tokenOf(r))
	resp, err := client.Do(req)
	if err != nil {
		return user, err
	}
	defer closeQuietly(resp.Body)
	if resp.StatusCode != 200 || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&user) != nil || user.Policy.IsDisabled || !streamUserID.MatchString(user.Id) {
		return user, fmt.Errorf("member identity required")
	}
	return user, nil
}

var gyFastPlaybackPath = regexp.MustCompile(`(?i)^/Items/([0-9]+)/PlaybackInfo/?$`)

type gyVerifiedMedia struct {
	Code     string                     `json:"share_code"`
	FID      string                     `json:"share_fid"`
	Size     int64                      `json:"size"`
	Metadata map[string]json.RawMessage `json:"metadata"`
}

// Unknown playback parameters (including DeviceProfile, transcode preferences,
// bitrate limits and live controls) are delegated intact to Emby.
func gyDirectRequest(r *http.Request) (string, bool) {
	return gyDirectRequestObserved(r, nil)
}

func gyDirectRequestObserved(r *http.Request, observation *playbackObservation) (string, bool) {
	reason := func(value string) {
		if observation != nil {
			observation.Reason = value
		}
	}
	allowed := map[string]bool{"userid": true, "mediasourceid": true, "enabledirectplay": true, "enabledirectstream": true, "api_key": true, "apikey": true, "api-key": true, "isplayback": true}
	params := map[string]json.RawMessage{}
	for k, vs := range r.URL.Query() {
		k = strings.ToLower(k)
		if !allowed[k] || len(vs) != 1 {
			reason("query_unsupported_or_repeated")
			return "", false
		}
		raw, _ := json.Marshal(vs[0])
		params[k] = raw
	}
	if r.Body != nil {
		body, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
		if err != nil {
			reason("body_read_error")
			if observation != nil {
				observation.BodyState = "read_error"
			}
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
			return "", false
		}
		if len(body) > 1<<20 {
			reason("body_too_large")
			if observation != nil {
				observation.BodyState = "too_large"
			}
			r.Body = struct {
				io.Reader
				io.Closer
			}{io.MultiReader(bytes.NewReader(body), r.Body), r.Body}
			return "", false
		}
		if observation != nil {
			observation.BodyState = "empty"
		}
		closeQuietly(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if len(bytes.TrimSpace(body)) > 0 {
			var values map[string]json.RawMessage
			if json.Unmarshal(body, &values) != nil || values == nil {
				reason("body_invalid_json")
				if observation != nil {
					observation.BodyState = "invalid_json"
				}
				return "", false
			}
			if observation != nil {
				observation.BodyState = "object"
				for k, v := range values {
					observation.Body.add(k, v)
				}
			}
			for k, v := range values {
				k = strings.ToLower(k)
				if !allowed[k] {
					reason("body_unsupported_field")
					return "", false
				}
				if old, ok := params[k]; ok && !bytes.Equal(old, v) {
					reason("parameter_conflict")
					return "", false
				}
				params[k] = v
			}
		}
	}
	direct := false
	for _, k := range []string{"enabledirectplay", "enabledirectstream"} {
		if raw, ok := params[k]; ok {
			var value bool
			if json.Unmarshal(raw, &value) != nil {
				var text string
				if json.Unmarshal(raw, &text) != nil || (text != "true" && text != "false") {
					reason("direct_flag_invalid")
					return "", false
				}
				value = text == "true"
			}
			// An explicit denial is a client restriction; let Emby decide.
			if !value {
				reason("direct_explicit_false")
				return "", false
			}
			direct = true
		}
	}
	var source string
	if raw, ok := params["mediasourceid"]; ok && json.Unmarshal(raw, &source) != nil {
		reason("source_id_invalid")
		return "", false
	}
	if !direct {
		reason("direct_not_requested")
	}
	return source, direct
}

func gyFastPlayback(next http.Handler, client *http.Client, upstream, public string) http.Handler {
	return verifiedFastPlayback(next, client, upstream, public, nil)
}

func verifiedFastPlayback(next http.Handler, client *http.Client, upstream, public string, key []byte) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		match := gyFastPlaybackPath.FindStringSubmatch(r.URL.Path)
		if len(match) == 0 {
			next.ServeHTTP(w, r)
			return
		}
		observation := observePlayback(r, match[1])
		defer observation.emit(time.Now())
		if r.Method != "GET" && r.Method != "POST" {
			observation.Reason = "method_unsupported"
			next.ServeHTTP(w, r)
			return
		}
		selected, eligible := gyDirectRequestObserved(r, observation)
		if !eligible {
			next.ServeHTTP(w, r)
			return
		}
		dir := os.Getenv("GY_DIR")
		var gyVerified, p115Verified map[string]gyVerifiedMedia
		if data, err := os.ReadFile(filepath.Join(dir, "media-verified.json")); err == nil {
			logErr("decode gy media-verified", json.Unmarshal(data, &gyVerified))
		}
		episodes := make(map[string]gyEntry)
		if data, err := os.ReadFile(filepath.Join(dir, "episodes.json")); err == nil {
			logErr("decode gy episodes", json.Unmarshal(data, &episodes))
		}
		if episodes == nil {
			episodes = make(map[string]gyEntry)
		}
		if key != nil {
			file := os.Getenv("P115_VERIFIED_FILE")
			if file == "" {
				file = "state/p115-media-verified.json"
			}
			if data, err := os.ReadFile(file); err == nil {
				logErr("decode p115 media-verified", json.Unmarshal(data, &p115Verified))
			}
		}
		if len(gyVerified) == 0 && len(p115Verified) == 0 {
			observation.Reason = "verification_unavailable"
			next.ServeHTTP(w, r)
			return
		}
		user, err := resolveFrontIdentity(client, upstream, r)
		if err != nil || user.Name == "" {
			observation.Reason = "identity_denied"
			observation.Outcome = "error"
			logPlaybackError("", "", "", "front", match[1], "", 403, "identity_denied")
			http.Error(w, "member identity required", 403)
			return
		}
		observation.Reason = "metadata_request_error"
		req, err := http.NewRequestWithContext(r.Context(), "GET", strings.TrimRight(upstream, "/")+"/Users/"+user.Id+"/Items/"+match[1]+"?Fields=MediaSources", nil)
		if err != nil {
			observation.Outcome = "error"
			logPlaybackError(user.Id, user.Name, "", "front", match[1], "", 502, "metadata_request_error")
			http.Error(w, "metadata unavailable", 502)
			return
		}
		req.Header.Set("X-Emby-Token", tokenOf(r))
		observation.Reason = "metadata_transport_error"
		resp, err := client.Do(req)
		if err != nil {
			observation.Outcome = "error"
			logPlaybackError(user.Id, user.Name, "", "front", match[1], "", 502, "metadata_transport_error")
			http.Error(w, "metadata unavailable", 502)
			return
		}
		defer closeQuietly(resp.Body)
		if resp.StatusCode == 401 || resp.StatusCode == 403 {
			observation.Reason = "visibility_denied"
			observation.Outcome = "error"
			logPlaybackError(user.Id, user.Name, "", "front", match[1], "", 403, "visibility_denied")
			http.Error(w, "member visibility required", 403)
			return
		}
		if resp.StatusCode != 200 {
			observation.Reason = "metadata_status"
			observation.Outcome = "error"
			logPlaybackError(user.Id, user.Name, "", "front", match[1], "", resp.StatusCode, "metadata_status")
			http.Error(w, "metadata unavailable", resp.StatusCode)
			return
		}
		var item struct {
			Id, Type     string
			IsLive       bool
			MediaSources []map[string]json.RawMessage
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&item) != nil || item.Id != match[1] {
			observation.Reason = "metadata_invalid"
			observation.Outcome = "error"
			logPlaybackError(user.Id, user.Name, "", "front", match[1], "", 502, "metadata_invalid")
			http.Error(w, "invalid metadata", 502)
			return
		}
		if item.IsLive || strings.EqualFold(item.Type, "TvChannel") || strings.EqualFold(item.Type, "LiveTvProgram") {
			observation.Reason = "live_item"
			next.ServeHTTP(w, r)
			return
		}
		if selected == "" && len(item.MediaSources) != 1 {
			observation.Reason = "source_selection_required"
			next.ServeHTTP(w, r)
			return
		}
		var source map[string]json.RawMessage
		for _, s := range item.MediaSources {
			var id string
			if err := json.Unmarshal(s["Id"], &id); err != nil {
				continue
			}
			if selected == "" || selected == id {
				if source != nil {
					observation.Reason = "source_ambiguous"
					next.ServeHTTP(w, r)
					return
				}
				source = s
			}
		}
		if source == nil {
			observation.Reason = "source_not_found"
			next.ServeHTTP(w, r)
			return
		}
		var path string
		logErr("decode media source path", json.Unmarshal(source["Path"], &path))
		is115 := key != nil && isVerified115URL(path, public)
		verified := gyVerified
		if is115 {
			verified = p115Verified
			episodes = make(map[string]gyEntry)
		} else if !isGYURL([]byte(path)) {
			observation.Reason = "source_origin_unsupported"
			next.ServeHTTP(w, r)
			return
		}
		// Never override server-side live, opening or explicit capability restrictions.
		for _, k := range []string{"IsInfiniteStream", "RequiresOpening", "RequiresClosing"} {
			if raw, ok := source[k]; ok && string(raw) != "false" {
				observation.Reason = "source_live_or_opening"
				next.ServeHTTP(w, r)
				return
			}
		}
		for _, k := range []string{"LiveStreamId", "TranscodingUrl", "TranscodingContainer"} {
			if raw, ok := source[k]; ok && string(raw) != "null" && string(raw) != `""` {
				observation.Reason = "source_transcode_or_live"
				next.ServeHTTP(w, r)
				return
			}
		}
		for _, k := range []string{"SupportsDirectPlay", "SupportsDirectStream"} {
			if raw, ok := source[k]; ok && string(raw) != "true" {
				observation.Reason = "source_capability_restricted"
				next.ServeHTTP(w, r)
				return
			}
		}
		parsed, _ := url.Parse(path)
		q := parsed.Query()
		var bound *gyVerifiedMedia
		if is115 {
			for index, v := range verified {
				episodes[index] = gyEntry{Code: v.Code, FID: v.FID, Size: v.Size}
			}
		}
		for index, episode := range episodes {
			if q.Get("code") != episode.Code || q.Get("fid") != episode.FID || q.Get("size") != strconv.FormatInt(episode.Size, 10) {
				continue
			}
			v, ok := verified[index]
			if !ok || episode.Size <= 0 || v.FID != episode.FID || v.Size != episode.Size {
				continue
			}
			if bound != nil {
				observation.Reason = "binding_ambiguous"
				next.ServeHTTP(w, r)
				return
			}
			copy := v
			bound = &copy
		}
		if bound == nil || !validGYMedia(bound, source) {
			observation.Reason = "binding_or_metadata_invalid"
			next.ServeHTTP(w, r)
			return
		}
		signed := string(rewriteGYURL([]byte(path), user.Name, public))
		expectedPath := "/gy/s"
		if is115 {
			base, _ := url.Parse(public)
			parsed.Scheme, parsed.Host = base.Scheme, base.Host
			q.Set("u", user.Name)
			q.Set("mode", "302")
			q.Set("sig", signature(key, q))
			parsed.RawQuery = q.Encode()
			signed = parsed.String()
			expectedPath = "/s"
		}
		dest, e := url.Parse(signed)
		base, _ := url.Parse(public)
		if e != nil || dest.Host != base.Host || dest.Scheme != base.Scheme || dest.Path != expectedPath {
			observation.Reason = "signed_destination_invalid"
			next.ServeHTTP(w, r)
			return
		}
		// Copy only measured technical fields; IDs, URLs and capabilities are never
		// accepted from the verification file.
		for _, k := range []string{"Size", "RunTimeTicks", "Bitrate", "Container", "MediaStreams", "DefaultAudioStreamIndex", "DefaultSubtitleStreamIndex"} {
			if value, ok := bound.Metadata[k]; ok {
				source[k] = value
			}
		}
		set := func(k string, v interface{}) { source[k], _ = json.Marshal(v) }
		set("Path", signed)
		set("DirectStreamUrl", signed)
		set("SupportsProbing", false)
		set("SupportsTranscoding", false)
		set("SupportsDirectPlay", true)
		set("SupportsDirectStream", true)
		var session [16]byte
		if _, err := rand.Read(session[:]); err != nil {
			observation.Reason = "session_unavailable"
			observation.Outcome = "error"
			http.Error(w, "session unavailable", 500)
			return
		}
		observation.response(source)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"MediaSources": []map[string]json.RawMessage{source}, "PlaySessionId": hex.EncodeToString(session[:])})
	})
}

func validGYMedia(v *gyVerifiedMedia, source map[string]json.RawMessage) bool {
	var size, runtime int64
	if json.Unmarshal(v.Metadata["Size"], &size) != nil || size != v.Size || json.Unmarshal(v.Metadata["RunTimeTicks"], &runtime) != nil || runtime <= 0 {
		return false
	}
	if raw, ok := source["Size"]; ok {
		var sourceSize int64
		if json.Unmarshal(raw, &sourceSize) != nil || sourceSize < 0 || (sourceSize > 0 && sourceSize != size) {
			return false
		}
	}
	if raw, ok := v.Metadata["Bitrate"]; ok {
		var bitrate int64
		if json.Unmarshal(raw, &bitrate) != nil || bitrate <= 0 {
			return false
		}
	}
	if raw, ok := v.Metadata["Container"]; ok {
		var container string
		if json.Unmarshal(raw, &container) != nil || container == "" {
			return false
		}
	}
	for _, k := range []string{"DefaultAudioStreamIndex", "DefaultSubtitleStreamIndex"} {
		if raw, ok := v.Metadata[k]; ok && string(raw) != "null" {
			var index int
			if json.Unmarshal(raw, &index) != nil || index < -1 {
				return false
			}
		}
	}
	var streams []struct {
		Type, Codec string
		Index       *int
	}
	if json.Unmarshal(v.Metadata["MediaStreams"], &streams) != nil || len(streams) == 0 {
		return false
	}
	video := false
	for _, s := range streams {
		if s.Type == "Video" {
			video = true
		}
		if s.Type == "" || s.Codec == "" || s.Index == nil || *s.Index < 0 {
			return false
		}
	}
	return video
}

// Only established 115 origins and the normalized public /s route are eligible.
// GY and arbitrary third-party URLs must never receive 115 signatures.
func isVerified115URL(path, public string) bool {
	u, err := url.Parse(path)
	base, _ := url.Parse(public)
	if err != nil || u.User != nil || u.Fragment != "" || u.RawPath != "" || u.Path != "/s" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if !((u.Host == base.Host && u.Scheme == base.Scheme) || p115CarrierHosts()[strings.ToLower(u.Host)]) {
		return false
	}
	q := u.Query()
	for _, k := range []string{"code", "fid", "size"} {
		if len(q[k]) != 1 || q.Get(k) == "" {
			return false
		}
	}
	return q.Get("u") == "__ME__"
}
