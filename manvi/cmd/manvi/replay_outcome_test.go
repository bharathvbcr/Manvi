package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/llm"
	"github.com/bharathvbcr/Manvi/manvi/session"
	"github.com/bharathvbcr/Manvi/manvi/ui"
)

// One check whose message carries a changing number is one check in the notice
// about the turns left out, as it is on the strict row.
func TestTheOmissionNoticeCountsOneCheckOnce(t *testing.T) {
	s := newSavedLog(t)
	s.prompt("first")
	for i := range 60 {
		s.add(session.PolicyQualified, session.QualificationData{Tool: "find_references",
			Degraded: []string{fmt.Sprintf("%d unrecorded site(s) in code graph", i+1)}})
	}
	s.add(session.TurnEnd, nil)
	for range 250 {
		s.prompt("next")
		s.answer(llm.TextBlock{Text: "ok"})
		s.add(session.TurnEnd, nil)
	}
	got, v := replayed(s.reopened())
	if len(got) == 0 {
		t.Fatal("nothing was replayed")
	}
	const want = "60 unrecorded site(s) in code graph"
	if !slices.Equal(got[0].Degraded, []string{want}) {
		t.Errorf("the omission notice lists %d: %.200q", len(got[0].Degraded), got[0].Degraded)
	}
	if !slices.Equal(v.Status.Degraded, []string{want}) {
		t.Errorf("the status counts %q", v.Status.Degraded)
	}
}

// A log written before a turn's end was recorded still shows that no reply came.
func TestASavedTurnThatGotNoReplySaysSo(t *testing.T) {
	s := newSavedLog(t)
	s.prompt("deploy it")
	s.add(session.StepStart, nil)
	s.add(session.StepEnd, session.StepEndData{NoResponse: true})
	s.add(session.TurnEnd, nil)
	s.prompt("again")
	s.add(session.StepStart, nil)
	s.add(session.StepEnd, session.StepEndData{NoResponse: true})
	s.answer(llm.TextBlock{Text: "deployed"})
	s.add(session.TurnEnd, nil)
	got, _ := replayed(s.reopened())
	text := transcriptText(got)
	if n := strings.Count(text, "without a final reply"); n != 1 || strings.Index(text, "without a final reply") > strings.Index(text, "again") {
		t.Errorf("want it said once, before the next prompt:\n%s", text)
	}
}

func TestASavedTurnSaysHowItEnded(t *testing.T) {
	for _, tc := range []struct {
		name     string
		end      session.TurnEndData
		want     string
		degraded string
	}{
		{"clean", session.TurnEndData{StopReason: llm.StopEndTurn}, "", ""},
		{"cancelled", session.TurnEndData{Failure: session.TurnCancelled}, "turn cancelled", ""},
		{"http", session.TurnEndData{Failure: session.TurnFailedProvider, HTTPStatus: http.StatusBadRequest}, "HTTP 400", ""},
		{"a class from a later build", session.TurnEndData{Failure: "novel\x1b[2J"}, "this turn failed", ""},
		{"refused", session.TurnEndData{StopReason: llm.StopRefusal}, "the model refused this request", "turn ended in a refusal"},
		{"cut off", session.TurnEndData{StopReason: llm.StopMaxTokens, FinalTruncated: true}, "it is cut off", "answer truncated by the output cap"},
		{"empty", session.TurnEndData{StopReason: llm.StopEndTurn, FinalEmpty: true}, "without an answer", "turn ended with no answer"},
		{"ceiling", session.TurnEndData{TruncatedBySteps: true}, "after 1 steps", "turn truncated by the step ceiling"},
		{"too many files", session.TurnEndData{WroteTruncated: true}, "only the first", "the changed-file list was truncated"},
	} {
		s := newSavedLog(t)
		s.prompt("go")
		s.answer(llm.TextBlock{Text: "words"})
		s.add(session.TurnEnd, tc.end)
		got, v := replayed(s.reopened())
		text := transcriptText(got)
		if tc.want == "" {
			if text != "turn.start: go\nassistant.text: words\nturn.end: \n" {
				t.Errorf("%s: %s", tc.name, text)
			}
		} else if !strings.Contains(text, tc.want) {
			t.Errorf("%s: %q is missing from:\n%s", tc.name, tc.want, text)
		}
		if strings.Contains(text, "novel") {
			t.Errorf("%s: an unknown class is drawn as it was stored: %q", tc.name, text)
		}
		var want []string
		if tc.degraded != "" {
			want = []string{tc.degraded}
		}
		if !slices.Equal(v.Status.Degraded, want) {
			t.Errorf("%s: degraded = %q, want %q", tc.name, v.Status.Degraded, want)
		}
	}
}

