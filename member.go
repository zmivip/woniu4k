package main

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"
	"golang.org/x/crypto/bcrypt"
)

// memberCenter is the woniu4k port of the wn4k-playback membership features:
// member accounts, expiry/disable policy, 115 cookie binding and Guangya token
// binding. Credentials are stored in the exact formats consumed by the p115
// and gy playback adapters, so the adapters keep working unchanged.
//
// Environment (all optional; defaults under MEDIA_INFO_ROOT/member):
//
//	MEMBER_PORTAL_DATA     bindings/<member>.json
//	MEMBER_COOKIE_DIR      <member>.ck.enc (115 cookie, encrypted)
//	MEMBER_GY_DIR          users/<member>.json (Guangya credential)
//	MEMBER_COOKIE_KEY_FILE 115 cookie key (falls back to STREAM_KEY_FILE)
//	MEMBER_REGISTER        set to 0/false to close self-registration initially
type memberCenter struct {
	dataDir   string
	cookieDir string
	gyDir     string
	cookieKey []byte
	client    *http.Client

	fileMu sync.Mutex
	qrMu   sync.Mutex
	qr115  map[string]*qr115Session
	qrGY   map[string]*gyQRSession

	statusMu      sync.Mutex
	statusCache   map[string]memberStatusEntry
	statusPending map[string]bool
	statusSem     chan struct{}
}

const (
	gyClient         = "aMe-8VSlkrbQXpUR"
	gyTokenEndpoint  = "https://account.guangyapan.com/v1/auth/token"
	gyAccountURL     = "https://account.guangyapan.com/v1/user/me"
	gyDeviceEndpoint = "https://account.guangyapan.com/v1/auth/device/code"
	ua115            = "Mozilla/5.0 115Browser/35.6.0.3"
)

var memberNamePattern = regexp.MustCompile(`^[A-Za-z0-9_\p{Han}@.-]{2,24}$`)

// validMemberName reports whether name is safe to use as a member key and as
// part of the binding/credential file paths.
func validMemberName(name string) bool {
	if !memberNamePattern.MatchString(name) || strings.Contains(name, "..") || strings.HasPrefix(name, ".") {
		return false
	}
	return !strings.EqualFold(name, "default") && !strings.EqualFold(name, "__ME__")
}

// Upstream endpoints are variables so tests can point them at local servers.
var (
	member115TokenURL  = "https://qrcodeapi.115.com/api/1.0/web/1.0/token/"
	member115StatusURL = "https://qrcodeapi.115.com/get/status/"
	member115LoginURL  = "https://passportapi.115.com/app/1.0/tv/1.0/login/qrcode/"
	gyDeviceURL        = gyDeviceEndpoint
	gyTokenURL         = gyTokenEndpoint
)

func envOff(k string) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(k)))
	return v == "0" || v == "false" || v == "off" || v == "no"
}

func memberFromEnv() *memberCenter {
	root := strings.TrimSpace(os.Getenv("MEDIA_INFO_ROOT"))
	if root == "" {
		root = "/app/data"
	}
	dataDir := strings.TrimRight(strings.TrimSpace(os.Getenv("MEMBER_PORTAL_DATA")), "/")
	if dataDir == "" {
		dataDir = filepath.Join(root, "member")
	}
	cookieDir := strings.TrimRight(strings.TrimSpace(os.Getenv("MEMBER_COOKIE_DIR")), "/")
	if cookieDir == "" {
		cookieDir = filepath.Join(dataDir, "cookies")
	}
	gyDir := strings.TrimRight(strings.TrimSpace(os.Getenv("MEMBER_GY_DIR")), "/")
	if gyDir == "" {
		gyDir = filepath.Join(dataDir, "gy")
	}
	var key []byte
	keyPath := strings.TrimSpace(os.Getenv("MEMBER_COOKIE_KEY_FILE"))
	if keyPath == "" {
		keyPath = strings.TrimSpace(os.Getenv("STREAM_KEY_FILE"))
	}
	if keyPath != "" {
		if b, err := os.ReadFile(keyPath); err == nil && len(b) >= 16 {
			key = b
		}
	}
	return &memberCenter{
		dataDir:   dataDir,
		cookieDir: cookieDir,
		gyDir:     gyDir,
		cookieKey: key,
		client: &http.Client{
			Timeout:       15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		qr115: map[string]*qr115Session{},
		qrGY:  map[string]*gyQRSession{},
	}
}

func (a *App) memberSchema() error {
	_, e := a.db.Exec(`CREATE TABLE IF NOT EXISTS member_profile(
 user_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
 expire_at BIGINT NOT NULL DEFAULT 0,
 disabled BIGINT NOT NULL DEFAULT 0,
 qq TEXT NOT NULL DEFAULT '',
 created BIGINT NOT NULL DEFAULT 0);`)
	return e
}

type memberProfile struct {
	ExpireAt int64
	Disabled bool
	Qq       string
	Created  int64
}

func (a *App) memberProfile(uid string) memberProfile {
	var p memberProfile
	var disabled int64
	if e := a.db.QueryRow("SELECT expire_at,disabled,qq,created FROM member_profile WHERE user_id=?", uid).Scan(&p.ExpireAt, &disabled, &p.Qq, &p.Created); e != nil {
		return memberProfile{}
	}
	p.Disabled = disabled != 0
	return p
}

// memberBlockedUID returns the denial reason for a non-admin user id, or "".
// Missing member_profile rows are treated as active with no expiry so that
// pre-existing Emby users keep working.
func (a *App) memberBlockedUID(uid string) string {
	var expireAt, disabled int64
	if e := a.db.QueryRow("SELECT expire_at,disabled FROM member_profile WHERE user_id=?", uid).Scan(&expireAt, &disabled); e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			return ""
		}
		// Fail closed: a database error must not lift an expiry or disable.
		return "账号状态查询失败"
	}
	if disabled != 0 {
		return "账号已被禁用"
	}
	if expireAt > 0 && time.Now().Unix() >= expireAt {
		return "账号已到期"
	}
	return ""
}

