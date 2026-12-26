package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

type embyAdmin struct {
	base, token string
	client      *http.Client
}

func (a embyAdmin) request(ctx context.Context, method, path string, body any, out any) error {
	if a.token == "" || a.client == nil {
		return errors.New("Emby admin not configured")
	}
	var data []byte
	var e error
	if body != nil {
		data, e = json.Marshal(body)
		if e != nil {
			return e
		}
	}
	r, e := http.NewRequestWithContext(ctx, method, strings.TrimRight(a.base, "/")+path, bytes.NewReader(data))
	if e != nil {
		return e
	}
	r.Header.Set("X-Emby-Token", a.token)
	r.Header.Set("Content-Type", "application/json")
	res, e := a.client.Do(r)
	if e != nil {
		return errors.New("Emby unavailable")
	}
	defer closeQuietly(res.Body)
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return errors.New("Emby request rejected")
	}
	if out != nil {
		return json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(out)
	}
	return nil
}
func (a embyAdmin) resetPassword(ctx context.Context, id, pw string) error {
	if id == "" || pw == "" {
		return errors.New("id and password required")
	}
	path := "/Users/" + url.PathEscape(id) + "/Password"
	if e := a.request(ctx, "POST", path, map[string]any{"Id": id, "CurrentPw": "", "NewPw": ""}, nil); e != nil {
		return e
	}
	return a.request(ctx, "POST", path, map[string]any{"Id": id, "CurrentPw": "", "NewPw": pw}, nil)
}
