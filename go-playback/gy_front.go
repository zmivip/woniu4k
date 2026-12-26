package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// gyCarrierPort is the fixed port of Guangya STRM carrier URLs.
	gyCarrierPort = "19120"
	// defaultGYSTRMHosts mirrors the historical hard-coded carrier list: the
	// docker bridge gy adapter (only /s) and the legacy public carrier host
	// (also /s/<episode>.mkv, marked with the "/*" suffix).
	defaultGYSTRMHosts = "172.17.0.1,101.42.104.195/*"
	// defaultP115CarrierHosts lists the 115 STRM carriers accepted by the
	// verified fast-playback path (host:port form).
	defaultP115CarrierHosts = "172.17.0.1:9100,127.0.0.1:9100"
)

// gyCarrierHost is one allowlisted Guangya STRM carrier host. episodePaths
// additionally accepts /s/<path> (the legacy /s/episode<id>.mkv carriers).
type gyCarrierHost struct {
	episodePaths bool
}

// validCarrierHost accepts plain DNS names and IPv4 literals only: no scheme,
// port, path, wildcard or whitespace.
func validCarrierHost(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	for _, c := range h {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}

// parseGYCarrierHosts parses "host,host/*" entries. Hostnames are matched
// case-insensitively; the "/*" suffix allows /s/<path> on that host. Invalid
// entries are ignored.
func parseGYCarrierHosts(raw string) map[string]gyCarrierHost {
	hosts := map[string]gyCarrierHost{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		episodePaths := strings.HasSuffix(entry, "/*")
		host := strings.ToLower(strings.TrimSuffix(entry, "/*"))
		if !validCarrierHost(host) {
			continue
		}
		hosts[host] = gyCarrierHost{episodePaths: episodePaths}
	}
	return hosts
}

// gyCarrierHosts reads GY_STRM_HOSTS, falling back to defaultGYSTRMHosts.
func gyCarrierHosts() map[string]gyCarrierHost {
	raw := strings.TrimSpace(os.Getenv("GY_STRM_HOSTS"))
	if raw == "" {
		raw = defaultGYSTRMHosts
	}
	return parseGYCarrierHosts(raw)
}

// p115CarrierHosts reads P115_CARRIER_HOSTS ("host:port,..."), falling back
// to defaultP115CarrierHosts. Invalid entries are ignored.
func p115CarrierHosts() map[string]bool {
	raw := strings.TrimSpace(os.Getenv("P115_CARRIER_HOSTS"))
	if raw == "" {
		raw = defaultP115CarrierHosts
	}
	hosts := map[string]bool{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.ToLower(strings.TrimSpace(entry))
		if entry == "" {
			continue
		}
		host, port, err := net.SplitHostPort(entry)
		if err != nil || port == "" || !validCarrierHost(host) {
			continue
		}
		hosts[entry] = true
	}
	return hosts
}

func isGYURL(raw []byte) bool {
	u, e := url.Parse(string(raw))
	if e != nil || u.Port() != gyCarrierPort {
		return false
	}
	entry, ok := gyCarrierHosts()[strings.ToLower(u.Hostname())]
	if !ok {
		return false
	}
	if u.Path == "/s" {
		return true
	}
	return entry.episodePaths && strings.HasPrefix(u.Path, "/s/")
}
func rewriteGYURL(raw []byte, name, public string) []byte {
	if !isGYURL(raw) {
		return raw
	}
	dir := os.Getenv("GY_DIR")
	key, e := os.ReadFile(filepath.Join(dir, "secret.key"))
	if e != nil {
		return []byte("https://invalid.local/gy-unavailable")
	}
	data, e := os.ReadFile(filepath.Join(dir, "episodes.json"))
	if e != nil {
		return []byte("https://invalid.local/gy-unavailable")
	}
	var entries map[string]struct {
		Code     string `json:"share_id"`
		Password string `json:"share_code"`
		FID      string `json:"share_fid"`
		Size     int64  `json:"size"`
	}
	if json.Unmarshal(data, &entries) != nil {
		return []byte("https://invalid.local/gy-unavailable")
	}
	u, _ := url.Parse(string(raw))
	q := u.Query()
	index := ""
	for id, v := range entries {
		if q.Get("code") == v.Code && q.Get("fid") == v.FID && q.Get("size") == strconv.FormatInt(v.Size, 10) {
			index = id
			break
		}
	}
	if index == "" && strings.HasPrefix(u.Path, "/s/episode") && strings.HasSuffix(u.Path, ".mkv") {
		id := strings.TrimSuffix(strings.TrimPrefix(u.Path, "/s/episode"), ".mkv")
		if v, ok := entries[id]; ok {
			index = id
			q.Set("code", v.Code)
			q.Set("pwd", v.Password)
			q.Set("fid", v.FID)
			q.Set("size", strconv.FormatInt(v.Size, 10))
		}
	}
	if index == "" {
		return []byte("https://invalid.local/gy-unknown")
	}
	q.Set("u", name)
	q.Set("mode", "302")
	pairs := []string{}
	for _, k := range []string{"u", "code", "pwd", "fid", "size", "mode"} {
		pairs = append(pairs, url.QueryEscape(k)+"="+url.QueryEscape(q.Get(k)))
	}
	h := hmac.New(sha256.New, key)
	h.Write([]byte("gy-params-v1|" + strings.Join(pairs, "&")))
	q.Set("sig", hex.EncodeToString(h.Sum(nil)))
	q.Set("exp", strconv.FormatInt(time.Now().Add(6*time.Hour).Unix(), 10))
	h = hmac.New(sha256.New, key)
	h.Write([]byte("play|" + index + "|" + name + "|" + q.Get("exp")))
	q.Set("play", hex.EncodeToString(h.Sum(nil)))
	dest, _ := url.Parse(public)
	dest.Path = "/gy/s"
	dest.RawQuery = q.Encode()
	return []byte(dest.String())
}
