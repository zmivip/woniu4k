package app

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// playbackActivityColumns is the Emby PlaybackActivity column order exposed
// to EmbyHub's SQLite-style custom queries. The PostgreSQL table uses folded
// lowercase names (unquoted SQL identifiers fold to lowercase in PostgreSQL),
// while responses must preserve the CamelCase names EmbyHub expects.
var playbackActivityColumns = []string{
	"Id", "UserId", "UserName", "ItemId", "ItemName", "PlayDuration", "DateCreated",
	"Client", "ClientName", "DeviceName", "RemoteEndPoint", "ItemType", "Location", "ISP",
}

func (a *App) playbackActivitySchema() error {
	_, e := a.db.Exec(`CREATE TABLE IF NOT EXISTS playbackactivity(
 id BIGSERIAL PRIMARY KEY,
 userid TEXT NOT NULL DEFAULT '',
 username TEXT NOT NULL DEFAULT '',
 itemid TEXT NOT NULL DEFAULT '',
 itemname TEXT NOT NULL DEFAULT '',
 playduration BIGINT NOT NULL DEFAULT 0,
 datecreated TEXT NOT NULL DEFAULT '',
 client TEXT NOT NULL DEFAULT '',
 clientname TEXT NOT NULL DEFAULT '',
 devicename TEXT NOT NULL DEFAULT '',
 remoteendpoint TEXT NOT NULL DEFAULT '',
 itemtype TEXT NOT NULL DEFAULT '',
 location TEXT NOT NULL DEFAULT '',
 isp TEXT NOT NULL DEFAULT '');
 CREATE INDEX IF NOT EXISTS playbackactivity_date ON playbackactivity(datecreated);
 CREATE INDEX IF NOT EXISTS playbackactivity_user ON playbackactivity(userid,datecreated);
 CREATE INDEX IF NOT EXISTS playbackactivity_item ON playbackactivity(itemid);`)
	return e
}

// ---- SQLite-style custom query translation ----

type sqlToken struct {
	kind byte // 'I' identifier, 'S' string literal, 'N' number, 'W' whitespace, 'P' punctuation
	text string
}

func tokenizeSQL(s string) ([]sqlToken, error) {
	var toks []sqlToken
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\'':
			j := i + 1
			closed := false
			for j < len(s) {
				if s[j] == '\'' {
					if j+1 < len(s) && s[j+1] == '\'' {
						j += 2
						continue
					}
					j++
					closed = true
					break
				}
				j++
			}
			if !closed {
				return nil, errors.New("SQL 字符串未闭合")
			}
			toks = append(toks, sqlToken{'S', s[i:j]})
			i = j
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			j := i + 1
			for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
				j++
			}
			toks = append(toks, sqlToken{'W', s[i:j]})
			i = j
		case isSQLIdentStart(c):
			j := i + 1
			for j < len(s) && isSQLIdentPart(s[j]) {
				j++
			}
			toks = append(toks, sqlToken{'I', s[i:j]})
			i = j
		case c >= '0' && c <= '9':
			j := i + 1
			for j < len(s) && ((s[j] >= '0' && s[j] <= '9') || s[j] == '.') {
				j++
			}
			toks = append(toks, sqlToken{'N', s[i:j]})
			i = j
		default:
			toks = append(toks, sqlToken{'P', string(c)})
			i++
		}
	}
	return toks, nil
}

