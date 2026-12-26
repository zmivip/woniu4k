package app

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// memberCenter stores the playback credentials consumed by the p115 and gy
// playback adapters. Credentials live in the exact file formats the adapters
// expect, so the adapters keep working unchanged.
//
// Environment (all optional; defaults under MEDIA_INFO_ROOT/member):
//
//	MEMBER_PORTAL_DATA     bindings/<member>.json
//	MEMBER_COOKIE_DIR      <member>.ck.enc (115 cookie, encrypted)
//	MEMBER_GY_DIR          users/<member>.json (Guangya credential)
//	MEMBER_COOKIE_KEY_FILE 115 cookie key (falls back to STREAM_KEY_FILE)
type memberCenter struct {
	dataDir   string
	cookieDir string
	gyDir     string
	cookieKey []byte

	fileMu sync.Mutex
}

var memberNamePattern = regexp.MustCompile(`^[A-Za-z0-9_\p{Han}@.-]{2,24}$`)

// validMemberName reports whether name is safe to use as a member key and as
// part of the binding/credential file paths.
func validMemberName(name string) bool {
	if !memberNamePattern.MatchString(name) || strings.Contains(name, "..") || strings.HasPrefix(name, ".") {
		return false
	}
	return !strings.EqualFold(name, "default") && !strings.EqualFold(name, "__ME__")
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
	Disabled bool
}

func (a *App) memberProfile(uid string) memberProfile {
	var disabled int64
	if e := a.db.QueryRow("SELECT disabled FROM member_profile WHERE user_id=?", uid).Scan(&disabled); e != nil {
		return memberProfile{}
	}
	return memberProfile{Disabled: disabled != 0}
}

// memberBlockedUID returns the denial reason for a non-admin user id, or "".
// Missing member_profile rows are treated as active so that pre-existing Emby
// users keep working.
func (a *App) memberBlockedUID(uid string) string {
	var disabled int64
	if e := a.db.QueryRow("SELECT disabled FROM member_profile WHERE user_id=?", uid).Scan(&disabled); e != nil {
		if errors.Is(e, sql.ErrNoRows) {
			return ""
		}
		// Fail closed: a database error must not lift a disable.
		return "账号状态查询失败"
	}
	if disabled != 0 {
		return "账号已被禁用"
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

func (a *App) setMemberDisabled(uid string, disabled bool) error {
	if _, e := a.db.Exec("INSERT INTO member_profile(user_id,created) VALUES(?,?) ON CONFLICT(user_id) DO NOTHING", uid, time.Now().Unix()); e != nil {
		return e
	}
	v := 0
	if disabled {
		v = 1
	}
	_, e := a.db.Exec("UPDATE member_profile SET disabled=? WHERE user_id=?", v, uid)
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

// UnmarshalJSON accepts bound_at written either as an integer or as a float
// (the member portal historically stored time.time(), e.g. 1798172029.17).
// Rejecting floats would make the whole binding record look corrupt and hide
// every library from the member.
func (p *bindingProvider) UnmarshalJSON(data []byte) error {
	var raw struct {
		BoundAt json.RawMessage `json:"bound_at"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.BoundAt = 0
	if len(raw.BoundAt) == 0 || string(raw.BoundAt) == "null" {
		return nil
	}
	var f float64
	if err := json.Unmarshal(raw.BoundAt, &f); err == nil {
		p.BoundAt = int64(f)
		return nil
	}
	var s string
	if err := json.Unmarshal(raw.BoundAt, &s); err == nil {
		if n, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			p.BoundAt = int64(n)
			return nil
		}
	}
	return errors.New("无效的绑定时间")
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

// deleteMemberFiles removes all on-disk playback credentials for a deleted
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
		filepath.Join(m.dataDir, "qr-115", member+".json"),
		filepath.Join(m.dataDir, "qr-guangya", member+".json"),
		filepath.Join(m.dataDir, "locks", member+".lock"),
	} {
		if p != "" {
			_ = os.Remove(p)
		}
	}
	// The member portal keeps per-member encrypted credential history under
	// history/<member>/; drop the whole directory.
	_ = os.RemoveAll(filepath.Join(m.dataDir, "history", member))
}

func atomicPrivateFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".member-")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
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

// validate115CookieFormat checks that a pasted 115 cookie carries the fields
// the playback adapters require.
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

// memberRename moves playback credential files when an admin renames a user,
// so the adapters keep resolving the member by name.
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
