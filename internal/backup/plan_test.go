package backup

import (
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const day = 24 * time.Hour

func at(t *testing.T, id string) time.Time {
	t.Helper()
	made, err := idTime(id)
	require.NoError(t, err)
	return made
}

func fullBackup(id string) *Manifest { return &Manifest{ID: id, Kind: Full} }

func differential(id, base string) *Manifest {
	return &Manifest{ID: id, Kind: Differential, BaseID: base}
}

func TestRetentionRemovesOnlyWholeExpiredSets(t *testing.T) {
	f1, d1, f2, d2, f3 := "20260101T000000Z", "20260105T000000Z", "20260108T000000Z", "20260114T000000Z", "20260115T000000Z"
	all := []*Manifest{fullBackup(f1), differential(d1, f1), fullBackup(f2), differential(d2, f2), fullBackup(f3)}
	plan := func(now time.Time, view *contents) retentionPlan { return planRetention(now, 30*day, day, view) }

	assert.Empty(t, plan(at(t, f1).Add(31*day), &contents{manifests: all}).sets, "its differential is still young")
	assert.Equal(t, [][]string{{d1, f1}}, plan(at(t, d1).Add(31*day), &contents{manifests: all}).sets, "newest first, base last")
	assert.Equal(t, [][]string{{d1, f1}, {d2, f2}}, plan(at(t, f3).Add(10*365*day), &contents{manifests: all}).sets, "the newest set stays forever")
}

func TestRetentionKeepsWhatARestoreNeeds(t *testing.T) {
	f1, f2, d1 := "20260101T000000Z", "20260102T000000Z", "20260103T000000Z"
	far := at(t, d1).Add(1000 * day)

	// The newest backup builds on the older of two full ones.
	view := &contents{manifests: []*Manifest{fullBackup(f1), fullBackup(f2), differential(d1, f1)}}
	assert.Empty(t, planRetention(far, day, day, view).sets)

	view = &contents{manifests: []*Manifest{fullBackup(f1)}}
	assert.Empty(t, planRetention(far, day, day, view).sets, "a single backup is the newest")

	assert.Empty(t, planRetention(far, day, day, &contents{unfinished: []string{f1}}).unfinished,
		"with no complete backup, leave everything for a person to look at")
}

func TestRetentionStopsWhenAManifestIsUnreadable(t *testing.T) {
	f1, f2, bad := "20260101T000000Z", "20260201T000000Z", "20260110T000000Z"
	view := &contents{
		manifests:  []*Manifest{fullBackup(f1), fullBackup(f2)},
		unreadable: map[string]error{bad: errManifest}, unfinished: []string{"20260102T000000Z"},
	}
	got := planRetention(at(t, f2).Add(1000*day), day, day, view)
	assert.Empty(t, got.sets)
	assert.Empty(t, got.unfinished)
}

func TestRetentionRemovesUnfinishedAfterADay(t *testing.T) {
	old, young := "20260101T000000Z", "20260102T120000Z"
	view := &contents{manifests: []*Manifest{fullBackup("20260102T000000Z")}, unfinished: []string{old, young}}
	assert.Equal(t, []string{old}, planRetention(at(t, "20260102T130000Z"), 30*day, day, view).unfinished)
}

func TestCurrentFull(t *testing.T) {
	f, d := "20260101T000000Z", "20260102T000000Z"
	week := 7 * day
	full := &Manifest{ID: f, Kind: Full, EventsBytes: 100}
	small := &Manifest{ID: d, Kind: Differential, BaseID: f, EventsBytes: 100}
	large := &Manifest{ID: d, Kind: Differential, BaseID: f, EventsBytes: 101}

	assert.Empty(t, currentFull(at(t, f), nil))
	assert.Equal(t, f, currentFull(at(t, f).Add(week), []*Manifest{full, small}))
	assert.Empty(t, currentFull(at(t, f).Add(week+time.Second), []*Manifest{full, small}), "a week has passed")
	assert.Empty(t, currentFull(at(t, d), []*Manifest{full, large}), "the differential outgrew its base")
}

func TestNextIDAlwaysSortsLast(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 999, time.UTC)
	assert.Equal(t, "20260102T030405Z", nextID(now, nil))
	assert.Equal(t, "20260102T030405Z", nextID(now, []string{"20260102T030404Z"}))
	assert.Equal(t, "20260102T030406Z", nextID(now, []string{"20260102T030405Z", "20260101T000000Z"}))
	assert.Equal(t, "20270101T000001Z", nextID(now, []string{"20270101T000000Z"}), "a clock that went back")
}