func isSQLIdentStart(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isSQLIdentPart(c byte) bool {
	return isSQLIdentStart(c) || (c >= '0' && c <= '9') || c == '$'
}

func joinTokens(toks []sqlToken) string {
	var b strings.Builder
	for _, t := range toks {
		b.WriteString(t.text)
	}
	return b.String()
}

func trimTokens(toks []sqlToken) []sqlToken {
	for len(toks) > 0 && toks[0].kind == 'W' {
		toks = toks[1:]
	}
	for len(toks) > 0 && toks[len(toks)-1].kind == 'W' {
		toks = toks[:len(toks)-1]
	}
	return toks
}

func nextNonSpace(toks []sqlToken, i int) int {
	for i < len(toks) && toks[i].kind == 'W' {
		i++
	}
	return i
}

var forbiddenSQLKeywords = map[string]bool{
	"insert": true, "update": true, "delete": true, "drop": true, "alter": true,
	"create": true, "truncate": true, "grant": true, "revoke": true, "copy": true,
	"call": true, "do": true, "union": true, "intersect": true, "except": true,
	"vacuum": true, "analyze": true, "explain": true, "execute": true, "prepare": true,
	"begin": true, "commit": true, "rollback": true, "savepoint": true, "lock": true,
	"listen": true, "notify": true, "into": true, "merge": true,
}

func validateSQLTokens(toks []sqlToken) error {
	first := nextNonSpace(toks, 0)
	if first >= len(toks) || toks[first].kind != 'I' || !strings.EqualFold(toks[first].text, "select") {
		return errors.New("仅支持 SELECT 查询")
	}
	sawFrom := false
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.kind == 'P' {
			switch t.text {
			case ";":
				return errors.New("不支持多语句查询")
			case "?":
				return errors.New("不支持未替换的参数占位符")
			case "-":
				if i+1 < len(toks) && toks[i+1].kind == 'P' && toks[i+1].text == "-" {
					return errors.New("不支持 SQL 注释")
				}
			case "/":
				if i+1 < len(toks) && toks[i+1].kind == 'P' && toks[i+1].text == "*" {
					return errors.New("不支持 SQL 注释")
				}
			}
			continue
		}
		if t.kind != 'I' {
			continue
		}
		low := strings.ToLower(t.text)
		if forbiddenSQLKeywords[low] {
			return errors.New("不支持的 SQL 关键字: " + low)
		}
		if strings.HasPrefix(low, "pg_") || low == "information_schema" || low == "pg_catalog" {
			return errors.New("不支持的 SQL 对象: " + low)
		}
		if low == "from" || low == "join" {
			j := nextNonSpace(toks, i+1)
			if j >= len(toks) || toks[j].kind != 'I' || !strings.EqualFold(toks[j].text, "playbackactivity") {
				return errors.New("仅允许查询 PlaybackActivity")
			}
			if low == "from" {
				sawFrom = true
			}
		}
	}
	if !sawFrom {
		return errors.New("查询必须包含 FROM PlaybackActivity")
	}
	return nil
}

func splitTopLevel(toks []sqlToken, sep string) [][]sqlToken {
	var out [][]sqlToken
	depth := 0
	start := 0
	for i, t := range toks {
		if t.kind == 'P' {
			if t.text == "(" {
				depth++
			} else if t.text == ")" {
				depth--
			} else if depth == 0 && t.text == sep {
				out = append(out, trimTokens(toks[start:i]))
				start = i + 1
			}
		}
	}
	out = append(out, trimTokens(toks[start:]))
	return out
}

func findSelectFrom(toks []sqlToken) (int, int) {
	sel := -1
	for i, t := range toks {
		if t.kind == 'I' && strings.EqualFold(t.text, "select") {
			sel = i
			break
		}
	}
	if sel < 0 {
		return -1, -1
	}
	depth := 0
	for i := sel + 1; i < len(toks); i++ {
		t := toks[i]
		if t.kind == 'P' {
			if t.text == "(" {
				depth++
			} else if t.text == ")" {
				depth--
			}
		}
		if depth == 0 && t.kind == 'I' && strings.EqualFold(t.text, "from") {
			return sel, i
		}
	}
	return sel, -1
}

func unquoteSQLString(s string) (string, bool) {
	if len(s) < 2 || s[0] != '\'' || s[len(s)-1] != '\'' {
		return "", false
	}
	return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), true
}

func isStarItem(item []sqlToken) bool {
	if len(item) == 0 || item[len(item)-1].text != "*" {
		return false
	}
	for _, t := range item[:len(item)-1] {
		if t.kind == 'W' || t.kind == 'I' || (t.kind == 'P' && t.text == ".") {
			continue
		}
		return false
	}
	return true
}

