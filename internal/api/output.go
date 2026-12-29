package api

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"fbvault/internal/job"
	"fbvault/internal/repo"
)

// outputFlag is the flag of the commands that print a table or JSON.
type outputFlag struct {
	Output string `short:"o" placeholder:"FORMAT" enum:"text,json" default:"text" help:"The format: text or json (default: ${default})."`
}

// printItems prints items as a JSON array, or as a table with a row for each.
func printItems[T any](stdout io.Writer, output string, items []T, header []string, row func(T) []string) error {
	if output == "json" {
		if items == nil {
			items = []T{} // [] rather than null
		}
		encoder := json.NewEncoder(stdout)
		encoder.SetEscapeHTML(false)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(items); err != nil {
			return fmt.Errorf("print the output: %w", err)
		}
		return nil
	}
	// It keeps the first error of a write, and Flush returns it.
	w := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	_, err := fmt.Fprintln(w, strings.Join(header, "\t"))
	for _, item := range items {
		if err == nil {
			_, err = fmt.Fprintln(w, strings.Join(row(item), "\t"))
		}
	}
	if err == nil {
		err = w.Flush()
	}
	if err != nil {
		return fmt.Errorf("print the output: %w", err)
	}
	return nil
}

func printBackups(stdout io.Writer, output string, backups []repo.Backup) error {
	header := []string{"DATABASE", "ID", "MODE", "TYPE", "START", "DURATION", "SIZE", "STORED"}
	return printItems(stdout, output, backups, header, func(b repo.Backup) []string {
		return []string{b.Database, b.ID, b.Mode, b.Type, b.Start.Format(time.RFC3339), b.Stop.Sub(b.Start).String(),
			formatSize(b.Size), formatSize(b.StoredSize)}
	})
}

func printVerifications(stdout io.Writer, output string, results []job.Verification) error {
	header := []string{"DATABASE", "ID", "MODE", "TYPE", "RESULT", "MESSAGE"}
	return printItems(stdout, output, results, header, func(v job.Verification) []string {
		mode, backupType := "-", "-"
		if v.Mode != nil {
			mode, backupType = *v.Mode, *v.Type
		}
		return []string{v.Database, v.ID, mode, backupType, v.Result, v.Message}
	})
}

func printHistory(stdout io.Writer, output string, history []job.HistoryEntry) error {
	header := []string{"NUMBER", "LEVEL", "TIME", "GUID", "BACKUP"}
	return printItems(stdout, output, history, header, func(h job.HistoryEntry) []string {
		backup := "-"
		if h.Backup != nil {
			backup = *h.Backup
		}
		return []string{strconv.FormatInt(h.Number, 10), strconv.Itoa(h.Level), h.Time.Format(time.RFC3339), h.GUID, backup}
	})
}

// printJobs prints jobs; now is for the duration of the running one.
func printJobs(stdout io.Writer, output string, jobs []repo.Job, now time.Time) error {
	header := []string{"STARTED", "COMMAND", "DATABASE", "STATE", "DURATION", "MESSAGE"}
	return printItems(stdout, output, jobs, header, func(j repo.Job) []string {
		duration := "-" // when it was interrupted is unknown
		if j.Ended != nil {
			duration = j.Ended.Sub(j.Started).String()
		} else if j.State == repo.Running {
			duration = now.Sub(j.Started).Truncate(time.Second).String()
		}
		message := strings.ReplaceAll(j.Message, "\n", "; ")
		return []string{j.Started.Format(time.RFC3339), j.Command, j.Database, j.State, duration, message}
	})
}

// formatSize formats a number of bytes with a binary unit, and a decimal if it
// is less than 10.
func formatSize(bytes int64) string {
	if bytes < 1024 {
		return strconv.FormatInt(bytes, 10) + " B"
	}
	size, unit := float64(bytes), -1
	const units = "KMGTPE"
	for ; size >= 1023.5 && unit < len(units)-1; unit++ {
		size /= 1024
	}
	decimals := 0
	if size < 9.95 {
		decimals = 1
	}
	return fmt.Sprintf("%.*f %ciB", decimals, size, units[unit])
}