func (a *App) memberBlockedByID(uid string) string {
	var admin bool
	if e := a.db.QueryRow("SELECT admin FROM users WHERE id=?", uid).Scan(&admin); e != nil || admin {
		return ""
	}
	return a.memberBlockedUID(uid)
}

func (a *App) memberBlocked(u User) string {
	if u.Admin || u.First {
		return ""
	}
	return a.memberBlockedUID(u.ID)
}

func (a *App) updateMemberProfile(uid string, expireAt *int64, disabled *bool, qq *string) error {
	if _, e := a.db.Exec("INSERT INTO member_profile(user_id,created) VALUES(?,?) ON CONFLICT(user_id) DO NOTHING", uid, time.Now().Unix()); e != nil {
		return e
	}
	if expireAt != nil {
		if _, e := a.db.Exec("UPDATE member_profile SET expire_at=? WHERE user_id=?", *expireAt, uid); e != nil {
			return e
		}
	}
	if disabled != nil {
		v := 0
		if *disabled {
			v = 1
		}
		if _, e := a.db.Exec("UPDATE member_profile SET disabled=? WHERE user_id=?", v, uid); e != nil {
			return e
		}
	}
	if qq != nil {
		if _, e := a.db.Exec("UPDATE member_profile SET qq=? WHERE user_id=?", *qq, uid); e != nil {
			return e
		}
	}
	return nil
}

func (a *App) registrationOpen() bool {
	var v string
	if e := a.db.QueryRow("SELECT v FROM settings WHERE k='member_register_open'").Scan(&v); e == nil {
		return v == "1"
	}
	return !envOff("MEMBER_REGISTER")
}

func (a *App) setRegistrationOpen(open bool) error {
	v := "0"
	if open {
		v = "1"
	}
	_, e := a.db.Exec("INSERT INTO settings(k,v) VALUES('member_register_open',?) ON CONFLICT(k) DO UPDATE SET v=excluded.v", v)
	return e
}

// ---- binding records ----

type bindingRecord struct {
	Member    string                     `json:"member"`
	Providers map[string]bindingProvider `json:"providers"`
}

type bindingProvider struct {
	BoundAt int64 `json:"bound_at"`
}

func (m *memberCenter) bindingPath(member string) string {
	if !validMemberName(member) {
		return ""
	}
	return filepath.Join(m.dataDir, "bindings", member+".json")
}

func (m *memberCenter) readBinding(member string) (bindingRecord, error) {
	rec := bindingRecord{Member: member, Providers: map[string]bindingProvider{}}
	if !validMemberName(member) {
		return rec, errors.New("无效会员名")
	}
	raw, err := os.ReadFile(m.bindingPath(member))
	if errors.Is(err, os.ErrNotExist) {
		return rec, nil
	}
	if err != nil {
		return rec, err
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return bindingRecord{Member: member, Providers: map[string]bindingProvider{}}, errors.New("绑定记录损坏")
	}
	if rec.Member != member || rec.Providers == nil {
		return bindingRecord{Member: member, Providers: map[string]bindingProvider{}}, errors.New("绑定记录无效")
	}
	return rec, nil
}

func (m *memberCenter) writeBinding(rec bindingRecord) error {
	if !validMemberName(rec.Member) {
		return errors.New("无效会员名")
	}
	if rec.Providers == nil {
		rec.Providers = map[string]bindingProvider{}
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return atomicPrivateFile(m.bindingPath(rec.Member), raw)
}

func (m *memberCenter) setProvider(member, provider string) error {
	rec, err := m.readBinding(member)
	if err != nil {
		return err
	}
	rec.Providers[provider] = bindingProvider{BoundAt: time.Now().Unix()}
	return m.writeBinding(rec)
}

func (m *memberCenter) removeProvider(member, provider string) error {
	rec, err := m.readBinding(member)
	if err != nil {
		return err
	}
	delete(rec.Providers, provider)
	return m.writeBinding(rec)
}

func (m *memberCenter) cookie115Path(member string) string {
	if !validMemberName(member) {
		return ""
	}
	return filepath.Join(m.cookieDir, member+".ck.enc")
}

func (m *memberCenter) gyCredentialPath(member string) string {
	if !validMemberName(member) {
		return ""
	}
	return filepath.Join(m.gyDir, "users", member+".json")
}

// deleteMemberFiles removes all on-disk membership artifacts for a deleted
// user so a future account with the same name cannot inherit them.
func (a *App) deleteMemberFiles(member string) {
	if a.member == nil || !validMemberName(member) {
		return
	}
	m := a.member
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	for _, p := range []string{
		m.bindingPath(member),
		m.cookie115Path(member),
		m.gyCredentialPath(member),
		filepath.Join(m.gyDir, member+".json"),
	} {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}

func regularFile(path string) bool {
	if path == "" {
		return false
	}
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular()
}

// memberBindingStatus reports binding metadata only; credential values are
// never returned to any UI or API caller.
func (a *App) memberBindingStatus(member string) M {
	out := M{
		"115":     M{"Bound": false, "Credential": false, "BoundAt": int64(0)},
		"guangya": M{"Bound": false, "Credential": false, "BoundAt": int64(0)},
	}
	if a.member == nil || !validMemberName(member) {
		return out
	}
	rec, _ := a.member.readBinding(member)
	for _, prov := range []string{"115", "guangya"} {
		item := M{"Bound": false, "Credential": false, "BoundAt": int64(0)}
		if bp, ok := rec.Providers[prov]; ok {
			item["Bound"] = true
			item["BoundAt"] = bp.BoundAt
		}
		path := a.member.cookie115Path(member)
		if prov == "guangya" {
			path = a.member.gyCredentialPath(member)
		}
		item["Credential"] = regularFile(path)
		out[prov] = item
	}
	return out
}

func atomicPrivateFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".member-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0o600); err == nil {
		_, err = f.Write(data)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}

// ---- 115 cookie encryption (compatible with go-playback binding.go) ----

func memberCookieXOR(key, nonce, data []byte) []byte {
	out := make([]byte, len(data))
	for i := 0; i < len(data); i += 32 {
		h := sha256.New()
		h.Write(key)
		h.Write(nonce)
		counter := make([]byte, 8)
		binary.BigEndian.PutUint64(counter, uint64(i/32))
		h.Write(counter)
		block := h.Sum(nil)
		for j := 0; j < 32 && i+j < len(data); j++ {
			out[i+j] = data[i+j] ^ block[j]
		}
	}
	return out
}

func encode115Cookie(key []byte, cookie string) ([]byte, error) {
	if len(key) < 16 {
		return nil, errors.New("未配置会员凭据密钥")
	}
	nonce := make([]byte, 8)
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	raw := append(nonce, memberCookieXOR(key, nonce, []byte(cookie))...)
	return []byte(base64.StdEncoding.EncodeToString(raw)), nil
}

func decode115Cookie(key, encrypted []byte) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encrypted)))
	if err != nil || len(raw) < 9 || len(key) == 0 {
		return "", errors.New("无效的 115 凭据")
	}
	return string(memberCookieXOR(key, raw[:8], raw[8:])), nil
}