func extractSelectColumns(toks []sqlToken) ([]string, error) {
	sel, from := findSelectFrom(toks)
	if sel < 0 || from < 0 {
		return nil, errors.New("无法解析 SELECT 列表")
	}
	inner := trimTokens(toks[sel+1 : from])
	if len(inner) > 0 && inner[0].kind == 'I' && strings.EqualFold(inner[0].text, "distinct") {
		inner = trimTokens(inner[1:])
	}
	items := splitTopLevel(inner, ",")
	cols := make([]string, 0, len(items))
	for _, item := range items {
		if len(item) == 0 {
			continue
		}
		if isStarItem(item) {
			cols = append(cols, playbackActivityColumns...)
			continue
		}
		depth := 0
		asIdx := -1
		for i, t := range item {
			if t.kind == 'P' {
				if t.text == "(" {
					depth++
				} else if t.text == ")" {
					depth--
				}
			}
			if depth == 0 && t.kind == 'I' && strings.EqualFold(t.text, "as") {
				asIdx = i
			}
		}
		name := ""
		if asIdx >= 0 {
			aliasToks := trimTokens(item[asIdx+1:])
			if len(aliasToks) == 0 {
				return nil, errors.New("SELECT 别名缺失")
			}
			switch aliasToks[0].kind {
			case 'I':
				name = aliasToks[0].text
			case 'S':
				s, ok := unquoteSQLString(aliasToks[0].text)
				if !ok || s == "" {
					return nil, errors.New("SELECT 别名无效")
				}
				name = s
			default:
				return nil, errors.New("SELECT 别名无效")
			}
		} else if len(item) == 1 && item[0].kind == 'I' {
			name = item[0].text
		} else if len(item) == 3 && item[0].kind == 'I' && item[1].kind == 'P' && item[1].text == "." && item[2].kind == 'I' {
			name = item[2].text
		} else {
			name = "column_" + strconv.Itoa(len(cols)+1)
		}
		cols = append(cols, name)
	}
	if len(cols) == 0 {
		return nil, errors.New("无法解析 SELECT 列")
	}
	return cols, nil
}

// augmentGroupBy adds bare selected columns to GROUP BY so SQLite-style
// queries that select non-aggregated columns (EmbyHub groups by ItemName but
// also selects ItemId/ItemType) remain valid in PostgreSQL.
func augmentGroupBy(toks []sqlToken) []sqlToken {
	sel, from := findSelectFrom(toks)
	if sel < 0 || from < 0 {
		return toks
	}
	groupIdx := -1
	depth := 0
	for i := from + 1; i < len(toks); i++ {
		t := toks[i]
		if t.kind == 'P' {
			if t.text == "(" {
				depth++
			} else if t.text == ")" {
				depth--
			}
			continue
		}
		if depth == 0 && t.kind == 'I' && strings.EqualFold(t.text, "group") {
			j := nextNonSpace(toks, i+1)
			if j < len(toks) && toks[j].kind == 'I' && strings.EqualFold(toks[j].text, "by") {
				groupIdx = j
				break
			}
		}
	}
	if groupIdx < 0 {
		return toks
	}
	endIdx := len(toks)
	depth = 0
scanGroup:
	for i := groupIdx + 1; i < len(toks); i++ {
		t := toks[i]
		if t.kind == 'P' {
			if t.text == "(" {
				depth++
			} else if t.text == ")" {
				depth--
			}
			continue
		}
		if depth == 0 && t.kind == 'I' {
			switch strings.ToLower(t.text) {
			case "order", "limit", "offset", "having", "union":
				endIdx = i
				break scanGroup
			}
		}
	}
	groupItems := splitTopLevel(trimTokens(toks[groupIdx+1:endIdx]), ",")
	groupSet := map[string]bool{}
	for _, g := range groupItems {
		groupSet[strings.ToLower(strings.TrimSpace(joinTokens(g)))] = true
	}
	inner := trimTokens(toks[sel+1 : from])
	if len(inner) > 0 && inner[0].kind == 'I' && strings.EqualFold(inner[0].text, "distinct") {
		inner = trimTokens(inner[1:])
	}
	var missing []string
	for _, item := range splitTopLevel(inner, ",") {
		if len(item) != 1 || item[0].kind != 'I' || isStarItem(item) {
			continue
		}
		name := item[0].text
		if groupSet[strings.ToLower(name)] {
			continue
		}
		groupSet[strings.ToLower(name)] = true
		missing = append(missing, name)
	}
	if len(missing) == 0 {
		return toks
	}
	insert := make([]sqlToken, 0, len(missing)*3)
	for _, name := range missing {
		insert = append(insert, sqlToken{'P', ","}, sqlToken{'W', " "}, sqlToken{'I', name})
	}
	prefixEnd := endIdx
	for prefixEnd > groupIdx+1 && toks[prefixEnd-1].kind == 'W' {
		prefixEnd--
	}
	out := make([]sqlToken, 0, len(toks)+len(insert)+1)
	out = append(out, toks[:prefixEnd]...)
	out = append(out, insert...)
	if endIdx < len(toks) {
		out = append(out, sqlToken{'W', " "})
	}
	out = append(out, toks[endIdx:]...)
	return out
}

