package watch

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/Sriram-PR/doc-scraper/v2/pkg/utils"
)

const (
	// legacyStateFileName held every site in one file, which two processes
	// sharing a state_dir overwrote. It is imported, never written.
	legacyStateFileName = "watch_state.json"
	siteStateDirName    = "watch"
)

// failedRetryDelay is how soon a failed run is retried when the interval is
// longer, so an outage or a bad deploy is not left in place for a full day.
const failedRetryDelay = 15 * time.Minute

// SiteState records the last run result for a site.
type SiteState struct {
	LastRunTime    time.Time `json:"last_run_time"`
	LastRunSuccess bool      `json:"last_run_success"`
	PagesSaved     int64     `json:"pages_saved"`
	PagesUnchanged int64     `json:"pages_unchanged"`
	PagesFailed    int64     `json:"pages_failed"`
	ErrorMessage   string    `json:"error_message,omitempty"`
}

// WatchState is the legacy watch_state.json layout.
type WatchState struct {
	Sites     map[string]SiteState `json:"sites"`
	UpdatedAt time.Time            `json:"updated_at"`
}

// StateManager keeps each site's last run in its own file, written only by
// the process holding that site's crawl lock, and reads it on every call so a
// run by another process is seen.
type StateManager struct {
	stateDir string
	log      *slog.Logger
}

func NewStateManager(stateDir string, log *slog.Logger) *StateManager {
	return &StateManager{stateDir: stateDir, log: log}
}

func (m *StateManager) siteDir() string {
	return filepath.Join(m.stateDir, siteStateDirName)
}

func (m *StateManager) sitePath(siteKey string) string {
	return filepath.Join(m.siteDir(), utils.SanitizeFilename(siteKey)+".json")
}

// Load imports the legacy watch_state.json. A site whose own file exists keeps
// it, so a newer record always wins and Load is safe to repeat, including from
// two processes at once.
func (m *StateManager) Load() error {
	data, err := os.ReadFile(filepath.Join(m.stateDir, legacyStateFileName))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to read legacy state file: %w", err)
	}
	var legacy WatchState
	if err := json.Unmarshal(data, &legacy); err != nil {
		return fmt.Errorf("failed to parse legacy state file: %w", err)
	}
	if len(legacy.Sites) == 0 {
		return nil
	}
	if err := os.MkdirAll(m.siteDir(), 0o755); err != nil {
		return fmt.Errorf("failed to create watch state directory: %w", err)
	}
	for siteKey, st := range legacy.Sites {
		if err := m.createIfMissing(siteKey, st); err != nil {
			return err
		}
	}
	return nil
}

func (m *StateManager) createIfMissing(siteKey string, st SiteState) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal watch state for %s: %w", siteKey, err)
	}
	f, err := os.OpenFile(m.sitePath(siteKey), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to import watch state for %s: %w", siteKey, err)
	}
	_, werr := f.Write(data)
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		return fmt.Errorf("failed to import watch state for %s: %w", siteKey, werr)
	}
	return nil
}

func (m *StateManager) read(siteKey string) (SiteState, bool) {
	data, err := os.ReadFile(m.sitePath(siteKey))
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			m.log.Warn(fmt.Sprintf("Failed to read watch state for %s: %v (treating it as never run)", siteKey, err))
		}
		return SiteState{}, false
	}
	var st SiteState
	if err := json.Unmarshal(data, &st); err != nil {
		m.log.Warn(fmt.Sprintf("Failed to parse watch state for %s: %v (treating it as never run)", siteKey, err))
		return SiteState{}, false
	}
	return st, true
}

func (m *StateManager) write(siteKey string, st SiteState) error {
	if err := os.MkdirAll(m.siteDir(), 0o755); err != nil {
		return fmt.Errorf("failed to create watch state directory: %w", err)
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal watch state for %s: %w", siteKey, err)
	}
	if err := utils.WriteFileAtomic(m.sitePath(siteKey), data, 0o644); err != nil {
		return fmt.Errorf("failed to write watch state for %s: %w", siteKey, err)
	}
	return nil
}

// GetSiteState returns the persisted state for a site.
func (m *StateManager) GetSiteState(siteKey string) (SiteState, bool) {
	return m.read(siteKey)
}

// PageCounts summarizes one run's pages for the watch state.
type PageCounts struct {
	Saved, Unchanged, Failed int64
}

// Record writes the result of a crawl run for a site.
func (m *StateManager) Record(siteKey string, success bool, counts PageCounts, errorMsg string) error {
	return m.write(siteKey, SiteState{
		LastRunTime:    time.Now().UTC(),
		LastRunSuccess: success,
		PagesSaved:     counts.Saved,
		PagesUnchanged: counts.Unchanged,
		PagesFailed:    counts.Failed,
		ErrorMessage:   errorMsg,
	})
}

// ShouldRun reports whether enough time has elapsed since the last run.
func (m *StateManager) ShouldRun(siteKey string, interval time.Duration) bool {
	state, ok := m.read(siteKey)
	if !ok {
		return true
	}
	return !time.Now().Before(state.nextRun(interval))
}

func (s SiteState) nextRun(interval time.Duration) time.Time {
	if !s.LastRunSuccess && failedRetryDelay < interval {
		interval = failedRetryDelay
	}
	return s.LastRunTime.Add(interval)
}

// GetNextRunTime returns when the site should next run.
func (m *StateManager) GetNextRunTime(siteKey string, interval time.Duration) time.Time {
	state, ok := m.read(siteKey)
	if !ok {
		return time.Now()
	}
	return state.nextRun(interval)
}