func validate115CookieFormat(cookie string) error {
	if cookie == "" || len(cookie) > 32768 || strings.ContainsAny(cookie, "\r\n\x00") {
		return errors.New("无效的 Cookie")
	}
	pairs := map[string]string{}
	for _, part := range strings.Split(cookie, ";") {
		part = strings.TrimSpace(part)
		if k, v, ok := strings.Cut(part, "="); ok {
			pairs[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	for _, k := range []string{"UID", "CID", "SEID"} {
		if pairs[k] == "" {
			return errors.New("Cookie 缺少 UID/CID/SEID")
		}
	}
	return nil
}

// validate115CookieRemote checks the 115 SSO endpoint. It accepts both the
// boolean `state:true` shape used by go-playback and the numeric `state:0`
// plus `data.user_id` shape used by the Python member portal.
var validate115CookieRemote = func(cookie string) error {
	req, err := http.NewRequest(http.MethodGet, "https://passportapi.115.com/app/1.0/web/1.0/check/sso/", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", ua115)
	client := &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("115 会话验证失败，请稍后重试")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("115 会话验证失败，原绑定未更改")
	}
	var result struct {
		State json.RawMessage `json:"state"`
		Code  json.RawMessage `json:"code"`
		Data  struct {
			UserID json.RawMessage `json:"user_id"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<18)).Decode(&result) != nil {
		return errors.New("115 会话验证失败，原绑定未更改")
	}
	hasUser := rawJSONString(result.Data.UserID) != "" && rawJSONString(result.Data.UserID) != "0"
	var state any
	if len(result.State) > 0 && json.Unmarshal(result.State, &state) == nil {
		switch v := state.(type) {
		case bool:
			if v {
				return nil
			}
		case float64:
			if v == 0 && hasUser {
				return nil
			}
		}
	}
	if len(result.State) == 0 && rawJSONString(result.Code) == "0" && hasUser {
		return nil
	}
	return errors.New("115 会话已失效，请重新扫码；原绑定未更改")
}

func rawJSONString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var n json.Number
	if json.Unmarshal(raw, &n) == nil {
		return n.String()
	}
	return strings.TrimSpace(string(raw))
}

func (a *App) save115Cookie(member, cookie string) error {
	if a.member == nil {
		return errors.New("会员中心未配置")
	}
	return a.member.persist115Cookie(member, cookie)
}

// ---- Guangya credential ----

type gyCredentialFile struct {
	Generation string `json:"generation"`
	State      struct {
		Headers       map[string]string `json:"headers"`
		ClientID      string            `json:"client_id"`
		TokenEndpoint string            `json:"token_endpoint"`
	} `json:"state"`
	Tokens map[string]string `json:"tokens"`
}

func gyDeviceHeaders() map[string]string {
	device := make([]byte, 16)
	_, _ = rand.Read(device)
	id := hex.EncodeToString(device)
	return map[string]string{
		"Content-Type":        "application/json",
		"Accept":              "application/json",
		"User-Agent":          "Mozilla/5.0",
		"X-Client-Id":         gyClient,
		"X-Client-Version":    "0.0.1",
		"X-Device-Id":         id,
		"X-Device-Sign":       "wdi10." + id,
		"X-Device-Model":      "chrome%2F147.0.0.0",
		"X-Device-Name":       "PC-Chrome",
		"X-Net-Work-Type":     "NONE",
		"X-OS-Version":        "MacIntel",
		"X-Platform-Version":  "1",
		"X-Protocol-Version":  "301",
		"X-Provider-Name":     "NONE",
		"X-SDK-Version":       "9.0.2",
	}
}

// validateGuangyaAccount confirms the access token against the official
// account endpoint. Overridable in tests to avoid outbound network access.
var validateGuangyaAccount = func(headers map[string]string, token string) error {
	req, err := http.NewRequest(http.MethodGet, gyAccountURL, nil)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("光鸭授权验证失败，原绑定未更改")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New("光鸭授权验证失败，原绑定未更改")
	}
	var body map[string]any
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<18)).Decode(&body) != nil || body == nil {
		return errors.New("光鸭账号未确认")
	}
	if e, ok := body["error"]; ok && e != nil {
		if s, ok := e.(string); !ok || strings.TrimSpace(s) != "" {
			return errors.New("光鸭账号未确认")
		}
	}
	data := body
	if d, ok := body["data"].(map[string]any); ok {
		data = d
	}
	if sub, ok := data["sub"]; !ok || sub == nil || strings.TrimSpace(toString(sub)) == "" {
		return errors.New("光鸭账号未确认")
	}
	return nil
}

func toString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case float64:
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', -1, 64)
	case json.Number:
		return t.String()
	default:
		return ""
	}
}

func canonicalGuangyaRecord(raw json.RawMessage) (gyCredentialFile, error) {
	var out gyCredentialFile
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return out, errors.New("请输入光鸭授权 JSON")
	}
	tokensRaw := raw
	if t, ok := obj["tokens"]; ok && len(t) > 0 {
		tokensRaw = t
	}
	var tokens map[string]any
	if err := json.Unmarshal(tokensRaw, &tokens); err != nil || tokens == nil {
		return out, errors.New("光鸭凭据格式无效")
	}
	access, _ := tokens["access_token"].(string)
	refresh, _ := tokens["refresh_token"].(string)
	if access == "" || len(access) > 16384 || strings.ContainsAny(access, "\r\n") {
		return out, errors.New("光鸭 access_token 无效")
	}
	if len(refresh) > 16384 || strings.ContainsAny(refresh, "\r\n") {
		return out, errors.New("光鸭 refresh_token 无效")
	}
	headers := gyDeviceHeaders()
	if stateRaw, ok := obj["state"]; ok && len(stateRaw) > 0 {
		var state map[string]json.RawMessage
		if err := json.Unmarshal(stateRaw, &state); err != nil {
			return out, errors.New("光鸭凭据格式无效")
		}
		if ep := rawJSONString(state["token_endpoint"]); ep != "" && ep != gyTokenEndpoint {
			return out, errors.New("仅支持光鸭官方端点")
		}
		if hraw, ok := state["headers"]; ok && len(hraw) > 0 {
			var supplied map[string]any
			if err := json.Unmarshal(hraw, &supplied); err != nil {
				return out, errors.New("光鸭请求头格式无效")
			}
			allowed := map[string]bool{
				"x-client-version": true, "x-device-id": true, "x-device-sign": true,
				"x-device-model": true, "x-device-name": true, "x-net-work-type": true,
				"x-os-version": true, "x-platform-version": true, "x-protocol-version": true,
				"x-provider-name": true, "x-sdk-version": true,
			}
			canonical := map[string]string{}
			for name := range headers {
				canonical[strings.ToLower(name)] = name
			}
			for k, v := range supplied {
				s, ok := v.(string)
				if !ok || len(s) >= 512 || strings.ContainsAny(s, "\r\n") || !allowed[strings.ToLower(k)] {
					continue
				}
				if name, ok := canonical[strings.ToLower(k)]; ok {
					headers[name] = s
				}
			}
		}
	}
	headers["X-Client-Id"] = gyClient
	if err := validateGuangyaAccount(headers, access); err != nil {
		return out, err
	}
	gen := make([]byte, 16)
	_, _ = rand.Read(gen)
	out.Generation = hex.EncodeToString(gen)
	out.State.Headers = headers
	out.State.ClientID = gyClient
	out.State.TokenEndpoint = gyTokenEndpoint
	out.Tokens = map[string]string{"access_token": access, "refresh_token": refresh}
	return out, nil
}

func (a *App) saveGuangyaCredential(member string, record gyCredentialFile) error {
	if a.member == nil {
		return errors.New("会员中心未配置")
	}
	if !validMemberName(member) {
		return errors.New("无效会员名")
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	m := a.member
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	path := m.gyCredentialPath(member)
	previous, hadPrevious := os.ReadFile(path)
	if err := atomicPrivateFile(path, raw); err != nil {
		return err
	}
	if err := m.setProvider(member, "guangya"); err != nil {
		if hadPrevious == nil {
			_ = atomicPrivateFile(path, previous)
		} else {
			_ = os.Remove(path)
		}
		return err
	}
	return nil
}

func (a *App) unbindProvider(member, provider string) error {
	if a.member == nil {
		return errors.New("会员中心未配置")
	}
	if !validMemberName(member) {
		return errors.New("无效会员名")
	}
	if provider != "115" && provider != "guangya" {
		return errors.New("未知绑定类型")
	}
	m := a.member
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	if err := m.removeProvider(member, provider); err != nil {
		return err
	}
	path := m.cookie115Path(member)
	if provider == "guangya" {
		path = m.gyCredentialPath(member)
	}
	if path == "" {
		return errors.New("无效会员名")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New("删除凭据失败")
	}
	return nil
}

// ---- QR / device flow sessions ----

type qr115Session struct {
	member   string
	uid      string
	tm       string
	sign     string
	qrcode   string
	expires  time.Time
	consumed bool
}

type gyQRSession struct {
	member      string
	headers     map[string]string
	deviceCode  string
	expires     time.Time
	interval    time.Duration
	next        time.Time
	authorized  bool
	record      *gyCredentialFile
	done        bool
}

func randomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func qrDataURL(content string) string {
	png, err := qrcode.Encode(content, qrcode.Medium, 256)
	if err != nil {
		return ""
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
}

func (m *memberCenter) doJSON(method, endpoint string, headers map[string]string, body []byte) (int, []byte, *http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = strings.NewReader(string(body))
	}
	req, err := http.NewRequest(method, endpoint, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, raw, resp, err
}

func (m *memberCenter) start115QR(member string) (M, error) {
	status, raw, _, err := m.doJSON(http.MethodGet, member115TokenURL, map[string]string{"User-Agent": ua115}, nil)
	if err != nil || status != http.StatusOK {
		return nil, errors.New("115 暂未返回二维码，请稍后重试")
	}
	var parsed struct {
		Data struct {
			UID    json.RawMessage `json:"uid"`
			Time   json.RawMessage `json:"time"`
			Sign   json.RawMessage `json:"sign"`
			Qrcode string          `json:"qrcode"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &parsed) != nil {
		return nil, errors.New("115 暂未返回二维码，请稍后重试")
	}
	data := parsed.Data
	if data.UID == nil || data.Time == nil || data.Sign == nil || data.Qrcode == "" {
		return nil, errors.New("115 暂未返回二维码，请稍后重试")
	}
	token := randomToken(24)
	now := time.Now()
	m.qrMu.Lock()
	for k, v := range m.qr115 {
		if now.After(v.expires) {
			delete(m.qr115, k)
		}
	}
	if len(m.qr115) >= 500 {
		m.qrMu.Unlock()
		return nil, errors.New("扫码请求过多，请稍后再试")
	}
	m.qr115[token] = &qr115Session{member: member, uid: rawJSONString(data.UID), tm: rawJSONString(data.Time), sign: rawJSONString(data.Sign), qrcode: data.Qrcode, expires: now.Add(5 * time.Minute)}
	m.qrMu.Unlock()
	out := M{"Token": token, "ExpiresIn": 300, "Content": data.Qrcode}
	if img := qrDataURL(data.Qrcode); img != "" {
		out["Image"] = img
	}
	return out, nil
}

func (m *memberCenter) poll115QR(member, token string) (M, error) {
	now := time.Now()
	m.qrMu.Lock()
	s := m.qr115[token]
	if s == nil || s.member != member || now.After(s.expires) {
		m.qrMu.Unlock()
		return nil, errors.New("二维码已过期，请重新生成")
	}
	if s.consumed {
		m.qrMu.Unlock()
		return nil, errors.New("二维码已使用，请重新生成")
	}
	uid, tm, sign := s.uid, s.tm, s.sign
	m.qrMu.Unlock()

	params := url.Values{"uid": {uid}, "time": {tm}, "sign": {sign}}
	status, raw, _, err := m.doJSON(http.MethodGet, member115StatusURL+"?"+params.Encode(), map[string]string{"User-Agent": ua115}, nil)
	if err != nil || status != http.StatusOK {
		return nil, errors.New("115 状态查询失败，请稍后重试")
	}
	var result struct {
		Data struct {
			Status int `json:"status"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return nil, errors.New("115 状态查询失败，请稍后重试")
	}
	if result.Data.Status != 2 {
		return M{"Status": result.Data.Status, "Bound": false}, nil
	}
	form := url.Values{"app": {"tv"}, "account": {uid}}
	status, raw, resp, err := m.doJSON(http.MethodPost, member115LoginURL, map[string]string{"User-Agent": ua115, "Content-Type": "application/x-www-form-urlencoded"}, []byte(form.Encode()))
	if err != nil || status != http.StatusOK {
		return nil, errors.New("115 凭据兑换失败，请重新扫码")
	}
	cookies := map[string]string{}
	var exchange struct {
		Data struct {
			Cookie map[string]any `json:"cookie"`
		} `json:"data"`
	}
	if json.Unmarshal(raw, &exchange) == nil && len(exchange.Data.Cookie) > 0 {
		for k, v := range exchange.Data.Cookie {
			if s := toString(v); s != "" {
				cookies[k] = s
			}
		}
	}
	if resp != nil && len(cookies) == 0 {
		for _, c := range resp.Cookies() {
			if c.Value != "" {
				cookies[c.Name] = c.Value
			}
		}
	}
	if cookies["UID"] == "" || cookies["CID"] == "" || cookies["SEID"] == "" {
		return nil, errors.New("115 凭据兑换失败，请重新扫码")
	}
	parts := make([]string, 0, len(cookies))
	for k, v := range cookies {
		parts = append(parts, k+"="+v)
	}
	cookie := strings.Join(parts, "; ")
	if err := validate115CookieRemote(cookie); err != nil {
		return nil, err
	}
	if err := m.persist115Cookie(member, cookie); err != nil {
		return nil, err
	}
	m.qrMu.Lock()
	if s := m.qr115[token]; s != nil {
		s.consumed = true
	}
	m.qrMu.Unlock()
	return M{"Status": 2, "Bound": true}, nil
}

func (m *memberCenter) persist115Cookie(member, cookie string) error {
	if !validMemberName(member) {
		return errors.New("无效会员名")
	}
	if err := validate115CookieFormat(cookie); err != nil {
		return err
	}
	encrypted, err := encode115Cookie(m.cookieKey, cookie)
	if err != nil {
		return err
	}
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	path := m.cookie115Path(member)
	previous, hadPrevious := os.ReadFile(path)
	if err := atomicPrivateFile(path, encrypted); err != nil {
		return err
	}
	if err := m.setProvider(member, "115"); err != nil {
		if hadPrevious == nil {
			_ = atomicPrivateFile(path, previous)
		} else {
			_ = os.Remove(path)
		}
		return err
	}
	return nil
}

func validGuangyaURL(data map[string]any) (string, error) {
	uri, _ := data["verification_uri_complete"].(string)
	if uri == "" {
		uri, _ = data["verification_uri"].(string)
	}
	if uri == "" || len(uri) > 8192 || strings.ContainsAny(uri, "\x00\r\n") {
		return "", errors.New("光鸭授权地址无效")
	}
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || (parsed.Port() != "" && parsed.Port() != "443") {
		return "", errors.New("光鸭授权地址无效")
	}
	host := strings.ToLower(parsed.Hostname())
	if host != "guangyapan.com" && !strings.HasSuffix(host, ".guangyapan.com") {
		return "", errors.New("光鸭授权地址无效")
	}
	if _, ok := data["verification_uri_complete"].(string); !ok || data["verification_uri_complete"] == "" {
		code, _ := data["user_code"].(string)
		if code == "" || len(code) > 512 {
			return "", errors.New("光鸭授权码无效")
		}
		q := parsed.Query()
		q.Set("user_code", code)
		parsed.RawQuery = q.Encode()
		uri = parsed.String()
	}
	return uri, nil
}

func (m *memberCenter) startGuangyaQR(member string) (M, error) {
	now := time.Now()
	m.qrMu.Lock()
	for k, v := range m.qrGY {
		if now.After(v.expires) {
			delete(m.qrGY, k)
		}
	}
	if len(m.qrGY) >= 500 {
		m.qrMu.Unlock()
		return nil, errors.New("授权请求过多，请稍后再试")
	}
	m.qrMu.Unlock()
	headers := gyDeviceHeaders()
	payload, _ := json.Marshal(map[string]string{"scope": "user", "client_id": gyClient})
	status, raw, _, err := m.doJSON(http.MethodPost, gyDeviceURL, headers, payload)
	if err != nil || status >= 500 || (status != 200 && status != 400 && status != 401 && status != 403) {
		return nil, errors.New("光鸭服务暂不可用，请稍后重试")
	}
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil || data == nil {
		return nil, errors.New("光鸭响应无效，请稍后重试")
	}
	deviceCode, _ := data["device_code"].(string)
	if deviceCode == "" || len(deviceCode) > 16384 {
		return nil, errors.New("无法获取光鸭授权码，请稍后重试")
	}
	if e, ok := data["error"]; ok && e != nil {
		if s, ok := e.(string); !ok || s != "" {
			return nil, errors.New("无法获取光鸭授权码，请稍后重试")
		}
	}
	uri, err := validGuangyaURL(data)
	if err != nil {
		return nil, err
	}
	expiresIn := 120
	if v, ok := data["expires_in"].(float64); ok && int(v) > 0 {
		expiresIn = int(v)
	}
	if expiresIn < 1 {
		expiresIn = 1
	}
	if expiresIn > 600 {
		expiresIn = 600
	}
	interval := 5
	if v, ok := data["interval"].(float64); ok && int(v) > 0 {
		interval = int(v)
	}
	if interval < 2 {
		interval = 2
	}
	if interval > 30 {
		interval = 30
	}
	token := randomToken(24)
	userCode, _ := data["user_code"].(string)
	session := &gyQRSession{member: member, headers: headers, deviceCode: deviceCode, expires: now.Add(time.Duration(expiresIn) * time.Second), interval: time.Duration(interval) * time.Second}
	m.qrMu.Lock()
	m.qrGY[token] = session
	m.qrMu.Unlock()
	out := M{"Token": token, "AuthorizationUrl": uri, "UserCode": userCode, "ExpiresIn": expiresIn, "Interval": interval}
	if img := qrDataURL(uri); img != "" {
		out["Image"] = img
	}
	return out, nil
}

func (m *memberCenter) pollGuangyaQR(member, token string) (M, error) {
	now := time.Now()
	m.qrMu.Lock()
	s := m.qrGY[token]
	if s == nil || s.member != member || now.After(s.expires) {
		m.qrMu.Unlock()
		return nil, errors.New("授权已过期，请重新获取")
	}
	if s.done {
		m.qrMu.Unlock()
		return M{"Status": "bound", "Bound": true}, nil
	}
	if s.authorized && s.record != nil {
		record := *s.record
		m.qrMu.Unlock()
		if err := m.validateAndSaveGYRecord(member, &record); err != nil {
			return nil, err
		}
		m.qrMu.Lock()
		if cur := m.qrGY[token]; cur != nil {
			cur.done = true
		}
		m.qrMu.Unlock()
		return M{"Status": "bound", "Bound": true}, nil
	}
	if now.Before(s.next) {
		m.qrMu.Unlock()
		return M{"Status": "pending", "Bound": false}, nil
	}
	interval := s.interval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	s.next = now.Add(interval)
	headers := map[string]string{}
	for k, v := range s.headers {
		headers[k] = v
	}
	headers["Content-Type"] = "application/json"
	code := s.deviceCode
	m.qrMu.Unlock()

	payload, _ := json.Marshal(map[string]string{"grant_type": "urn:ietf:params:oauth:grant-type:device_code", "device_code": code, "client_id": gyClient})
	status, raw, _, err := m.doJSON(http.MethodPost, gyTokenURL, headers, payload)
	if err != nil || status >= 500 || (status != 200 && status != 400 && status != 401 && status != 403) {
		return nil, errors.New("光鸭服务暂不可用，请稍后重试")
	}
	var data map[string]any
	if json.Unmarshal(raw, &data) != nil || data == nil {
		return nil, errors.New("光鸭响应无效，请稍后重试")
	}
	errCode, _ := data["error"].(string)
	switch errCode {
	case "authorization_pending":
		return M{"Status": "pending", "Bound": false}, nil
	case "slow_down":
		m.qrMu.Lock()
		if cur := m.qrGY[token]; cur != nil {
			cur.interval += 5 * time.Second
			if cur.interval > 60*time.Second {
				cur.interval = 60 * time.Second
			}
			cur.next = time.Now().Add(cur.interval)
		}
		m.qrMu.Unlock()
		return M{"Status": "pending", "Bound": false}, nil
	case "access_denied", "expired_token", "invalid_grant":
		m.qrMu.Lock()
		delete(m.qrGY, token)
		m.qrMu.Unlock()
		return nil, errors.New("授权已取消或过期，请重新获取")
	case "":
	default:
		return nil, errors.New("光鸭授权暂未确认，请稍后重试")
	}
	access, _ := data["access_token"].(string)
	if access == "" {
		return nil, errors.New("光鸭授权暂未确认，请稍后重试")
	}
	refresh, _ := data["refresh_token"].(string)
	gen := make([]byte, 16)
	_, _ = rand.Read(gen)
	record := gyCredentialFile{Generation: hex.EncodeToString(gen)}
	record.State.Headers = headers
	record.State.ClientID = gyClient
	record.State.TokenEndpoint = gyTokenEndpoint
	record.Tokens = map[string]string{"access_token": access, "refresh_token": refresh}
	m.qrMu.Lock()
	if cur := m.qrGY[token]; cur != nil {
		cur.authorized = true
		cur.record = &record
		cur.deviceCode = ""
	}
	m.qrMu.Unlock()
	if err := m.validateAndSaveGYRecord(member, &record); err != nil {
		return nil, err
	}
	m.qrMu.Lock()
	if cur := m.qrGY[token]; cur != nil {
		cur.done = true
	}
	m.qrMu.Unlock()
	return M{"Status": "bound", "Bound": true}, nil
}

func (m *memberCenter) validateAndSaveGYRecord(member string, record *gyCredentialFile) error {
	if !validMemberName(member) {
		return errors.New("无效会员名")
	}
	headers := map[string]string{}
	for k, v := range record.State.Headers {
		headers[k] = v
	}
	headers["X-Client-Id"] = gyClient
	if err := validateGuangyaAccount(headers, record.Tokens["access_token"]); err != nil {
		return err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	path := m.gyCredentialPath(member)
	previous, hadPrevious := os.ReadFile(path)
	if err := atomicPrivateFile(path, raw); err != nil {
		return err
	}
	if err := m.setProvider(member, "guangya"); err != nil {
		if hadPrevious == nil {
			_ = atomicPrivateFile(path, previous)
		} else {
			_ = os.Remove(path)
		}
		return err
	}
	return nil
}

// ---- HTTP handlers ----

func (a *App) memberRegister(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	if !a.registrationOpen() {
		fail(w, http.StatusForbidden, "注册已关闭")
		return
	}
	a.loginMu.Lock()
	now := time.Now()
	a.pruneAttemptsLocked(now)
	key := "reg:" + clientIP(r)
	ts := a.attempts[key]
	recent := ts[:0]
	for _, t := range ts {
		if now.Sub(t) < time.Minute {
			recent = append(recent, t)
		}
	}
	if len(recent) >= 5 {
		a.loginMu.Unlock()
		fail(w, http.StatusTooManyRequests, "注册过于频繁，请稍后再试")
		return
	}
	a.attempts[key] = append(recent, now)
	a.loginMu.Unlock()
	var b struct{ Name, Password, Qq string }
	if !body(w, r, &b) {
		return
	}
	name := strings.TrimSpace(b.Name)
	if !validMemberName(name) {
		fail(w, http.StatusBadRequest, "用户名需为 2–24 位字母、数字、中文、下划线、短横线、@ 或 .")
		return
	}
	if len(b.Password) < 10 || len(b.Password) > 72 {
		fail(w, http.StatusBadRequest, "密码需要 10–72 字节")
		return
	}
	qq := strings.TrimSpace(b.Qq)
	if len(qq) > 64 || strings.ContainsAny(qq, "\r\n\x00") {
		fail(w, http.StatusBadRequest, "QQ 号格式无效")
		return
	}
	h, e := bcrypt.GenerateFromPassword([]byte(b.Password), 12)
	if e != nil {
		fail(w, http.StatusInternalServerError, "密码生成失败")
		return
	}
	uid := id()
	tx, e := a.db.Begin()
	if e != nil {
		fail(w, http.StatusInternalServerError, "数据库繁忙")
		return
	}
	defer tx.Rollback()
	var exists int
	if tx.QueryRow("SELECT 1 FROM users WHERE lower(name)=lower(?)", name).Scan(&exists) == nil {
		fail(w, http.StatusConflict, "用户名已存在")
		return
	}
	if _, e = tx.Exec("INSERT INTO users VALUES(?,?,?,?,?,?)", uid, name, h, false, false, 2); e != nil {
		fail(w, http.StatusConflict, "用户名已存在或保存失败")
		return
	}
	if _, e = tx.Exec("INSERT INTO member_profile(user_id,expire_at,disabled,qq,created) VALUES(?,?,?,?,?)", uid, 0, 0, qq, time.Now().Unix()); e != nil {
		fail(w, http.StatusInternalServerError, "保存失败")
		return
	}
	if e = tx.Commit(); e != nil {
		fail(w, http.StatusInternalServerError, "保存失败")
		return
	}
	respond(w, M{"ok": true, "Name": name})
}

// memberTarget resolves the member a binding request applies to. Members may
// only manage themselves; admins may manage any non-admin member.
func (a *App) memberTarget(u User, requested string) (string, error) {
	if u.API {
		return "", errors.New("API key 无会员身份")
	}
	requested = strings.TrimSpace(requested)
	name := u.Name
	if requested != "" && requested != u.Name {
		if !u.Admin {
			return "", errors.New("只能管理自己的会员绑定")
		}
		if !validMemberName(requested) {
			return "", errors.New("无效会员名")
		}
		name = requested
	}
	if !validMemberName(name) {
		return "", errors.New("无效会员名")
	}
	var admin bool
	if e := a.db.QueryRow("SELECT admin FROM users WHERE name=?", name).Scan(&admin); e != nil {
		return "", errors.New("会员不存在")
	}
	if admin {
		return "", errors.New("管理员账号无需绑定会员凭据")
	}
	return name, nil
}

func (a *App) memberAdminInfo(u User, refresh bool) M {
	p := a.memberProfile(u.ID)
	return M{"ExpireAt": p.ExpireAt, "Disabled": p.Disabled, "Qq": p.Qq, "Bindings": a.memberBindingStatus(u.Name), "Providers": a.memberProviderStatuses(u.Name, refresh)}
}

func (a *App) memberProfileDTO(u User) M {
	p := a.memberProfile(u.ID)
	out := M{
		"Id": u.ID, "Name": u.Name, "Admin": u.Admin,
		"ExpireAt": p.ExpireAt, "Disabled": p.Disabled, "Qq": p.Qq,
		"Bindings":  a.memberBindingStatus(u.Name),
		"Providers": a.memberProviderStatuses(u.Name, false),
		"Blocked":   a.memberBlocked(u),
	}
	return out
}

func (a *App) memberRoute(w http.ResponseWriter, r *http.Request, u User, p string) bool {
	if !strings.HasPrefix(p, "/member/") {
		return false
	}
	switch p {
	case "/member/profile":
		if r.Method != http.MethodGet {
			fail(w, http.StatusMethodNotAllowed, "GET required")
			return true
		}
		if u.API {
			fail(w, http.StatusForbidden, "API key 无会员身份")
			return true
		}
		respond(w, a.memberProfileDTO(u))
		return true
	case "/member/unbind":
		if r.Method != http.MethodPost {
			fail(w, http.StatusMethodNotAllowed, "POST required")
			return true
		}
		var b struct{ Provider, Member string }
		if !body(w, r, &b) {
			return true
		}
		target, err := a.memberTarget(u, b.Member)
		if err != nil {
			fail(w, http.StatusForbidden, err.Error())
			return true
		}
		if err := a.unbindProvider(target, b.Provider); err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return true
		}
		respond(w, M{"ok": true, "Bindings": a.memberBindingStatus(target)})
		return true
	case "/member/bind/115/cookie":
		if r.Method != http.MethodPost {
			fail(w, http.StatusMethodNotAllowed, "POST required")
			return true
		}
		var b struct{ Cookie, Member string }
		if !body(w, r, &b) {
			return true
		}
		target, err := a.memberTarget(u, b.Member)
		if err != nil {
			fail(w, http.StatusForbidden, err.Error())
			return true
		}
		if err := validate115CookieFormat(b.Cookie); err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return true
		}
		if a.member == nil || len(a.member.cookieKey) < 16 {
			fail(w, http.StatusServiceUnavailable, "未配置会员凭据密钥")
			return true
		}
		if err := validate115CookieRemote(b.Cookie); err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return true
		}
		if err := a.save115Cookie(target, b.Cookie); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return true
		}
		respond(w, M{"ok": true, "Bindings": a.memberBindingStatus(target)})
		return true
	case "/member/bind/115/qr":
		if r.Method != http.MethodPost {
			fail(w, http.StatusMethodNotAllowed, "POST required")
			return true
		}
		var b struct{ Member string }
		if !body(w, r, &b) {
			return true
		}
		target, err := a.memberTarget(u, b.Member)
		if err != nil {
			fail(w, http.StatusForbidden, err.Error())
			return true
		}
		if a.member == nil || len(a.member.cookieKey) < 16 {
			fail(w, http.StatusServiceUnavailable, "未配置会员凭据密钥")
			return true
		}
		out, err := a.member.start115QR(target)
		if err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return true
		}
		respond(w, out)
		return true
	case "/member/bind/115/qr/status":
		if r.Method != http.MethodPost {
			fail(w, http.StatusMethodNotAllowed, "POST required")
			return true
		}
		var b struct{ Token, Member string }
		if !body(w, r, &b) {
			return true
		}
		target, err := a.memberTarget(u, b.Member)
		if err != nil {
			fail(w, http.StatusForbidden, err.Error())
			return true
		}
		if a.member == nil {
			fail(w, http.StatusServiceUnavailable, "会员中心未配置")
			return true
		}
		out, err := a.member.poll115QR(target, b.Token)
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return true
		}
		if bound, _ := out["Bound"].(bool); bound {
			out["Bindings"] = a.memberBindingStatus(target)
		}
		respond(w, out)
		return true
	case "/member/bind/guangya/credential":
		if r.Method != http.MethodPost {
			fail(w, http.StatusMethodNotAllowed, "POST required")
			return true
		}
		var b struct {
			Record json.RawMessage
			Member string
		}
		if !body(w, r, &b) {
			return true
		}
		target, err := a.memberTarget(u, b.Member)
		if err != nil {
			fail(w, http.StatusForbidden, err.Error())
			return true
		}
		if len(b.Record) == 0 {
			fail(w, http.StatusBadRequest, "请输入光鸭授权 JSON")
			return true
		}
		record, err := canonicalGuangyaRecord(b.Record)
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return true
		}
		if err := a.saveGuangyaCredential(target, record); err != nil {
			fail(w, http.StatusInternalServerError, err.Error())
			return true
		}
		respond(w, M{"ok": true, "Bindings": a.memberBindingStatus(target)})
		return true
	case "/member/bind/guangya/qr":
		if r.Method != http.MethodPost {
			fail(w, http.StatusMethodNotAllowed, "POST required")
			return true
		}
		var b struct{ Member string }
		if !body(w, r, &b) {
			return true
		}
		target, err := a.memberTarget(u, b.Member)
		if err != nil {
			fail(w, http.StatusForbidden, err.Error())
			return true
		}
		if a.member == nil {
			fail(w, http.StatusServiceUnavailable, "会员中心未配置")
			return true
		}
		out, err := a.member.startGuangyaQR(target)
		if err != nil {
			fail(w, http.StatusBadGateway, err.Error())
			return true
		}
		respond(w, out)
		return true
	case "/member/bind/guangya/qr/status":
		if r.Method != http.MethodPost {
			fail(w, http.StatusMethodNotAllowed, "POST required")
			return true
		}
		var b struct{ Token, Member string }
		if !body(w, r, &b) {
			return true
		}
		target, err := a.memberTarget(u, b.Member)
		if err != nil {
			fail(w, http.StatusForbidden, err.Error())
			return true
		}
		if a.member == nil {
			fail(w, http.StatusServiceUnavailable, "会员中心未配置")
			return true
		}
		out, err := a.member.pollGuangyaQR(target, b.Token)
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return true
		}
		if bound, _ := out["Bound"].(bool); bound {
			out["Bindings"] = a.memberBindingStatus(target)
		}
		respond(w, out)
		return true
	}
	return false
}

func (a *App) adminMemberUnbind(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "POST required")
		return
	}
	var b struct{ Name, Provider string }
	if !body(w, r, &b) {
		return
	}
	name := strings.TrimSpace(b.Name)
	if !validMemberName(name) {
		fail(w, http.StatusBadRequest, "无效会员名")
		return
	}
	var admin bool
	if e := a.db.QueryRow("SELECT admin FROM users WHERE name=?", name).Scan(&admin); e != nil {
		fail(w, http.StatusNotFound, "会员不存在")
		return
	}
	if admin {
		fail(w, http.StatusBadRequest, "管理员账号无会员绑定")
		return
	}
	if err := a.unbindProvider(name, b.Provider); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	respond(w, M{"ok": true, "Bindings": a.memberBindingStatus(name)})
}

func (a *App) adminMemberSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		respond(w, M{"RegisterOpen": a.registrationOpen()})
	case http.MethodPut:
		var b struct{ RegisterOpen bool }
		if !body(w, r, &b) {
			return
		}
		if err := a.setRegistrationOpen(b.RegisterOpen); err != nil {
			fail(w, http.StatusInternalServerError, "保存失败")
			return
		}
		respond(w, M{"ok": true, "RegisterOpen": a.registrationOpen()})
	default:
		fail(w, http.StatusMethodNotAllowed, "GET or PUT required")
	}
}

// memberRename moves member binding and credential files when an admin renames
// a user, so the adapters keep resolving the member by name.
func (a *App) memberRename(oldName, newName string) {
	m := a.member
	if m == nil || oldName == newName || !validMemberName(oldName) || !validMemberName(newName) {
		return
	}
	m.fileMu.Lock()
	defer m.fileMu.Unlock()
	if raw, err := os.ReadFile(m.bindingPath(oldName)); err == nil {
		var rec bindingRecord
		if json.Unmarshal(raw, &rec) == nil {
			rec.Member = newName
			if b, err := json.Marshal(rec); err == nil && atomicPrivateFile(m.bindingPath(newName), b) == nil {
				_ = os.Remove(m.bindingPath(oldName))
			}
		}
	}
	moveCredential := func(oldPath, newPath string) {
		if raw, err := os.ReadFile(oldPath); err == nil && atomicPrivateFile(newPath, raw) == nil {
			_ = os.Remove(oldPath)
		}
	}
	moveCredential(m.cookie115Path(oldName), m.cookie115Path(newName))
	moveCredential(m.gyCredentialPath(oldName), m.gyCredentialPath(newName))
}