func parseCall(toks []sqlToken, open int) (int, [][]sqlToken, error) {
	depth := 0
	var args [][]sqlToken
	var cur []sqlToken
	for i := open; i < len(toks); i++ {
		t := toks[i]
		if t.kind == 'P' && t.text == "(" {
			depth++
			if depth == 1 {
				continue
			}
			cur = append(cur, t)
			continue
		}
		if t.kind == 'P' && t.text == ")" {
			depth--
			if depth == 0 {
				args = append(args, trimTokens(cur))
				return i, args, nil
			}
			cur = append(cur, t)
			continue
		}
		if t.kind == 'P' && t.text == "," && depth == 1 {
			args = append(args, trimTokens(cur))
			cur = nil
			continue
		}
		cur = append(cur, t)
	}
	return 0, nil, errors.New("函数括号未闭合")
}

func sqliteNowDate(mods []string) (string, error) {
	t := time.Now()
	for _, m := range mods {
		m = strings.ToLower(strings.TrimSpace(m))
		if m == "" || m == "localtime" {
			continue
		}
		switch m {
		case "start of day":
			t = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
		case "start of month":
			t = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
		case "start of year":
			t = time.Date(t.Year(), 1, 1, 0, 0, 0, 0, t.Location())
		default:
			f := strings.Fields(m)
			if len(f) != 2 {
				return "", errors.New("不支持的 date() 修饰符: " + m)
			}
			n, err := strconv.Atoi(f[0])
			if err != nil {
				return "", errors.New("不支持的 date() 修饰符: " + m)
			}
			switch strings.TrimSuffix(f[1], "s") {
			case "day":
				t = t.AddDate(0, 0, n)
			case "month":
				t = t.AddDate(0, n, 0)
			case "year":
				t = t.AddDate(n, 0, 0)
			case "hour":
				t = t.Add(time.Duration(n) * time.Hour)
			case "minute":
				t = t.Add(time.Duration(n) * time.Minute)
			default:
				return "", errors.New("不支持的 date() 修饰符: " + m)
			}
		}
	}
	return t.Format("2006-01-02"), nil
}

func translateDateCall(args [][]sqlToken) (string, error) {
	if len(args) < 1 {
		return "", errors.New("date() 参数缺失")
	}
	first := strings.TrimSpace(joinTokens(args[0]))
	if unquoted, ok := unquoteSQLString(first); ok && strings.EqualFold(strings.TrimSpace(unquoted), "now") {
		mods := make([]string, 0, len(args)-1)
		for _, a := range args[1:] {
			s, ok := unquoteSQLString(strings.TrimSpace(joinTokens(a)))
			if !ok {
				return "", errors.New("不支持的 date() 参数")
			}
			mods = append(mods, s)
		}
		d, err := sqliteNowDate(mods)
		if err != nil {
			return "", err
		}
		return "'" + d + "'", nil
	}
	inner, err := translateTokens(args[0])
	if err != nil {
		return "", err
	}
	return "substr(replace(" + inner + ",'T',' '),1,10)", nil
}

func translateStrftimeCall(args [][]sqlToken) (string, error) {
	if len(args) < 2 {
		return "", errors.New("strftime() 参数缺失")
	}
	format, ok := unquoteSQLString(strings.TrimSpace(joinTokens(args[0])))
	if !ok {
		return "", errors.New("不支持的 strftime() 格式")
	}
	layouts := map[string]string{
		"%Y-%W":    "IYYY-IW",
		"%Y-%m":    "YYYY-MM",
		"%Y-%m-%d": "YYYY-MM-DD",
		"%Y":       "YYYY",
		"%m":       "MM",
		"%d":       "DD",
	}
	pgFormat, ok := layouts[format]
	if !ok {
		return "", errors.New("不支持的 strftime() 格式: " + format)
	}
	inner, err := translateTokens(args[1])
	if err != nil {
		return "", err
	}
	return "to_char(CAST(" + inner + " AS timestamp),'" + pgFormat + "')", nil
}

