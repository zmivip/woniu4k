package app

import (
	"net/url"
	"os"
	"strings"
)

// corsOriginAllowed reports whether origin may receive CORS headers. Native
// clients do not send Origin and need no CORS; browsers only get explicit
// headers for allowlisted origins:
//   - emby-local://app (official desktop client)
//   - the origin of PORTAL_URL (EmbyHub user portal)
//   - comma-separated origins in CORS_ORIGINS ("*" explicitly re-enables any)
func corsOriginAllowed(origin string) bool {
	origin = strings.TrimRight(strings.TrimSpace(origin), "/")
	if origin == "" {
		return false
	}
	if origin == "emby-local://app" {
		return true
	}
	allowed := map[string]bool{}
	if raw := strings.TrimSpace(os.Getenv("CORS_ORIGINS")); raw != "" {
		for _, entry := range strings.Split(raw, ",") {
			entry = strings.TrimRight(strings.TrimSpace(entry), "/")
			if entry == "*" {
				return true
			}
			if entry != "" {
				allowed[entry] = true
			}
		}
	}
	if p := strings.TrimSpace(os.Getenv("PORTAL_URL")); p != "" {
		if u, err := url.Parse(p); err == nil && u.Scheme != "" && u.Host != "" {
			allowed[u.Scheme+"://"+u.Host] = true
		}
	}
	return allowed[origin]
}
