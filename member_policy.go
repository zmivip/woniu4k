package main

import (
	"encoding/json"
	"sort"
	"strings"
)

const (
	member115LibraryPrefix = "115-"
	memberGYLibraryPrefix  = "光鸭-"
)

// ---- Provider-scoped library visibility ----

// memberAllowedLibrarySet reports which libraries u may see and whether
// library access is restricted at all. Administrators, the first admin and
// API keys keep unrestricted access. Regular members only see libraries whose
// name starts with "115-" (when 115 is bound) or "光鸭-" (when Guangya is
// bound); disabled accounts see none.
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
		// Playback credentials not configured: keep legacy unrestricted behavior.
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
	if u.API || u.Admin || u.First || a.db == nil {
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
