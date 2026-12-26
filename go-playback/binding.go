package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var bindingMu sync.Mutex

func cookieXOR(key, nonce, data []byte) []byte {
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
func decodeCookie(key, encrypted []byte) ([]byte, error) {
	raw, e := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encrypted)))
	if e != nil || len(raw) < 9 || len(key) == 0 {
		return nil, errors.New("invalid binding")
	}
	return cookieXOR(key, raw[:8], raw[8:]), nil
}
func atomicPrivate(path string, data []byte) error {
	f, e := os.CreateTemp(filepath.Dir(path), ".binding-")
	if e != nil {
		return e
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if e = f.Chmod(0600); e == nil {
		_, e = f.Write(data)
	}
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e != nil {
		return e
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), path)
}
func commitCookie(dir string, key []byte, member, cookie string, validate func(string) bool) error {
	bindingMu.Lock()
	defer bindingMu.Unlock()
	if !memberName.MatchString(member) || member == "default" || member == "__ME__" || len(key) == 0 || len(cookie) > 32768 || strings.ContainsAny(cookie, "\r\n") {
		return errors.New("invalid binding")
	}
	for _, field := range []string{"UID=", "CID=", "SEID="} {
		if !strings.Contains(cookie, field) {
			return errors.New("cookie missing fields")
		}
	}
	if !validate(cookie) {
		return errors.New("cookie validation failed; previous binding unchanged")
	}
	if e := os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	nonce := make([]byte, 8)
	if _, e := rand.Read(nonce); e != nil {
		return e
	}
	encrypted := []byte(base64.StdEncoding.EncodeToString(append(nonce, cookieXOR(key, nonce, []byte(cookie))...)))
	history := filepath.Join(dir, "history", member)
	if e := os.MkdirAll(history, 0700); e != nil {
		return e
	}
	if e := atomicPrivate(filepath.Join(history, time.Now().UTC().Format("20060102T150405.000000000")+".txt"), []byte(cookie)); e != nil {
		return e
	}
	return atomicPrivate(filepath.Join(dir, member+".ck.enc"), encrypted)
}
