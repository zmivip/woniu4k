package app

// Chinese text must use the original title; transliteration is only needed for ASCII initials.
func isInitialsQuery(s string) bool {
	for _, ch := range s {
		if !(ch >= 'a' && ch <= 'z' || ch >= 'A' && ch <= 'Z' || ch >= '0' && ch <= '9') {
			return false
		}
	}
	return s != ""
}
