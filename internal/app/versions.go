package app

import (
	"net/http"
	"path/filepath"
)

// Stable identity, independent of video encoding. Unknown episodes stay separate.
const versionExpr = "media_version_key_v2(kind,path,name,year,season,episode,id)"

// versionGrouping returns a SQL expression from a closed set: the constant
// versionExpr (optionally suffixed with lib/path) or the literal column "id".
// Callers may concatenate the result into SQL because it never contains
// request data. TestVersionGroupingClosedSet pins the allowed values.
func (a *App) versionGrouping() string {
	if a.defaultOn("merge_versions_libraries") {
		return versionExpr
	}
	if a.defaultOn("merge_versions_folder") {
		return versionExpr + "||':'||lib||':'||CASE WHEN kind='Series' THEN path ELSE regexp_replace(path,'/[^/]*$','') END"
	}
	return "id"
}

// mergeWhere narrows where to one representative per version group. where
// must be internal SQL using ? placeholders only; args are passed through
// unchanged.
func (a *App) mergeWhere(where string, args Args) (string, Args) {
	group := a.versionGrouping()
	if group == "id" {
		return where, args
	}
	// Choose representatives inside the filtered set, preserving library/search scope.
	return "id IN (SELECT DISTINCT ON (" + group + ") id FROM items WHERE " + where + " ORDER BY " + group + ",id)", args
}
func (a *App) versions(x Item) []Item {
	if x.URL == "" {
		return []Item{x}
	}
	group := a.versionGrouping()
	rows, e := a.db.Query("SELECT "+cols+" FROM items WHERE "+group+"=(SELECT "+group+" FROM items WHERE id=?) AND url<>'' ORDER BY id", x.ID)
	if e != nil {
		return []Item{x}
	}
	defer closeQuietly(rows)
	out := []Item{x}
	for rows.Next() {
		v, e := readItem(rows)
		if e != nil {
			return []Item{x}
		}
		if v.ID != x.ID {
			out = append(out, v)
		}
	}
	if rows.Err() != nil {
		return []Item{x}
	}
	return out
}
func (a *App) versionSources(x Item, r *http.Request, u User, display bool) []M {
	out := []M{}
	versions := []Item{x}
	if !u.API {
		versions = a.versions(x)
	}
	for _, v := range versions {
		if !a.memberSeeLibrary(u, v.Lib) {
			continue
		}
		m := a.viewerSource(v, r, u)
		m["Name"] = filepath.Base(v.Path)
		m["ItemId"] = v.ID
		m["LibraryId"] = v.Lib
		out = append(out, m)
	}
	return out
}
