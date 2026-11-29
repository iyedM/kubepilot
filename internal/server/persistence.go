// Package server — Crash-safe, zero-CGO JSONL incident store persistence.
//
// When Config.StorePath is configured (e.g. --store-path /data/incidents.jsonl),
// KubePilot reloads historical IncidentRecords on startup and atomically
// snapshots the bounded incident ring buffer via write-temp + fsync + os.Rename
// on updates. This avoids unbounded disk growth while guaranteeing zero torn
// files across pod restarts or node crashes.
package server

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const maxJSONLLineBytes = 8 * 1024 * 1024 // 8 MiB per serialized IncidentRecord

func (s *Server) loadFromStorePath() error {
	path := strings.TrimSpace(s.cfg.StorePath)
	if path == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("open incident store %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), maxJSONLLineBytes)

	var loaded []IncidentRecord
	var maxSeq int64
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var rec IncidentRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			// Skip malformed lines gracefully so a manually edited store never prevents startup.
			continue
		}
		loaded = append(loaded, rec)
		if n := parseAutoIncidentSeq(rec.ID); n > maxSeq {
			maxSeq = n
		}
		if len(loaded) >= s.cfg.MaxIncidents {
			break
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("scan incident store %s: %w", path, err)
	}

	s.mu.Lock()
	s.incidents = loaded
	if maxSeq > s.seq {
		s.seq = maxSeq
	}
	s.mu.Unlock()
	return nil
}

func (s *Server) persistStoreSnapshot() error {
	path := strings.TrimSpace(s.cfg.StorePath)
	if path == "" {
		return nil
	}

	s.persistMu.Lock()
	defer s.persistMu.Unlock()

	snapshotList := s.ListIncidents()

	dir := filepath.Dir(path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("mkdir store dir %s: %w", dir, err)
		}
	}

	tmpFile, err := os.CreateTemp(dir, ".kubepilot-store-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp store in %s: %w", dir, err)
	}
	tmpPath := tmpFile.Name()
	_ = tmpFile.Chmod(0o600)

	enc := json.NewEncoder(tmpFile)
	for _, rec := range snapshotList {
		if err := enc.Encode(rec); err != nil {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
			return fmt.Errorf("encode incident %s: %w", rec.ID, err)
		}
	}

	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("fsync temp store %s: %w", tmpPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("close temp store %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("atomic rename %s -> %s: %w", tmpPath, path, err)
	}
	return nil
}

func parseAutoIncidentSeq(id string) int64 {
	if !strings.HasPrefix(id, "inc-") {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimPrefix(id, "inc-"), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}
