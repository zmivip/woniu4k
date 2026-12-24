package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	member115LibraryPrefix = "115-"
	memberGYLibraryPrefix  = "光鸭-"
	memberStatusTTL        = 6 * time.Hour
)

// Upstream endpoints are variables so tests can point them at local servers.
var (
	member115BaseInfoURL = "https://passportapi.115.com/app/1.0/web/26.0/user/base_info"
	memberGyAssetsURL    = "https://api.guangyapan.com/assets/v1/get_assets"
)

// ---- Provider-scoped library visibility ----

// memberAllowedLibrarySet reports which libraries u may see and whether
// library access is restricted at all. Administrators, the first admin and
// API keys keep unrestricted access. Regular members only see libraries whose
// name starts with "115-" (when 115 is bound) or "光鸭-" (when Guangya is
// bound); expired or disabled accounts see none.
type userFolderPolicy struct {
	EnableAll bool
	Folders   map[string]bool
}

// userFolderPolicy reads the per-user library policy written by the
// Emby-compatible POST /Users/{id}/Policy endpoint.
func (a *App) userFolderPolicy(uid string) (userFolderPolicy, bool) {
	var enableAll int64
	var raw string
	if e := a.db.QueryRow("SELECT enable_all,folders FROM user_folder_policy WHERE user_id=?", uid).Scan(&enableAll, &raw); e != nil {
		return userFolderPolicy{}, false
	}
	p := userFolderPolicy{EnableAll: enableAll != 0, Folders: map[string]bool{}}
	var list []string
	if json.Unmarshal([]byte(raw), &list) == nil {
		for _, id := range list {
			if id != "" {
				p.Folders[id] = true
			}
		}
	}
	return p, true
}

// baseMemberAllowedLibrarySet applies the built-in member library rules
// (provider bindings and account state) without per-user folder overrides.
func (a *App) baseMemberAllowedLibrarySet(u User) (map[string]bool, bool) {
	allowed := map[string]bool{}
	if u.API || u.Admin || u.First {
		return nil, false
	}
	if a.member == nil {
		// Membership center not configured: keep legacy unrestricted behavior.
		return nil, false
	}
	if a.memberBlockedUID(u.ID) != "" {
		return allowed, true
	}
	rec, _ := a.member.readBinding(u.Name)
	_, has115 := rec.Providers["115"]
	_, hasGY := rec.Providers["guangya"]
	if !has115 && !hasGY {
		return allowed, true
	}
	rows, err := a.db.Query("SELECT id,name FROM libraries")
	if err != nil {
		return allowed, true
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) != nil {
			continue
		}
		if (has115 && strings.HasPrefix(name, member115LibraryPrefix)) || (hasGY && strings.HasPrefix(name, memberGYLibraryPrefix)) {
			allowed[id] = true
		}
	}
	return allowed, true
}

// memberAllowedLibrarySet adds the per-user folder policy (set through the
// Emby-compatible /Users/{id}/Policy endpoint) on top of the built-in rules.
// A folder policy can only narrow visibility, never widen it.
func (a *App) memberAllowedLibrarySet(u User) (map[string]bool, bool) {
	base, restricted := a.baseMemberAllowedLibrarySet(u)
	if u.API || u.Admin || u.First {
		return base, restricted
	}
	pol, hasPol := a.userFolderPolicy(u.ID)
	if !hasPol || pol.EnableAll || len(pol.Folders) == 0 {
		return base, restricted
	}
	out := map[string]bool{}
	if !restricted {
		for id := range pol.Folders {
			out[id] = true
		}
		return out, true
	}
	for id := range base {
		if pol.Folders[id] {
			out[id] = true
		}
	}
	return out, true
}

// memberSeeLibrary returns whether the given library id is visible to u.
func (a *App) memberSeeLibrary(u User, lib string) bool {
	set, restricted := a.memberAllowedLibrarySet(u)
	if !restricted {
		return true
	}
	return set[lib]
}

