package main

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/durablelog"
)

const logsUsage = `manvi logs — where the background mode (manvi serve) writes its durable log

Usage:
  manvi logs [--path] [--tail N] [--json]

  --path     print only the log directory
  --tail N   print the last N lines of the log (newest archive + live file)
  --json     one JSON object on stdout

Directory: MANVI_LOG_DIR (absolute), else ~/Library/Logs/Manvi on macOS,
%LOCALAPPDATA%\Manvi\logs on Windows, else $XDG_STATE_HOME/manvi/logs or
~/.local/state/manvi/logs. MANVI_FILE_LOG=0 turns the log off;
MANVI_LOG_LEVEL=debug adds detail. Lines are redacted before they are written.
Files older than 7 days, and the oldest beyond 64 MiB, are removed by 'manvi serve'.
`

type logsRetention struct {
	Days         int   `json:"days"`
	MaxDirBytes  int64 `json:"max_dir_bytes"`
	MaxFileBytes int64 `json:"max_file_bytes"`
}

type logsTail struct {
	Stem  string   `json:"stem"`
	Lines []string `json:"lines"`
}

// logsReport is the `manvi logs --json` object. Fields are added, never renamed.
type logsReport struct {
	Dir       string                `json:"dir"`
	Enabled   bool                  `json:"enabled"`
	Retention logsRetention         `json:"retention"`
	Files     []durablelog.FileInfo `json:"files"`
	Tail      *logsTail             `json:"tail,omitempty"`
}

// logsCommand answers on out and reads the log directory only; it never opens a
// logger, creates a file, or loads the configuration, so it works when the
// configuration is the thing that is broken.
func logsCommand(out io.Writer, args []string) error {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	pathOnly := fs.Bool("path", false, "")
	asJSON := fs.Bool("json", false, "")
	tail := fs.Int("tail", 0, "")
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "help" {
			_, err := fmt.Fprint(out, logsUsage)
			return err
		}
	}
	if err := fs.Parse(args); err != nil || fs.NArg() > 0 || *tail < 0 {
		return fmt.Errorf("manvi logs: bad arguments %v\n\n%s", args, logsUsage)
	}
	dir, enabled, err := logDirectory()
	if err != nil {
		return err
	}
	if *pathOnly {
		if *asJSON {
			return emitLogsJSON(out, struct {
				Dir string `json:"dir"`
			}{dir})
		}
		_, err := fmt.Fprintln(out, dir)
		return err
	}
	all, err := durablelog.List(dir)
	if err != nil {
		return err
	}
	rep := logsReport{
		Dir: dir, Enabled: enabled, Files: []durablelog.FileInfo{},
		Retention: logsRetention{Days: durablelog.DefaultRetentionDays, MaxDirBytes: durablelog.DefaultMaxDirBytes, MaxFileBytes: durablelog.DefaultMaxFileBytes},
	}
	for _, f := range all {
		if f.Stem == logStem {
			rep.Files = append(rep.Files, f)
		}
	}
	if *tail > 0 {
		lines, err := durablelog.Tail(dir, logStem, *tail)
		if err != nil {
			return err
		}
		if lines == nil {
			lines = []string{}
		}
		rep.Tail = &logsTail{Stem: logStem, Lines: lines}
	}
	if *asJSON {
		return emitLogsJSON(out, rep)
	}
	_, _ = fmt.Fprintf(out, "dir: %s\n", dir)
	if !enabled {
		_, _ = fmt.Fprintf(out, "file logging is off (%s)\n", logDisableEnv)
	}
	_, _ = fmt.Fprintf(out, "retention: %d days, %d MiB per directory, rotate at %d MiB or at the UTC day change\n",
		rep.Retention.Days, rep.Retention.MaxDirBytes>>20, rep.Retention.MaxFileBytes>>20)
	if len(rep.Files) == 0 {
		_, _ = fmt.Fprintln(out, "files: none")
	}
	for _, f := range rep.Files {
		_, _ = fmt.Fprintf(out, "%10d  %s  %s\n", f.Bytes, f.Modified.Format(time.RFC3339), f.Name)
	}
	if rep.Tail != nil {
		for _, l := range rep.Tail.Lines {
			_, _ = fmt.Fprintln(out, l)
		}
	}
	return nil
}

func emitLogsJSON(out io.Writer, v any) error {
	b, err := json.Marshal(v, jsontext.WithIndent("  "))
	if err != nil {
		return err
	}
	_, err = out.Write(append(b, '\n'))
	return err
}
