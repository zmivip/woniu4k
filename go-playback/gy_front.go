package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func isGYURL(raw []byte) bool {
	u, e := url.Parse(string(raw))
	if e != nil || u.Port() != "19120" {
		return false
	}
	if u.Hostname() == "172.17.0.1" {
		return u.Path == "/s"
	}
	return u.Hostname() == "101.42.104.195" && (u.Path == "/s" || strings.HasPrefix(u.Path, "/s/"))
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
