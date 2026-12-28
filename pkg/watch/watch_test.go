package watch

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseInterval(t *testing.T) {
	tests := []struct {
		input    string
		expected time.Duration
		wantErr  bool
	}{
		{"30s", 30 * time.Second, false},
		{"5m", 5 * time.Minute, false},
		{"1h", time.Hour, false},
		{"24h", 24 * time.Hour, false},
		{"1d", 24 * time.Hour, false},
		{"7d", 7 * 24 * time.Hour, false},
		{"1d12h", 36 * time.Hour, false},
		{"2d6h", 54 * time.Hour, false},
		{"90m", 90 * time.Minute, false},
		{"+5d", 5 * 24 * time.Hour, false},
		{"1d+2h", 26 * time.Hour, false},
		{"1ns", time.Nanosecond, false},
		{"106751d", 106751 * 24 * time.Hour, false},
		{"invalid", 0, true},
		{"", 0, true},
		{"d", 0, true},
		{"5x", 0, true},
		{"1.5d", 0, true},
		{"1D", 0, true},
		{"7dabc", 0, true},
		{"0", 0, true},
		{"0s", 0, true},
		{"0d", 0, true},
		{"-5m", 0, true},
		{"-1d", 0, true},
		{"1d-2h", 0, true},
		{"106752d", 0, true},
		{"106751d24h", 0, true},
	}

	for _, tt := range tests {
		t.Run(tt.input, func(t *testing.T) {
			got, err := ParseInterval(tt.input)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func sitePath(dir, site string) string {
	return filepath.Join(dir, siteStateDirName, site+".json")
}

func TestStateManager(t *testing.T) {
	dir := t.TempDir()
	sm := NewStateManager(dir, discardLog())
	require.NoError(t, sm.Load())

	assert.True(t, sm.ShouldRun("test_site", time.Hour), "a site never run is due")
	require.NoError(t, sm.Record("test_site", true, PageCounts{Saved: 100, Unchanged: 40, Failed: 3}, ""))
	assert.False(t, sm.ShouldRun("test_site", time.Hour), "not due right after a run")

	state, ok := sm.GetSiteState("test_site")
	require.True(t, ok)
	assert.True(t, state.LastRunSuccess)
	assert.Equal(t, int64(100), state.PagesSaved)
	assert.Equal(t, int64(40), state.PagesUnchanged)
	assert.Equal(t, int64(3), state.PagesFailed)
	assert.FileExists(t, sitePath(dir, "test_site"))
	assert.NoFileExists(t, filepath.Join(dir, legacyStateFileName), "the legacy file is never written")

	sm2 := NewStateManager(dir, discardLog())
	state2, ok := sm2.GetSiteState("test_site")
	require.True(t, ok, "a second manager reads the file without Load")
	assert.Equal(t, int64(100), state2.PagesSaved)
}

// The #152 reproduction: two watch processes on one state_dir.
func TestStateManager_TwoManagersKeepEachOthersSites(t *testing.T) {
	dir := t.TempDir()
	a := NewStateManager(dir, discardLog())
	b := NewStateManager(dir, discardLog())
	require.NoError(t, a.Load())
	require.NoError(t, b.Load())

	require.NoError(t, a.Record("a", true, PageCounts{Saved: 1}, ""))
	require.NoError(t, b.Record("b", true, PageCounts{Saved: 2}, ""))

	for _, m := range []*StateManager{a, b} {
		_, okA := m.GetSiteState("a")
		_, okB := m.GetSiteState("b")
		assert.True(t, okA)
		assert.True(t, okB)
	}
}

func TestStateManager_SeesAnotherManagersRun(t *testing.T) {
	dir := t.TempDir()
	a := NewStateManager(dir, discardLog())
	b := NewStateManager(dir, discardLog())

	assert.True(t, b.ShouldRun("x", time.Hour))
	require.NoError(t, a.Record("x", true, PageCounts{Saved: 1}, ""))
	assert.False(t, b.ShouldRun("x", time.Hour), "b sees a's run without restarting")
}

func TestStateManagerGetNextRunTime(t *testing.T) {
	sm := NewStateManager(t.TempDir(), discardLog())
	interval := time.Hour

	assert.LessOrEqual(t, time.Since(sm.GetNextRunTime("new_site", interval)), time.Second)

	require.NoError(t, sm.Record("existing_site", true, PageCounts{Saved: 100}, ""))
	state, _ := sm.GetSiteState("existing_site")
	assert.WithinDuration(t, state.LastRunTime.Add(interval), sm.GetNextRunTime("existing_site", interval), time.Millisecond)
}

// backdate sets a site's last run time to ago before now.
func backdate(t *testing.T, sm *StateManager, siteKey string, ago time.Duration) {
	t.Helper()
	st, ok := sm.GetSiteState(siteKey)
	require.True(t, ok)
	st.LastRunTime = time.Now().Add(-ago).UTC()
	require.NoError(t, sm.write(siteKey, st))
}

func TestStateManagerFailedRunRetriesSooner(t *testing.T) {
	sm := NewStateManager(t.TempDir(), discardLog())
	day := 24 * time.Hour

	require.NoError(t, sm.Record("failed", false, PageCounts{Failed: 1}, "boom"))
	require.NoError(t, sm.Record("ok", true, PageCounts{Saved: 1}, ""))
	backdate(t, sm, "failed", 14*time.Minute)
	backdate(t, sm, "ok", 16*time.Minute)

	assert.False(t, sm.ShouldRun("failed", day), "within the retry delay")
	assert.False(t, sm.ShouldRun("ok", day), "a successful run waits the full interval")

	backdate(t, sm, "failed", 16*time.Minute)
	assert.True(t, sm.ShouldRun("failed", day), "past the retry delay")

	failed, _ := sm.GetSiteState("failed")
	assert.WithinDuration(t, failed.LastRunTime.Add(failedRetryDelay), sm.GetNextRunTime("failed", day), time.Millisecond)

	backdate(t, sm, "failed", 6*time.Minute)
	assert.True(t, sm.ShouldRun("failed", 5*time.Minute), "an interval shorter than the retry delay is not stretched")
}

func TestStateManager_SavesUTCTimes(t *testing.T) {
	dir := t.TempDir()
	sm := NewStateManager(dir, discardLog())
	require.NoError(t, sm.Record("s", true, PageCounts{}, ""))
	state, _ := sm.GetSiteState("s")
	assert.Equal(t, time.UTC, state.LastRunTime.Location())

	raw, err := os.ReadFile(sitePath(dir, "s"))
	require.NoError(t, err)
	stamps := regexp.MustCompile(`"last_run_time": "([^"]*)"`).FindAllStringSubmatch(string(raw), -1)
	require.Len(t, stamps, 1)
	assert.Regexp(t, `Z$`, stamps[0][1])
}

// A crash in the middle of a write must not leave a truncated file, or the
// site is treated as never crawled. A reader racing the writes sees what a
// crash would.
func TestStateManager_RecordNeverExposesAPartialFile(t *testing.T) {
	dir := t.TempDir()
	m := NewStateManager(dir, discardLog())
	big := strings.Repeat("x", 256<<10)
	require.NoError(t, m.Record("s", false, PageCounts{Failed: 1}, big))

	path := sitePath(dir, "s")
	var stop atomic.Bool
	var bad atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		for !stop.Load() {
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			var st SiteState
			if json.Unmarshal(data, &st) != nil || st.ErrorMessage != big {
				bad.Add(1)
			}
		}
	}()
	for range 100 {
		require.NoError(t, m.Record("s", false, PageCounts{Failed: 1}, big))
	}
	stop.Store(true)
	<-done

	assert.Zero(t, bad.Load(), "reads that saw a partial state file")
	entries, err := os.ReadDir(filepath.Join(dir, siteStateDirName))
	require.NoError(t, err)
	require.Len(t, entries, 1, "temp files left next to the state file")
	assert.Equal(t, "s.json", entries[0].Name())
}

func TestStateManager_CorruptFileIsNeverRunUntilRecorded(t *testing.T) {
	dir := t.TempDir()
	var buf bytes.Buffer
	sm := NewStateManager(dir, slog.New(slog.NewTextHandler(&buf, nil)))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, siteStateDirName), 0o755))
	require.NoError(t, os.WriteFile(sitePath(dir, "s"), []byte("{not json"), 0o644))

	assert.True(t, sm.ShouldRun("s", time.Hour))
	assert.Contains(t, buf.String(), "Failed to parse watch state for s")

	require.NoError(t, sm.Record("s", true, PageCounts{Saved: 1}, ""))
	assert.False(t, sm.ShouldRun("s", time.Hour))
}

