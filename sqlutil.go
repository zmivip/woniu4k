package main

import "strings"

// placeholders returns n comma-separated bind markers ("?,?,?") for SQL IN
// lists. Every value stays a bound argument; request data is never
// interpolated into SQL text.
func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}
