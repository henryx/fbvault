package api

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"fbvault/internal/firebird"
	"fbvault/internal/job"
	"fbvault/internal/repo"
	"fbvault/internal/storage"
)

func TestFormatSize(t *testing.T) {
	for size, want := range map[int64]string{
		0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 10189: "10 KiB", 1536 << 10: "1.5 MiB",
		1<<20 - 1: "1.0 MiB", 412 << 20: "412 MiB", 1<<63 - 1: "8.0 EiB",
	} {
		assert.Equal(t, want, formatSize(size))
	}
}

func TestPrintBackups(t *testing.T) {
	start := time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC)
	backups := []repo.Backup{{
		ID: "20261217-150000F", Mode: "physical", Type: "full", Database: "Sales", GUID: "{guid}", Server: "test", Start: start,
		Stop: start.Add(62 * time.Second),
		File: storage.File{Name: "database.nbk.zst", CompressType: "zst", Size: 2048, StoredSize: 1000, SHA256: "ab"},
	}}
	var out bytes.Buffer
	require.NoError(t, printBackups(&out, "text", backups))
	assert.Equal(t, `DATABASE  ID                MODE      TYPE  START                 DURATION  SIZE     STORED
Sales     20261217-150000F  physical  full  2026-12-17T15:00:00Z  1m2s      2.0 KiB  1000 B
`, out.String())

	out.Reset()
	require.NoError(t, printBackups(&out, "json", backups))
	assert.JSONEq(t, `[{"id": "20261217-150000F", "mode": "physical", "type": "full", "database": "Sales", "guid": "{guid}",
		"server": "test", "start": "2026-12-17T15:00:00Z", "stop": "2026-12-17T15:01:02Z",
		"file": "database.nbk.zst", "compress-type": "zst", "size": 2048, "stored-size": 1000, "sha256": "ab"}]`, out.String())

	out.Reset()
	require.NoError(t, printBackups(&out, "json", nil))
	assert.Equal(t, "[]\n", out.String())
	for _, output := range []string{"text", "json"} {
		assert.ErrorContains(t, printBackups(brokenWriter{}, output, backups), "broken pipe")
	}
}

func TestPrintHistory(t *testing.T) {
	id := "20261217-150000F"
	at := time.Date(2026, 12, 17, 15, 0, 1, 0, time.UTC)
	history := []job.HistoryEntry{
		{HistoryEntry: firebird.HistoryEntry{Number: 1, Time: at, GUID: "{a}", SCN: 3, File: "/s/a"}, Backup: &id},
		{HistoryEntry: firebird.HistoryEntry{Number: 2, Level: 1, Time: at, GUID: "{b}"}},
	}
	var out bytes.Buffer
	require.NoError(t, printHistory(&out, "text", history))
	assert.Equal(t, `NUMBER  LEVEL  TIME                  GUID  BACKUP
1       0      2026-12-17T15:00:01Z  {a}   20261217-150000F
2       1      2026-12-17T15:00:01Z  {b}   -
`, out.String())
	out.Reset()
	require.NoError(t, printHistory(&out, "json", history))
	assert.JSONEq(t, `[
		{"number": 1, "level": 0, "time": "2026-12-17T15:00:01Z", "guid": "{a}", "scn": 3, "file": "/s/a", "backup": "20261217-150000F"},
		{"number": 2, "level": 1, "time": "2026-12-17T15:00:01Z", "guid": "{b}", "scn": 0, "file": "", "backup": null}]`, out.String())
}

func TestPrintJobs(t *testing.T) {
	started := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	ended := started.Add(41 * time.Second)
	id := "20261217-150000F"
	jobs := []repo.Job{
		{Command: "backup", Database: "Sales", State: repo.Running, Started: started, Message: "storing", Host: "h", PID: 7},
		{Command: "restore", Database: "Sales", State: repo.Failed, Started: started, Ended: &ended, Message: "one\ntwo", Backup: &id},
		{Command: "backup", Database: "Sales", State: repo.Interrupted, Started: started, Message: "storing"},
	}
	var out bytes.Buffer
	require.NoError(t, printJobs(&out, "text", jobs, started.Add(130*time.Second+time.Millisecond)))
	assert.Equal(t, `STARTED               COMMAND  DATABASE  STATE        DURATION  MESSAGE
2026-12-18T15:00:00Z  backup   Sales     running      2m10s     storing
2026-12-18T15:00:00Z  restore  Sales     failed       41s       one; two
2026-12-18T15:00:00Z  backup   Sales     interrupted  -         storing
`, out.String())
	out.Reset()
	require.NoError(t, printJobs(&out, "json", jobs[:1], started))
	assert.JSONEq(t, `[{"command": "backup", "database": "Sales", "state": "running", "started": "2026-12-18T15:00:00Z",
		"ended": null, "message": "storing", "backup": null, "host": "h", "pid": 7}]`, out.String())
}