func translateTokens(toks []sqlToken) (string, error) {
	var out strings.Builder
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.kind == 'I' {
			low := strings.ToLower(t.text)
			if low == "rowid" {
				out.WriteString("id")
				continue
			}
			if low == "like" {
				out.WriteString("ILIKE")
				continue
			}
			if low == "date" || low == "strftime" {
				j := nextNonSpace(toks, i+1)
				if j < len(toks) && toks[j].kind == 'P' && toks[j].text == "(" {
					end, args, err := parseCall(toks, j)
					if err != nil {
						return "", err
					}
					var repl string
					if low == "date" {
						repl, err = translateDateCall(args)
					} else {
						repl, err = translateStrftimeCall(args)
					}
					if err != nil {
						return "", err
					}
					out.WriteString(repl)
					i = end
					continue
				}
			}
		}
		out.WriteString(t.text)
	}
	return out.String(), nil
}

func translatePlaybackSQL(raw string) (string, []string, error) {
	toks, err := tokenizeSQL(raw)
	if err != nil {
		return "", nil, err
	}
	if err := validateSQLTokens(toks); err != nil {
		return "", nil, err
	}
	cols, err := extractSelectColumns(toks)
	if err != nil {
		return "", nil, err
	}
	toks = augmentGroupBy(toks)
	sqlText, err := translateTokens(toks)
	if err != nil {
		return "", nil, err
	}
	return sqlText, cols, nil
}

func normalizeSQLValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case []byte:
		s := string(x)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return json.Number(s)
		}
		return s
	case time.Time:
		return x.Format("2006-01-02 15:04:05")
	default:
		return x
	}
}

