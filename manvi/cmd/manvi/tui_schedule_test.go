package main

import (
	"testing"
	"time"
)

func TestParseTUIArgsContinue(t *testing.T) {
	t.Run("short flag -c", func(t *testing.T) {
		opts, err := parseTUIArgs([]string{"-c"})
		if err != nil {
			t.Fatalf("parseTUIArgs(-c): %v", err)
		}
		if !opts.continueLast {
			t.Fatalf("expected continueLast=true for -c")
		}
	})

	t.Run("long flag --continue", func(t *testing.T) {
		opts, err := parseTUIArgs([]string{"--continue", "-p", "check status"})
		if err != nil {
			t.Fatalf("parseTUIArgs(--continue): %v", err)
		}
		if !opts.continueLast || opts.prompt != "check status" {
			t.Fatalf("got %+v, want continueLast=true prompt='check status'", opts)
		}
	})

	t.Run("mutually exclusive with --resume", func(t *testing.T) {
		if _, err := parseTUIArgs([]string{"-c", "--resume", "abc"}); err == nil {
			t.Fatalf("expected error when combining -c and --resume")
		}
		if _, err := parseTUIArgs([]string{"--resume", "abc", "--continue"}); err == nil {
			t.Fatalf("expected error when combining --resume and --continue")
		}
	})
}

func TestParseScheduleWhen(t *testing.T) {
	now := time.Date(2026, 6, 15, 14, 0, 0, 0, time.UTC)

	t.Run("relative duration", func(t *testing.T) {
		got, err := parseScheduleWhen("15m", now)
		if err != nil {
			t.Fatalf("parseScheduleWhen(15m): %v", err)
		}
		want := now.Add(15 * time.Minute)
		if !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("rfc3339 future", func(t *testing.T) {
		got, err := parseScheduleWhen("2026-06-15T16:30:00Z", now)
		if err != nil {
			t.Fatalf("parseScheduleWhen(rfc3339): %v", err)
		}
		want := time.Date(2026, 6, 15, 16, 30, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("clock HH:MM later today", func(t *testing.T) {
		got, err := parseScheduleWhen("15:45", now)
		if err != nil {
			t.Fatalf("parseScheduleWhen(15:45): %v", err)
		}
		want := time.Date(2026, 6, 15, 15, 45, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("clock HH:MM already passed rolls to tomorrow", func(t *testing.T) {
		got, err := parseScheduleWhen("13:15", now)
		if err != nil {
			t.Fatalf("parseScheduleWhen(13:15): %v", err)
		}
		want := time.Date(2026, 6, 16, 13, 15, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Fatalf("got %v, want %v", got, want)
		}
	})

	t.Run("rejects invalid or past inputs", func(t *testing.T) {
		for _, bad := range []string{"", "0s", "-5m", "2026-06-15T13:00:00Z", "not-a-time"} {
			if _, err := parseScheduleWhen(bad, now); err == nil {
				t.Errorf("expected error for %q", bad)
			}
		}
	})
}
