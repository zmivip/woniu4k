package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var playbackErrorLogMu sync.Mutex

type playbackErrorRecord struct {
	Time     string `json:"time"`
	UserID   string `json:"user_id,omitempty"`
	User     string `json:"user,omitempty"`
	Provider string `json:"provider,omitempty"`
	Source   string `json:"source"`
	ItemID   string `json:"item_id,omitempty"`
	FileID   string `json:"file_id,omitempty"`
	Status   int    `json:"status,omitempty"`
	Error    string `json:"error"`
}

func playbackErrorValue(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) > limit {
		return value[:limit]
	}
	return value
}

func logPlaybackError(userID, user, provider, source, itemID, fileID string, status int, reason string) {
	record := playbackErrorRecord{
		Time:     time.Now().Format(time.RFC3339),
		UserID:   playbackErrorValue(userID, 64),
		User:     playbackErrorValue(user, 64),
		Provider: playbackErrorValue(provider, 16),
		Source:   playbackErrorValue(source, 16),
		ItemID:   playbackErrorValue(itemID, 128),
		FileID:   playbackErrorValue(fileID, 128),
		Status:   status,
		Error:    playbackErrorValue(reason, 64),
	}
	if record.UserID == "" && record.User == "" && record.ItemID == "" && record.FileID == "" {
		return
	}
	data, err := json.Marshal(record)
	if err != nil {
		return
	}
	path := os.Getenv("PLAYBACK_ERROR_LOG")
	if path == "" {
		return
	}
	playbackErrorLogMu.Lock()
	defer playbackErrorLogMu.Unlock()
	if err = os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0640)
	if err != nil {
		return
	}
	defer func() { _ = file.Close() }()
	_, _ = file.Write(append(data, '\n'))
}