// A clock that was ahead for a while must neither keep backups for ever nor stop
// new full ones.
func TestDatesInTheFuture(t *testing.T) {
	now := at(t, "20260201T000000Z")
	f1, f2, f3 := "20260101T000000Z", "20360101T000000Z", "20360101T000001Z"
	bothAhead, storeAhead := fullBackup(f2), fullBackup(f2)
	bothAhead.StartedAt = at(t, f2)
	storeAhead.StartedAt = at(t, "20260102T000000Z")
	healed := fullBackup(f3)
	healed.StartedAt = at(t, "20260103T000000Z")

	assert.Empty(t, currentFull(now, []*Manifest{storeAhead}), "a month old by the local clock")
	for _, wrong := range []*Manifest{bothAhead, storeAhead} {
		view := &contents{manifests: []*Manifest{fullBackup(f1), wrong, healed}, unfinished: []string{"20350101T000000Z"}}
		plan := planRetention(now, 10*day, day, view)
		assert.Equal(t, [][]string{{f1}, {f2}}, plan.sets)
		assert.Equal(t, view.unfinished, plan.unfinished)
	}

	m := &Manager{}
	m.noteSuccess(&Manifest{FinishedAt: time.Now().Add(day)})
	assert.False(t, m.tracker.status.LastSuccess.After(time.Now()))
}

func validManifest() *Manifest {
	return &Manifest{
		Format: 1, ID: "20260102T000000Z", InstanceID: "I", Kind: Differential, BaseID: "20260101T000000Z",
		StartedAt: time.Now(), SQLite: SQLiteFile{SHA256: strings.Repeat("a", 64), Bytes: 1, CompressedBytes: 1},
		Tables: map[string]uint64{"events": 0}, ClickHouseVersion: "26.1.12.23",
	}
}

func TestParseManifestRejectsWhatCannotBeRestored(t *testing.T) {
	encode := func(change func(*Manifest)) []byte {
		m := validManifest()
		change(m)
		raw, err := json.Marshal(m)
		require.NoError(t, err)
		return raw
	}
	const id = "20260102T000000Z"
	_, err := parseManifest(id, encode(func(*Manifest) {}))
	require.NoError(t, err)

	for name, change := range map[string]func(*Manifest){
		"wrong name":          func(m *Manifest) { m.ID = "20260103T000000Z" },
		"no format":           func(m *Manifest) { m.Format = 0 },
		"no instance":         func(m *Manifest) { m.InstanceID = "" },
		"unknown kind":        func(m *Manifest) { m.Kind = "partial" },
		"full with base":      func(m *Manifest) { m.Kind = Full },
		"differential alone":  func(m *Manifest) { m.BaseID = "" },
		"base from later":     func(m *Manifest) { m.BaseID = "20270101T000000Z" },
		"base outside bucket": func(m *Manifest) { m.BaseID = "../../other" },
		"no hash":             func(m *Manifest) { m.SQLite.SHA256 = "" },
		"no counts":           func(m *Manifest) { m.Tables = nil },
		"no start":            func(m *Manifest) { m.StartedAt = time.Time{} },
	} {
		_, err = parseManifest(id, encode(change))
		require.ErrorIs(t, err, errManifest, name)
	}
	_, err = parseManifest(id, []byte("{"))
	require.ErrorIs(t, err, errManifest)
	_, err = parseManifest(id, []byte(`{"format": 2, "tables": "a new shape"}`))
	require.ErrorIs(t, err, errNewerFormat)
}

func TestCheckClickHouseVersion(t *testing.T) {
	m := validManifest()
	for _, running := range []string{"26.1.12.23", "26.1.12.24", "26.2.1.1", "27.1.1.1"} {
		require.NoError(t, m.checkClickHouse(running), running)
	}
	for _, running := range []string{"26.1.12.22", "26.1.2.99", "25.12.99.99"} {
		require.ErrorIs(t, m.checkClickHouse(running), errNewerDatabase, running)
	}
	require.ErrorIs(t, m.checkClickHouse("unknown"), errVersion)
}

func TestBucketURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://host/bucket":            "https://host/bucket/",
		"https://host:9000/bucket/a/b/":  "https://host:9000/bucket/a/b/",
		"http://minio:9000/bucket/wire/": "http://minio:9000/bucket/wire/",
	} {
		got, err := CheckBucketURL(raw)
		require.NoError(t, err, raw)
		assert.Equal(t, want, got)
	}
	for _, raw := range []string{
		"", "host/bucket", "s3://bucket", "https://host", "https://host/", "https://host/b?x=1", "https://host/b//c",
		"https://key:SECRETVALUE@host/bucket", "https://host/%zz-SECRETVALUE",
	} {
		_, err := CheckBucketURL(raw)
		require.ErrorIs(t, err, errBucketURL, raw)
		assert.NotContains(t, err.Error(), "SECRETVALUE")
	}
}

