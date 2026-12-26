package main

import (
	"io"
	"log"
)

// closeQuietly closes a read-only resource (HTTP response body, SELECT rows,
// read-only file) whose close error cannot change the outcome.
func closeQuietly(c io.Closer) {
	if c != nil {
		_ = c.Close()
	}
}

// logErr logs a non-fatal failure that must not change the request outcome.
func logErr(op string, err error) {
	if err != nil {
		log.Printf("%s: %v", op, err)
	}
}
