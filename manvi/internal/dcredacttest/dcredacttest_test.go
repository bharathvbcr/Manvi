package dcredacttest

import (
	"os"
	"testing"
)

// The stand-in is started without the race runtime's second of sleep at exit,
// and options already set for the suite still reach it.
func TestUseStartsTheStandInWithoutTheRaceExitSleep(t *testing.T) {
	for set, want := range map[string]string{
		"":                "atexit_sleep_ms=0",
		"halt_on_error=1": "halt_on_error=1 atexit_sleep_ms=0",
	} {
		t.Run(want, func(t *testing.T) {
			t.Setenv(raceOptionsEnv, set)
			Use(t)
			if got := os.Getenv(raceOptionsEnv); got != want {
				t.Errorf("%s = %q, want %q", raceOptionsEnv, got, want)
			}
		})
	}
}
