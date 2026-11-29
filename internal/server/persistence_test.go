package server

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/iyedM/kubepilot/internal/snapshot"
)

func TestStorePathPersistenceReloadAndSequenceContinuity(t *testing.T) {
	tmpDir := t.TempDir()
	storeFile := filepath.Join(tmpDir, "state", "incidents.jsonl")

	srv1 := New(Config{
		StorePath:    storeFile,
		MaxIncidents: 50,
	})

	first := srv1.RecordIncident(IncidentRecord{
		Namespace: "genai",
		Report: snapshot.Report{
			Status: snapshot.StatusDiagnosed,
			TopCauses: []snapshot.Finding{{
				Rule:       "cpu-throttling",
				Cause:      snapshot.CauseCPUThrottling,
				Confidence: 0.92,
				Summary:    "throttled",
			}},
		},
	})
	second := srv1.RecordIncident(IncidentRecord{
		Namespace: "genai",
		Report:    snapshot.Report{Status: snapshot.StatusUnknown},
	})
	if first.ID != "inc-0001" || second.ID != "inc-0002" {
		t.Fatalf("unexpected auto IDs: first=%q second=%q", first.ID, second.ID)
	}

	// Verify 0600 permissions and no leftover temp files.
	info, err := os.Stat(storeFile)
	if err != nil {
		t.Fatalf("stat persisted store: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 store permissions, got %o", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(filepath.Dir(storeFile))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("unexpected leftover temp file %q", e.Name())
		}
	}

	// Simulate pod restart: new Server instance reloads from storeFile and continues seq at inc-0003.
	srv2 := New(Config{
		StorePath:    storeFile,
		MaxIncidents: 50,
	})
	reloaded := srv2.ListIncidents()
	if len(reloaded) != 2 {
		t.Fatalf("expected 2 reloaded incidents after restart, got %d", len(reloaded))
	}
	third := srv2.RecordIncident(IncidentRecord{
		Namespace: "genai",
		Report:    snapshot.Report{Status: snapshot.StatusUnknown},
	})
	if third.ID != "inc-0003" {
		t.Fatalf("expected post-restart sequence to resume at inc-0003, got %q", third.ID)
	}

	// Concurrent persistence stress test under -race.
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv2.RecordIncident(IncidentRecord{
				Namespace: "genai",
				Report:    snapshot.Report{Status: snapshot.StatusUnknown},
			})
		}()
	}
	wg.Wait()

	srv3 := New(Config{StorePath: storeFile, MaxIncidents: 50})
	if got := len(srv3.ListIncidents()); got != 15 {
		t.Fatalf("expected 15 persisted incidents after concurrent writes, got %d", got)
	}
}