func writeLegacy(t *testing.T, dir string, sites map[string]SiteState) []byte {
	t.Helper()
	data, err := json.MarshalIndent(WatchState{Sites: sites, UpdatedAt: time.Now().UTC()}, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, legacyStateFileName), data, 0o644))
	return data
}

func TestLoad_ImportsLegacyWithoutOverwriting(t *testing.T) {
	dir := t.TempDir()
	old := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	legacy := writeLegacy(t, dir, map[string]SiteState{
		"a": {LastRunTime: old, LastRunSuccess: true, PagesSaved: 7},
		"b": {LastRunTime: old, LastRunSuccess: true, PagesSaved: 8},
	})
	sm := NewStateManager(dir, discardLog())
	require.NoError(t, sm.Record("b", false, PageCounts{Failed: 1}, "newer"))

	require.NoError(t, sm.Load())

	a, ok := sm.GetSiteState("a")
	require.True(t, ok)
	assert.Equal(t, int64(7), a.PagesSaved)
	assert.True(t, a.LastRunTime.Equal(old))
	b, _ := sm.GetSiteState("b")
	assert.Equal(t, "newer", b.ErrorMessage, "an existing site file is never overwritten")

	got, err := os.ReadFile(filepath.Join(dir, legacyStateFileName))
	require.NoError(t, err)
	assert.Equal(t, legacy, got, "the legacy file is left as it was")

	require.NoError(t, sm.Record("a", true, PageCounts{Saved: 9}, ""))
	require.NoError(t, sm.Load())
	a, _ = sm.GetSiteState("a")
	assert.Equal(t, int64(9), a.PagesSaved, "a second Load does not re-import over newer state")
}

func TestLoad_MissingLegacyIsFineAndCorruptIsAnError(t *testing.T) {
	dir := t.TempDir()
	sm := NewStateManager(dir, discardLog())
	require.NoError(t, sm.Load())

	require.NoError(t, os.WriteFile(filepath.Join(dir, legacyStateFileName), []byte("{not json"), 0o644))
	require.Error(t, sm.Load())
}