func memberScopeLibraries(where string, args []any, allowed map[string]bool) (string, []any) {
	if len(allowed) == 0 {
		return where + " AND 0=1", args
	}
	ids := make([]string, 0, len(allowed))
	for id := range allowed {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	where += " AND lib IN (" + strings.TrimRight(strings.Repeat("?,", len(ids)), ",") + ")"
	for _, id := range ids {
		args = append(args, id)
	}
	return where, args
}

// librariesFor filters the full library list for u.
func (a *App) librariesFor(u User) []M {
	all := a.libraries()
	set, restricted := a.memberAllowedLibrarySet(u)
	if !restricted {
		return all
	}
	out := make([]M, 0, len(all))
	for _, lib := range all {
		if id, ok := lib["Id"].(string); ok && set[id] {
			out = append(out, lib)
		}
	}
	return out
}

// libraryDTOsFor filters library DTOs for u.
func (a *App) libraryDTOsFor(u User) []M {
	all := a.libraryDTOs()
	set, restricted := a.memberAllowedLibrarySet(u)
	if !restricted {
		return all
	}
	out := make([]M, 0, len(all))
	for _, lib := range all {
		if id, ok := lib["Id"].(string); ok && set[id] {
			out = append(out, lib)
		}
	}
	return out
}

// ---- Provider membership status (best-effort, 6h cache) ----

type memberStatusEntry struct {
	value M
	at    time.Time
}

func memberStatusKey(member, provider string) string {
	return member + "|" + provider
}

func copyStatusM(in M) M {
	out := make(M, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// statusCached returns a non-expired cached provider status (or nil).
func (m *memberCenter) statusCached(member, provider string) M {
	m.statusMu.Lock()
	defer m.statusMu.Unlock()
	if m.statusCache == nil {
		return nil
	}
	ent, ok := m.statusCache[memberStatusKey(member, provider)]
	if !ok || time.Since(ent.at) >= memberStatusTTL {
		return nil
	}
	return copyStatusM(ent.value)
}

func (m *memberCenter) clearStatusCache() {
	m.statusMu.Lock()
	m.statusCache = map[string]memberStatusEntry{}
	m.statusMu.Unlock()
}

func (m *memberCenter) statusStore(member, provider string, v M) {
	if v == nil {
		v = M{"status": "unknown"}
	}
	m.statusMu.Lock()
	if m.statusCache == nil {
		m.statusCache = map[string]memberStatusEntry{}
	}
	m.statusCache[memberStatusKey(member, provider)] = memberStatusEntry{value: copyStatusM(v), at: time.Now()}
	m.statusMu.Unlock()
}

// queueStatus schedules one background refresh per member/provider.
func (m *memberCenter) queueStatus(member, provider string) {
	key := memberStatusKey(member, provider)
	m.statusMu.Lock()
	if m.statusPending == nil {
		m.statusPending = map[string]bool{}
	}
	if m.statusPending[key] {
		m.statusMu.Unlock()
		return
	}
	m.statusPending[key] = true
	if m.statusSem == nil {
		m.statusSem = make(chan struct{}, 8)
	}
	sem := m.statusSem
	m.statusMu.Unlock()
	go func() {
		sem <- struct{}{}
		defer func() {
			<-sem
			m.statusMu.Lock()
			delete(m.statusPending, key)
			m.statusMu.Unlock()
		}()
		m.statusStore(member, provider, m.queryProviderStatus(member, provider))
	}()
}

// memberProviderStatuses returns status metadata for both providers without
// exposing credential values. Bound providers are refreshed asynchronously
// and cached for 6 hours; refresh clears the cache first.
func (a *App) memberProviderStatuses(member string, refresh bool) M {
	out := M{
		"115":     M{"status": "unbound"},
		"guangya": M{"status": "unbound"},
	}
	if a.member == nil || !validMemberName(member) {
		return out
	}
	if refresh {
		a.member.clearStatusCache()
	}
	rec, _ := a.member.readBinding(member)
	for _, prov := range []string{"115", "guangya"} {
		if _, bound := rec.Providers[prov]; !bound {
			continue
		}
		if c := a.member.statusCached(member, prov); c != nil {
			out[prov] = c
		} else {
			a.member.queueStatus(member, prov)
			out[prov] = M{"status": "checking"}
		}
	}
	return out
}

func (m *memberCenter) queryProviderStatus(member, provider string) M {
	var v M
	switch provider {
	case "115":
		v = m.query115Membership(member)
	case "guangya":
		v = m.queryGuangyaMembership(member)
	default:
		v = M{"status": "unknown"}
	}
	if v == nil {
		v = M{"status": "unknown"}
	}
	return v
}

func memberToNum(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case float32:
		return float64(t), true
	case int:
		return float64(t), true
	case int64:
		return float64(t), true
	case json.Number:
		f, err := t.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

func (m *memberCenter) loadStored115Cookie(member string) (string, error) {
	if !validMemberName(member) {
		return "", errors.New("invalid member")
	}
	path := m.cookie115Path(member)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 131072 {
		return "", errors.New("cookie unavailable")
	}
	if len(m.cookieKey) < 16 {
		return "", errors.New("credential key unavailable")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return decode115Cookie(m.cookieKey, raw)
}

// query115Membership mirrors provider_membership.py::_query_115.
func (m *memberCenter) query115Membership(member string) M {
	cookie, err := m.loadStored115Cookie(member)
	if err != nil || strings.TrimSpace(cookie) == "" {
		return M{"status": "unknown"}
	}
	endpoint := member115BaseInfoURL
	sep := "?"
	if strings.Contains(endpoint, "?") {
		sep = "&"
	}
	req, err := http.NewRequest(http.MethodGet, endpoint+sep+"_t="+strconv.FormatInt(time.Now().UnixMilli(), 10), nil)
	if err != nil {
		return M{"status": "unknown"}
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("User-Agent", ua115)
	req.Header.Set("Referer", "https://115.com/")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	resp, err := m.client.Do(req)
	if err != nil {
		return M{"status": "unknown"}
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return M{"status": "expired"}
	}
	if resp.StatusCode != http.StatusOK {
		return M{"status": "unknown"}
	}
	var body map[string]any
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<18)).Decode(&body) != nil || body == nil {
		return M{"status": "unknown"}
	}
	if state, ok := memberToNum(body["state"]); !ok || state != 1 {
		if errno, ok := memberToNum(body["errno"]); ok && (errno == 40101032 || errno == 40101035) {
			return M{"status": "expired"}
		}
		return M{"status": "unknown"}
	}
	data, _ := body["data"].(map[string]any)
	if data == nil {
		return M{"status": "unknown"}
	}
	vipInfo, _ := data["vip_info"].(map[string]any)
	level := ""
	if vipInfo != nil {
		level = strings.TrimSpace(toString(vipInfo["level_name"]))
	}
	if level == "" {
		level = strings.TrimSpace(toString(data["vip"]))
	}
	if level == "" {
		return M{"status": "unknown"}
	}
	switch level {
	case "原石用户", "非会员", "普通用户":
		return M{"status": "non_vip", "level": level}
	}
	out := M{"status": "vip", "level": level}
	if vipInfo != nil {
		if exp := strings.TrimSpace(toString(vipInfo["expire_date"])); exp != "" {
			out["expire"] = exp
		}
	}
	return out
}

func (m *memberCenter) loadStoredGY(member string) (map[string]string, string, string, bool) {
	if !validMemberName(member) {
		return nil, "", "", false
	}
	path := m.gyCredentialPath(member)
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > 262144 {
		return nil, "", "", false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", "", false
	}
	var record gyCredentialFile
	if json.Unmarshal(raw, &record) != nil {
		return nil, "", "", false
	}
	token := record.Tokens["access_token"]
	if token == "" || len(token) > 16384 || strings.ContainsAny(token, "\r\n") {
		return nil, "", "", false
	}
	refresh := record.Tokens["refresh_token"]
	if len(refresh) > 16384 || strings.ContainsAny(refresh, "\r\n") {
		refresh = ""
	}
	headers := gyDeviceHeaders()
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
	for k, v := range record.State.Headers {
		if !allowed[strings.ToLower(k)] || len(v) >= 512 || strings.ContainsAny(v, "\r\n") {
			continue
		}
		if name, ok := canonical[strings.ToLower(k)]; ok {
			headers[name] = v
		}
	}
	headers["X-Client-Id"] = gyClient
	return headers, token, refresh, true
}

func (m *memberCenter) gyAssets(headers map[string]string, token string) (int, map[string]any) {
	req, err := http.NewRequest(http.MethodPost, memberGyAssetsURL, strings.NewReader("{}"))
	if err != nil {
		return 0, nil
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("dt", "4")
	resp, err := m.client.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, nil
	}
	var body map[string]any
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body) != nil {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, body
}

func (m *memberCenter) refreshGYToken(headers map[string]string, refresh string) string {
	if refresh == "" {
		return ""
	}
	payload, _ := json.Marshal(M{"grant_type": "refresh_token", "refresh_token": refresh, "client_id": gyClient})
	req, err := http.NewRequest(http.MethodPost, gyTokenURL, strings.NewReader(string(payload)))
	if err != nil {
		return ""
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var body map[string]any
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<18)).Decode(&body) != nil {
		return ""
	}
	if tok, ok := body["access_token"].(string); ok && tok != "" && len(tok) <= 16384 && !strings.ContainsAny(tok, "\r\n") {
		return tok
	}
	return ""
}

// queryGuangyaMembership mirrors provider_membership.py::_query_guangya.
func (m *memberCenter) queryGuangyaMembership(member string) M {
	headers, token, refresh, ok := m.loadStoredGY(member)
	if !ok {
		return M{"status": "unknown"}
	}
	status, body := m.gyAssets(headers, token)
	if status == http.StatusUnauthorized || status == http.StatusForbidden {
		token = m.refreshGYToken(headers, refresh)
		if token == "" {
			return M{"status": "expired"}
		}
		status, body = m.gyAssets(headers, token)
		if status == http.StatusUnauthorized || status == http.StatusForbidden {
			return M{"status": "expired"}
		}
	}
	if status != http.StatusOK || body == nil {
		return M{"status": "unknown"}
	}
	if raw, exists := body["code"]; exists && raw != nil {
		if n, ok := memberToNum(raw); !ok || n != 0 {
			return M{"status": "unknown"}
		}
	}
	data, _ := body["data"].(map[string]any)
	if data == nil {
		return M{"status": "unknown"}
	}
	vipStatus, hasVip := memberToNum(data["vipStatus"])
	svipStatus, hasSvip := memberToNum(data["svipStatus"])
	statusName := ""
	switch {
	case (hasVip && vipStatus == 2) || (hasSvip && svipStatus == 2):
		statusName = "vip"
	case (hasVip && vipStatus == 3) || (hasSvip && svipStatus == 3):
		statusName = "expired"
	case (hasVip && (vipStatus == 0 || vipStatus == 1)) || (hasSvip && (svipStatus == 0 || svipStatus == 1)):
		statusName = "non_vip"
	default:
		return M{"status": "unknown"}
	}
	out := M{"status": statusName}
	if ts, ok := memberToNum(data["vipExpireTime"]); ok && ts > 0 {
		out["expire"] = time.Unix(int64(ts), 0).In(time.FixedZone("CST", 8*3600)).Format("2006-01-02")
	}
	return out
}