func (a *App) compatSubmitCustomQuery(w http.ResponseWriter, r *http.Request, u User) {
	if r.Method != http.MethodPost {
		fail(w, 405, "POST required")
		return
	}
	if !u.Admin && !u.API {
		fail(w, 403, "需要管理员或API密钥")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var b struct {
		CustomQueryString string
	}
	if !body(w, r, &b) {
		return
	}
	raw := strings.TrimSpace(b.CustomQueryString)
	if raw == "" {
		fail(w, 400, "CustomQueryString required")
		return
	}
	sqlText, cols, err := translatePlaybackSQL(raw)
	if err != nil {
		fail(w, 400, err.Error())
		return
	}
	rows, err := a.db.Query(sqlText)
	if err != nil {
		log.Printf("custom query failed: %v; sql=%s", err, sqlText)
		fail(w, 400, "查询失败")
		return
	}
	defer closeQuietly(rows)
	dbCols, err := rows.Columns()
	if err != nil {
		fail(w, 500, "查询失败")
		return
	}
	if len(cols) != len(dbCols) {
		log.Printf("custom query column mismatch: parsed=%v db=%v sql=%s", cols, dbCols, sqlText)
		fail(w, 400, "查询列解析失败")
		return
	}
	results := make([][]any, 0, 64)
	const maxRows = 10000
	for rows.Next() {
		vals := make([]any, len(dbCols))
		ptrs := make([]any, len(dbCols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			fail(w, 500, "查询失败")
			return
		}
		out := make([]any, len(vals))
		for i, v := range vals {
			out[i] = normalizeSQLValue(v)
		}
		results = append(results, out)
		if len(results) >= maxRows {
			break
		}
	}
	if err := rows.Err(); err != nil {
		fail(w, 500, "查询失败")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	respond(w, M{"columns": cols, "results": results})
}

// ---- Emby /System/ActivityLog/Entries ----

func nonEmptyJoin(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, " · ")
}

func activityLogDTO(v activityEntry) M {
	date := v.Updated.UTC().Format("2006-01-02T15:04:05.000000000Z")
	typ, name, severity := "Activity", v.Name, "Info"
	overview := ""
	userID, itemID := v.UserID, v.ItemID
	username := v.Username
	if username == "" {
		username = "用户"
	}
	switch v.Category {
	case "playback":
		switch v.State {
		case "login":
			typ, name = "UserAuthenticated", "用户登录"
			overview = nonEmptyJoin(username+" "+v.Name, v.IP, v.Device)
			itemID = ""
		case "complete":
			typ, name = "VideoPlaybackStopped", "播放结束"
			overview = nonEmptyJoin(username + " 停止播放 " + v.Name)
		default:
			typ, name = "VideoPlayback", "正在播放"
			overview = nonEmptyJoin(username + " 开始播放 " + v.Name)
		}
	case "warning":
		typ, name, severity = "AuthenticationFailure", "用户验证失败", "Warn"
		overview = nonEmptyJoin(v.Username, v.Name, v.Error, v.IP, v.Device, v.Client)
	case "error":
		typ, name, severity = "Error", "错误", "Error"
		if v.Name != "" {
			name = v.Name
		}
		overview = nonEmptyJoin(v.Name, v.Error, v.Current)
	case "scan":
		typ, name = "LibraryScan", "媒体库扫描"
		overview = nonEmptyJoin(v.Name, v.Current)
	case "update":
		typ, name = "LibraryScan", "媒体库更新"
		overview = nonEmptyJoin(v.Name, v.Current)
	case "probe":
		typ, name = "Probe", "媒体信息提取"
		overview = nonEmptyJoin(v.Name, v.Current)
	case "redirect":
		typ, name = "PlaybackRedirect", "播放重定向"
		overview = nonEmptyJoin(v.Name, v.Current)
	default:
		if name == "" {
			name = v.Category
		}
		overview = nonEmptyJoin(name, v.Error)
	}
	if name == "" {
		name = "活动"
	}
	if overview == "" {
		overview = name
	}
	return M{
		"Id": v.Started.UnixNano(), "Name": name, "Overview": overview, "ShortOverview": overview,
		"Type": typ, "ItemId": itemID, "Date": date, "UserId": userID, "Severity": severity,
	}
}

func (a *App) compatActivityLog(w http.ResponseWriter, r *http.Request, u User) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		fail(w, 405, "GET required")
		return
	}
	if !u.Admin && !u.API {
		fail(w, 403, "需要管理员或API密钥")
		return
	}
	start, limit := 0, 1000
	if s := q(r, "StartIndex"); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 0 {
			fail(w, 400, "InvalidQuery")
			return
		}
		start = v
	}
	if s := q(r, "Limit"); s != "" {
		v, err := strconv.Atoi(s)
		if err != nil || v < 0 || v > 1000 {
			fail(w, 400, "InvalidQuery")
			return
		}
		limit = v
	}
	var minDate time.Time
	if s := q(r, "MinDate"); s != "" {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			t, err = time.Parse(time.RFC3339, s)
		}
		if err != nil {
			fail(w, 400, "InvalidQuery")
			return
		}
		minDate = t
	}
	hasUser := strings.ToLower(q(r, "HasUserId"))
	a.activity.mu.Lock()
	snapshot := make([]activityEntry, 0, len(a.activity.entries))
	for _, v := range a.activity.entries {
		if v.Hidden {
			continue
		}
		snapshot = append(snapshot, *v)
	}
	a.activity.mu.Unlock()
	sort.SliceStable(snapshot, func(i, j int) bool {
		if snapshot[i].Updated.Equal(snapshot[j].Updated) {
			return snapshot[i].Started.After(snapshot[j].Started)
		}
		return snapshot[i].Updated.After(snapshot[j].Updated)
	})
	filtered := make([]activityEntry, 0, len(snapshot))
	for _, v := range snapshot {
		if !minDate.IsZero() && v.Updated.Before(minDate) {
			continue
		}
		if hasUser == "true" || hasUser == "false" {
			want := hasUser == "true"
			if (v.UserID != "") != want {
				continue
			}
		}
		filtered = append(filtered, v)
	}
	total := len(filtered)
	if start > total {
		start = total
	}
	end := start + limit
	if end > total {
		end = total
	}
	items := make([]M, 0, end-start)
	for _, v := range filtered[start:end] {
		items = append(items, activityLogDTO(v))
	}
	w.Header().Set("Cache-Control", "no-store")
	respond(w, M{"Items": items, "TotalRecordCount": total})
}