// The error of a turn that later turns followed is history, not the tab's state.
func TestAnEarlierFailedTurnIsNotTheTabsError(t *testing.T) {
	s := newSavedLog(t)
	s.prompt("one")
	s.add(session.TurnEnd, session.TurnEndData{Failure: session.TurnFailedProvider})
	if _, v := replayed(s.reopened()); v.Error() == "" {
		t.Error("the last turn failed and the tab has no error")
	}
	s.prompt("two")
	s.answer(llm.TextBlock{Text: "fine"})
	s.add(session.TurnEnd, nil)
	if _, v := replayed(s.reopened()); v.Error() != "" {
		t.Errorf("the tab still shows %q", v.Error())
	}
}

// The whole path: a provider that refuses the request, the save, the resume. The
// provider's own words are not saved.
func TestAFailedTurnIsStillFailedWhenResumed(t *testing.T) {
	const providerBody = "body text the provider sent"
	rig := newScheduledRig(t, permissionModeAsk, sayDone)
	t.Setenv("MANVI_LLM_LOCAL_BASE_URL", refusingServer(t, providerBody))
	rig.host.reg = scheduledTestRegistry(t)
	if err := rig.host.Submit(t.Context(), "S1", "boom now"); err == nil {
		t.Fatal("the turn did not fail")
	}
	rig.host.Flush()
	s, err := rig.host.session("S1")
	if err != nil {
		t.Fatal(err)
	}
	loaded, _, err := rig.store.Load(s.storeID)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := replayed(loaded.Events())
	if text := transcriptText(got); !strings.Contains(text, "HTTP 400") {
		t.Errorf("the resumed turn does not say it failed:\n%s", text)
	}
	for _, e := range loaded.Events() {
		if e.Type == session.TurnEnd && strings.Contains(string(e.Data), providerBody) {
			t.Errorf("turn/end holds the provider's error body: %s", e.Data)
		}
	}
}

func TestASavedCompactSaysWhereTheModelsMemoryStarts(t *testing.T) {
	summary := func(auto bool) []ui.Event {
		s := newSavedLog(t)
		s.prompt("the old plan")
		s.add(session.TurnEnd, nil)
		s.add(session.TurnStart, nil)
		s.add(session.StepStart, session.StepStartData{Summarizing: true})
		s.add(session.HistoryEvicted, session.EvictionData{FromSeq: 1, ThroughSeq: 5, OmittedMessages: 1,
			Notice: "summary", Summary: true, Auto: auto, BeforeTokens: 900, AfterTokens: 60})
		s.add(session.StepEnd, session.StepEndData{})
		s.add(session.TurnEnd, nil)
		got, _ := replayed(s.reopened())
		return got
	}
	if text := transcriptText(summary(false)); !strings.Contains(text, "summarized with /compact: 1 message(s), about 900 tokens, are now about 60") {
		t.Errorf("nothing says the conversation above was replaced by a summary:\n%s", text)
	}
	if text := transcriptText(summary(true)); strings.Count(text, "summarized") != 1 || strings.Contains(text, "/compact") {
		t.Errorf("an automatic summary is not said once, as one:\n%s", text)
	}
}

// A /compact that failed changed nothing, and there is no prompt it answered.
func TestAFailedCompactIsNotATurnThatFailed(t *testing.T) {
	s := newSavedLog(t)
	s.prompt("the plan")
	s.answer(llm.TextBlock{Text: "ok"})
	s.add(session.TurnEnd, nil)
	s.add(session.TurnStart, nil)
	s.add(session.StepStart, session.StepStartData{Summarizing: true})
	s.add(session.StepEnd, session.StepEndData{NoResponse: true})
	s.add(session.TurnEnd, session.TurnEndData{Failure: session.TurnFailedProvider})
	got, _ := replayed(s.reopened())
	if text := transcriptText(got); strings.Contains(text, "failed") || strings.Contains(text, "final reply") {
		t.Errorf("drawn as a failed turn:\n%s", text)
	}
}

// refusingServer lists a model and answers every completion with 400 and body.
func refusingServer(t *testing.T, body string) string {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/models", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"mock-model","object":"model","max_model_len":32768}]}`))
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, body, http.StatusBadRequest)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv.URL + "/v1"
}