func TestStalledConnectionFails(t *testing.T) {
	const stall = 300 * time.Millisecond
	hang := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "some")
		if flusher, ok := w.(http.Flusher); ok && r.Method == http.MethodGet {
			flusher.Flush()
			<-hang
		}
	}))
	defer server.Close()
	defer close(hang)
	transport, err := newTransport(false, stall)
	require.NoError(t, err)
	client := &http.Client{Transport: transport}

	slow, writer := io.Pipe()
	go func() {
		for range 8 {
			time.Sleep(stall / 3)
			_, _ = writer.Write(make([]byte, 64<<10))
		}
		_ = writer.Close()
	}()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPut, server.URL, slow)
	require.NoError(t, err)
	response, err := client.Do(request)
	require.NoError(t, err, "slow is not stalled, and nothing comes back during an upload")
	require.NoError(t, response.Body.Close())

	request, err = http.NewRequestWithContext(t.Context(), http.MethodGet, server.URL, http.NoBody)
	require.NoError(t, err)
	response, err = client.Do(request)
	require.NoError(t, err)
	defer response.Body.Close()
	began := time.Now()
	_, err = io.ReadAll(response.Body)
	require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	assert.Less(t, time.Since(began), 10*stall)
}

func TestTransferLimitGrowsWithTheSize(t *testing.T) {
	assert.Equal(t, 10*time.Minute, transferLimit(0))
	assert.Equal(t, 10*time.Minute+4096*time.Second, transferLimit(1<<30))
	assert.Positive(t, transferLimit(math.MaxUint64))
}

func TestPlainTextWarning(t *testing.T) {
	for address, warns := range map[string]bool{
		"https://203.0.113.5": false, "http://203.0.113.5:9000": true, "http://nothing.invalid": true, "http://[2001:db8::1]": true,
		"http://127.0.0.1:9000": false, "http://10.1.2.3": false, "http://192.168.1.2": false, "http://100.100.1.1": false, "http://[fd00::1]": false,
	} {
		bucket, err := NewBucket(&BucketConfig{URL: address + "/bucket", KeyID: "k", KeySecret: "s", Region: "r"})
		require.NoError(t, err)
		assert.Equal(t, warns, bucket.PlainText(t.Context()) != "", address)
	}
}

func TestFileList(t *testing.T) {
	list, err := readFileList(strings.NewReader(`<config><contents>
		<file><name>data/wirelog/events/202601_1_1_0/checksums.txt</name><size>1</size></file>
		<file><name>data/wirelog/events/202601_1_1_0/data.bin</name></file>
		<file><name>data/wirelog/%5Fmigrations/all_1_1_0/checksums.txt</name><use_base>true</use_base></file>
		<file><name>data/wirelog/events/mutations/0000000001.txt</name></file>
		<file><name>data/wirelog/events/202601_1_1_0/p.proj/checksums.txt</name></file>
		<file><name>metadata/wirelog/events.sql</name></file></contents></config>`))
	require.NoError(t, err)
	assert.Equal(t, map[string]struct{}{"events/202601_1_1_0": {}, "_migrations/all_1_1_0": {}}, list.parts)
	assert.EqualValues(t, 1, list.bytes)
	assert.Empty(t, list.base)

	_, err = readFileList(strings.NewReader("<config><contents><file>"))
	require.ErrorIs(t, err, errFileList)
	for _, bad := range []string{
		"<name>data/wirelog/events/all_1_1_0/../../../../../x</name>", "<name>/data/wirelog/events/all_1_1_0/x</name>",
		"<name>data/other/events/all_1_1_0/checksums.txt</name>", "<name>access/roles.sql</name>", "<name>metadata/wirelog/a/b.sql</name>",
		"<name>data/wirelog/events/all_1_1_0/a%2Fb/..</name>", "<size>-1</size>", "<size>18446744073709551615</size><size>2</size>",
		"<name>data/" + strings.Repeat("x", 200<<10) + "</name>",
	} {
		_, err = readFileList(strings.NewReader("<config><contents><file>" + bad + "</file></contents></config>"))
		require.ErrorIs(t, err, errFileList, bad[:min(80, len(bad))])
	}
}

func TestStatusSummary(t *testing.T) {
	tr := &tracker{started: time.Now(), interval: time.Hour, enabled: true}
	assert.Equal(t, StatePending, tr.snapshot().State)
	tr.status.LastSuccess = time.Now()
	assert.Equal(t, StateOK, tr.snapshot().State)
	tr.status.LastSuccess = time.Now().Add(-3 * time.Hour)
	assert.Equal(t, StateLate, tr.snapshot().State)
	tr.runErr = "x"
	assert.Equal(t, StateFailing, tr.snapshot().State)
	tr.runErr, tr.status.LastSuccess, tr.started = "", time.Time{}, time.Now().Add(-3*time.Hour)
	assert.Equal(t, StateLate, tr.snapshot().State, "a first backup that never happens")
	tr.enabled = false
	assert.Equal(t, StateDisabled, tr.snapshot().State)
}

func TestFirstLineDropsStackTrace(t *testing.T) {
	assert.Equal(t, "Code: 1. Bad", firstLine("Code: 1. Bad, Stack trace (when copying):\n0. x"))
	assert.Equal(t, "a", firstLine("a\nb"))
}
