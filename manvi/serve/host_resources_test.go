package serve

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bharathvbcr/DevCouncil/backend/go_orchestrator/dc/store"
	"github.com/bharathvbcr/Manvi/hosttelemetry"
	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

// newSyntheticHostResourceSteward builds a steward that classifies the samples
// a test hands to Observe, on every platform. NewHostResourceSteward leaves the
// steward inactive where there are no platform sensors (Windows), and an
// inactive steward never gates admission whatever it observes, so a test that
// drives the governor with synthetic samples must not depend on the host OS.
func newSyntheticHostResourceSteward(cfg HostResourceConfig) *HostResourceSteward {
	return newHostResourceSteward(cfg, true)
}

func newTestManagedRunnerForSteward(factory ManagedFactory, steward *HostResourceSteward) (*store.Client, *ManagedRunner) {
	client := &store.Client{}
	runner := &ManagedRunner{
		client:       client,
		factory:      factory,
		failureText:  func(err error) string { return err.Error() },
		jobs:         make(map[string]*managedJob),
		follows:      make(map[string]*armedFollow),
		pool:         NewBudgetPool(),
		steward:      steward,
		maviSessions: make(map[string]*maviSessionEntry),
	}
	return client, runner
}

func calmSample() HostResourceSample {
	return HostResourceSample{
		Load1:       float64Ptr(0.5),
		Load1PerCPU: float64Ptr(0.25),
		MemAvailMiB: float64Ptr(8192),
		SwapUsedMiB: float64Ptr(0),
		DiskFreeGiB: float64Ptr(100),
	}
}

func elevatedMemSample() HostResourceSample {
	return HostResourceSample{
		Load1:       float64Ptr(1.0),
		Load1PerCPU: float64Ptr(0.5),
		MemAvailMiB: float64Ptr(1536), // below default 2048 MiB elevated, above 1024 MiB severe
		SwapUsedMiB: float64Ptr(128),
		DiskFreeGiB: float64Ptr(100),
	}
}

func severeMemSample() HostResourceSample {
	return HostResourceSample{
		Load1:       float64Ptr(2.0),
		Load1PerCPU: float64Ptr(1.0),
		MemAvailMiB: float64Ptr(512), // below default 1024 MiB severe
		SwapUsedMiB: float64Ptr(512),
		DiskFreeGiB: float64Ptr(100),
	}
}

func TestHostResourceLiveSampler(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("live sampler test targets linux and darwin, got %s", runtime.GOOS)
	}
	steward := NewHostResourceSteward(HostResourceConfig{DiskPath: "."})
	st := steward.Status()
	if !st.Active {
		t.Fatal("expected steward status to report active=true")
	}
	if len(st.MissingSensors) != 0 {
		t.Fatalf("expected all live sensors readable on %s, got missing=%v", runtime.GOOS, st.MissingSensors)
	}
	if st.Sample.Load1PerCPU == nil || st.Sample.MemAvailMiB == nil || st.Sample.SwapUsedMiB == nil || st.Sample.DiskFreeGiB == nil {
		t.Fatalf("expected non-nil live sensor readings, got %+v", st.Sample)
	}
	if *st.Sample.MemAvailMiB <= 0 {
		t.Fatalf("expected positive available memory, got %f", *st.Sample.MemAvailMiB)
	}
	if *st.Sample.DiskFreeGiB <= 0 {
		t.Fatalf("expected positive free disk space, got %f", *st.Sample.DiskFreeGiB)
	}
}

func TestHostResourceParsersLinuxAndDarwin(t *testing.T) {
	if v, ok := parseProcLoadavg("1.42 1.15 0.98 2/312 4567\n"); !ok || v != 1.42 {
		t.Fatalf("parseProcLoadavg = (%v, %v), want (1.42, true)", v, ok)
	}
	if _, ok := parseProcLoadavg("not-a-number"); ok {
		t.Fatal("expected invalid loadavg to fail parsing")
	}

	meminfo := strings.Join([]string{
		"MemTotal:       16384000 kB",
		"MemAvailable:    4194304 kB",
		"SwapTotal:       2097152 kB",
		"SwapFree:        1048576 kB",
	}, "\n")
	memAvail, swapUsed := parseProcMeminfo(meminfo)
	if memAvail == nil || *memAvail != 4096 {
		t.Fatalf("memAvail = %v, want 4096", memAvail)
	}
	if swapUsed == nil || *swapUsed != 1024 {
		t.Fatalf("swapUsed = %v, want 1024", swapUsed)
	}

	// Missing MemAvailable must return nil, never zero.
	missingMem, missingSwap := parseProcMeminfo("MemTotal: 16384000 kB\n")
	if missingMem != nil || missingSwap != nil {
		t.Fatalf("expected nil pointers for missing meminfo fields, got mem=%v swap=%v", missingMem, missingSwap)
	}

	// Darwin vm.loadavg struct (24 bytes: ldavg[3] uint32 + pad + fscale uint64).
	rawLoad := make([]byte, 24)
	binary.LittleEndian.PutUint32(rawLoad[0:4], 4096)
	binary.LittleEndian.PutUint64(rawLoad[16:24], 2048)
	if v, ok := parseDarwinLoadavg(rawLoad); !ok || v != 2.0 {
		t.Fatalf("parseDarwinLoadavg = (%v, %v), want (2.0, true)", v, ok)
	}

	// Darwin vm.swapusage struct (first 24 bytes: total, avail, used uint64).
	rawSwap := make([]byte, 24)
	binary.LittleEndian.PutUint64(rawSwap[0:8], 2*1024*1024*1024)
	binary.LittleEndian.PutUint64(rawSwap[8:16], 1024*1024*1024)
	binary.LittleEndian.PutUint64(rawSwap[16:24], 512*1024*1024)
	if v, ok := parseDarwinSwapUsage(rawSwap); !ok || v != 512.0 {
		t.Fatalf("parseDarwinSwapUsage = (%v, %v), want (512.0, true)", v, ok)
	}

	// Darwin vm_stat output.
	vmStat := strings.Join([]string{
		"Mach Virtual Memory Statistics: (page size of 16384 bytes)",
		"Pages free:                               10240.",
		"Pages active:                             50000.",
		"Pages inactive:                           20480.",
		"Pages purgeable:                           2048.",
	}, "\n")
	if v, ok := parseDarwinVMStat(vmStat); !ok || v != 512.0 {
		t.Fatalf("parseDarwinVMStat = (%v, %v), want (512.0, true)", v, ok)
	}
}

func TestHostResourceHysteresisTransitions(t *testing.T) {
	steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})

	// 2 elevated samples must NOT enter elevated yet (3-sample enter hysteresis).
	for i := range 2 {
		st := steward.Observe(elevatedMemSample())
		if st.Tier != ResourceTierClear {
			t.Fatalf("sample %d: tier=%q, want clear before 3 consecutive elevated samples", i+1, st.Tier)
		}
	}
	// 3rd elevated sample enters elevated.
	st := steward.Observe(elevatedMemSample())
	if st.Tier != ResourceTierElevated {
		t.Fatalf("3rd elevated sample: tier=%q, want elevated", st.Tier)
	}
	dirs := steward.Directives()
	if !slices.Contains(dirs.Codes, DirectiveThrottleConcurrency) {
		t.Fatalf("expected %q directive on elevated tier, got %v", DirectiveThrottleConcurrency, dirs.Codes)
	}
	if dirs.PauseNewLaunches {
		t.Fatal("elevated tier must not pause new launches")
	}

	// Escalate to severe after 3 severe samples.
	for i := range 2 {
		if got := steward.Observe(severeMemSample()).Tier; got != ResourceTierElevated {
			t.Fatalf("severe sample %d: tier=%q, want elevated before 3 consecutive severe samples", i+1, got)
		}
	}
	if got := steward.Observe(severeMemSample()).Tier; got != ResourceTierSevere {
		t.Fatalf("3rd severe sample: tier=%q, want severe", got)
	}

	// 4 calm samples must NOT exit severe yet (5-sample exit hysteresis).
	for i := range 4 {
		if got := steward.Observe(calmSample()).Tier; got != ResourceTierSevere {
			t.Fatalf("calm sample %d: tier=%q, want severe until 5 consecutive calm samples", i+1, got)
		}
	}
	// 5th calm sample returns to clear.
	if got := steward.Observe(calmSample()).Tier; got != ResourceTierClear {
		t.Fatalf("5th calm sample: tier=%q, want clear", got)
	}

	// Load1PerCPU and SwapUsedMiB are shed-only: even very high values cap at elevated.
	highLoad := calmSample()
	highLoad.Load1PerCPU = float64Ptr(12.0)
	highLoad.SwapUsedMiB = float64Ptr(8192)
	for range 3 {
		st = steward.Observe(highLoad)
	}
	if st.Tier != ResourceTierElevated {
		t.Fatalf("shed-only metrics raised tier to %q, want elevated", st.Tier)
	}
}

func TestHostResourceMissingSensorFailClosed(t *testing.T) {
	steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})

	// One unreadable memory sensor (nil pointer, not zero) must fail closed immediately.
	broken := calmSample()
	broken.MemAvailMiB = nil
	st := steward.Observe(broken)
	if st.Tier != ResourceTierSevere {
		t.Fatalf("missing sensor tier = %q, want immediate severe (fail closed)", st.Tier)
	}
	if !slices.Contains(st.MissingSensors, sensorMemAvailMiB) {
		t.Fatalf("expected %q in missing_sensors=%v", sensorMemAvailMiB, st.MissingSensors)
	}
	if st.Sample.MemAvailMiB != nil {
		t.Fatalf("missing sensor must remain nil rather than 0, got %v", *st.Sample.MemAvailMiB)
	}
	if !slices.Contains(st.Sample.Missing, sensorMemAvailMiB) {
		t.Fatalf("expected %q in sample.missing=%v", sensorMemAvailMiB, st.Sample.Missing)
	}
	if err := steward.CheckAdmission(); err == nil || err.Code != ErrBusy || !err.Retryable {
		t.Fatalf("expected retryable E_BUSY on missing sensor, got %+v", err)
	}

	// 5 calm complete samples recover to clear.
	for i := range 4 {
		if got := steward.Observe(calmSample()).Tier; got != ResourceTierSevere {
			t.Fatalf("recovery sample %d: tier=%q, want severe", i+1, got)
		}
	}
	if got := steward.Observe(calmSample()).Tier; got != ResourceTierClear {
		t.Fatalf("5th recovery sample: tier=%q, want clear", got)
	}
}

// TestHostResourceTransientSensorMissIsElevatedThenSevere pins how a missing
// sensor escalates once that sensor has been read. A single transient miss
// (vm_stat timing out under load, a failed exec, a parse failure) after a calm
// reading is elevated at once, never clear, but does not pause launches; the
// sensor going missing for EnterSamples consecutive samples, or going missing
// right after a reading that was already elevated, is severe. Recovery still
// takes ExitSamples consecutive complete samples, and a miss resets that run.
func TestHostResourceTransientSensorMissIsElevatedThenSevere(t *testing.T) {
	steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
	miss := func() HostResourceSample {
		s := calmSample()
		s.MemAvailMiB = nil
		return s
	}
	wantBusy := func(step string) {
		t.Helper()
		if err := steward.CheckAdmission(); err == nil || err.Code != ErrBusy || !err.Retryable {
			t.Fatalf("%s: expected retryable E_BUSY, got %+v", step, err)
		}
	}
	wantAdmitted := func(step string) {
		t.Helper()
		if err := steward.CheckAdmission(); err != nil {
			t.Fatalf("%s: expected admission, got %+v", step, err)
		}
	}
	wantTier := func(step string, st HostResourceStatusResult, want ResourceTier) {
		t.Helper()
		if st.Tier != want {
			t.Fatalf("%s: tier=%q, want %q (reasons=%v)", step, st.Tier, want, st.Reasons)
		}
	}
	wantReason := func(step string, st HostResourceStatusResult, want string) {
		t.Helper()
		for _, r := range st.Reasons {
			if strings.HasPrefix(r, want) {
				return
			}
		}
		t.Fatalf("%s: reasons=%v, want one starting %q", step, st.Reasons, want)
	}

	wantTier("calm", steward.Observe(calmSample()), ResourceTierClear)

	// First miss after a calm reading: elevated at once, not severe.
	st := steward.Observe(miss())
	wantTier("miss 1", st, ResourceTierElevated)
	if !slices.Contains(st.MissingSensors, sensorMemAvailMiB) {
		t.Fatalf("miss 1: missing_sensors=%v, want %q", st.MissingSensors, sensorMemAvailMiB)
	}
	wantReason("miss 1", st, "sensor_unavailable: mem_avail_mib (1/3)")
	if dirs := steward.Directives(); dirs.PauseNewLaunches || !slices.Contains(dirs.Codes, DirectiveThrottleConcurrency) {
		t.Fatalf("miss 1: directives=%+v, want throttle without pause", dirs)
	}
	wantAdmitted("miss 1")

	st = steward.Observe(miss())
	wantTier("miss 2", st, ResourceTierElevated)
	wantReason("miss 2", st, "sensor_unavailable: mem_avail_mib (2/3)")
	wantAdmitted("miss 2")

	// Third consecutive miss of the same sensor: severe, launches paused.
	st = steward.Observe(miss())
	wantTier("miss 3", st, ResourceTierSevere)
	wantReason("miss 3", st, "sensor_unavailable: mem_avail_mib (3/3)")
	if !steward.Directives().PauseNewLaunches {
		t.Fatal("miss 3: severe tier must pause new launches")
	}
	wantBusy("miss 3")

	// Recovery needs 5 consecutive complete samples; a miss inside the run resets it.
	for i := range 3 {
		wantTier(fmt.Sprintf("recovery calm %d", i+1), steward.Observe(calmSample()), ResourceTierSevere)
	}
	wantTier("miss inside recovery", steward.Observe(miss()), ResourceTierSevere)
	wantBusy("miss inside recovery")
	for i := range 4 {
		wantTier(fmt.Sprintf("restarted recovery calm %d", i+1), steward.Observe(calmSample()), ResourceTierSevere)
	}
	wantTier("restarted recovery calm 5", steward.Observe(calmSample()), ResourceTierClear)
	wantAdmitted("recovered")

	// A miss right after an elevated memory reading (below 2048 MiB) is severe at once.
	wantTier("elevated reading", steward.Observe(elevatedMemSample()), ResourceTierClear)
	st = steward.Observe(miss())
	wantTier("miss after elevated reading", st, ResourceTierSevere)
	wantReason("miss after elevated reading", st, "sensor_unavailable: mem_avail_mib (1/3)")
	wantBusy("miss after elevated reading")
	for i := range 4 {
		wantTier(fmt.Sprintf("calm %d after elevated-miss", i+1), steward.Observe(calmSample()), ResourceTierSevere)
	}
	wantTier("calm 5 after elevated-miss", steward.Observe(calmSample()), ResourceTierClear)
	wantAdmitted("recovered after elevated-miss")
}

func TestHostResourceHelloAndInlineOps(t *testing.T) {
	steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
	steward.Observe(calmSample())
	client, managed := newTestManagedRunnerForSteward(func(context.Context, codingagent.Options) (ManagedSession, error) {
		return nil, errors.New("unused")
	}, steward)
	t.Cleanup(func() { _ = managed.Close() })

	resps := roundTrip(t, Options{
		Modules: []Module{WorkbenchModule{Client: client, Managed: managed}},
	},
		Request{ID: "h1", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)},
		Request{ID: "s1", Op: OpHostResourcesStatus},
		Request{ID: "d1", Op: OpHostResourcesDirectives},
	)
	if !resps[0].OK {
		t.Fatalf("hello failed: %+v", resps[0].Error)
	}
	var hello HelloResult
	if err := json.Unmarshal(resps[0].Result, &hello); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{OpHostResourcesStatus, OpHostResourcesDirectives} {
		if !slices.Contains(hello.Ops, op) {
			t.Fatalf("hello.ops missing %q: %v", op, hello.Ops)
		}
		limit, ok := hello.OpLimits[op]
		if !ok || limit.Lane != "inline" || limit.DeadlineMS != 0 {
			t.Fatalf("op_limits[%q] = %+v, want inline with deadline 0", op, limit)
		}
	}
	if !slices.Contains(hello.ManagedCapabilities, "host_resource_steward") {
		t.Fatalf("hello.managed_capabilities missing host_resource_steward: %v", hello.ManagedCapabilities)
	}

	if !resps[1].OK {
		t.Fatalf("host.resources.status failed: %+v", resps[1].Error)
	}
	var status HostResourceStatusResult
	if err := json.Unmarshal(resps[1].Result, &status); err != nil {
		t.Fatal(err)
	}
	if !status.Active || status.Tier != ResourceTierClear {
		t.Fatalf("unexpected status result: %+v", status)
	}

	if !resps[2].OK {
		t.Fatalf("host.resources.directives failed: %+v", resps[2].Error)
	}
	var dirs HostResourceDirectivesResult
	if err := json.Unmarshal(resps[2].Result, &dirs); err != nil {
		t.Fatal(err)
	}
	if dirs.Tier != ResourceTierClear || dirs.PauseNewLaunches || len(dirs.Directives) != 0 {
		t.Fatalf("unexpected directives result: %+v", dirs)
	}
}

func TestHostResourceInlineDispatchLatency(t *testing.T) {
	blockCh := make(chan struct{})
	startedCh := make(chan struct{})
	steward := NewHostResourceSteward(HostResourceConfig{
		SkipInitialSample: true,
		Sampler: func(ctx context.Context) HostResourceSample {
			close(startedCh)
			select {
			case <-blockCh:
			case <-ctx.Done():
			}
			return calmSample()
		},
	})
	steward.Observe(calmSample())

	// Start a deliberately slow sampler tick in the background.
	tickDone := make(chan struct{})
	go func() {
		defer close(tickDone)
		steward.Tick(context.Background())
	}()
	<-startedCh

	start := time.Now()
	resps := roundTrip(t, Options{ResourceSteward: steward},
		Request{ID: "s1", Op: OpHostResourcesStatus},
		Request{ID: "d1", Op: OpHostResourcesDirectives},
	)
	elapsed := time.Since(start)
	close(blockCh)
	<-tickDone

	if !resps[0].OK || !resps[1].OK {
		t.Fatalf("inline resource ops failed: %+v %+v", resps[0].Error, resps[1].Error)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("inline resource ops took %s while sampler was blocked; must return cached snapshot immediately", elapsed)
	}
}

func TestHostResourceElevatedDirectivesInSupervisorManagedAndMavi(t *testing.T) {
	steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
	steward.Observe(calmSample())

	// 1. Direct SupervisorTelemetry check: elevated pressure must NOT cancel the turn.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sess := newScriptedSupervisorSession(5001, codingagent.Event{Text: "working"})
	sup := newSupervisedSession(sess, SupervisorConfig{
		RunID:   "run-res-1",
		Steward: steward,
		Cancel:  cancel,
	})

	for range 3 {
		steward.Observe(elevatedMemSample())
	}
	if _, err := sup.Next(ctx); err != nil {
		t.Fatalf("elevated pressure must not terminate in-flight turn, got err=%v", err)
	}
	if ctx.Err() != nil {
		t.Fatalf("elevated pressure cancelled session context: %v", ctx.Err())
	}
	snap := sup.Snapshot()
	if snap.ResourceTier != ResourceTierElevated {
		t.Fatalf("SupervisorTelemetry.ResourceTier = %q, want elevated", snap.ResourceTier)
	}
	if !slices.Contains(snap.ResourceDirectives, DirectiveThrottleConcurrency) {
		t.Fatalf("SupervisorTelemetry.ResourceDirectives = %v, want %q", snap.ResourceDirectives, DirectiveThrottleConcurrency)
	}
	if snap.ResourceHint == "" {
		t.Fatal("expected non-empty SupervisorTelemetry.ResourceHint on elevated pressure")
	}

	// 2. ManagedContinueResult check via applyTelemetry.
	job := &managedJob{supervisor: sup}
	var contRes ManagedContinueResult
	job.applyTelemetry(&contRes)
	if contRes.ResourceTier != ResourceTierElevated || !slices.Contains(contRes.ResourceDirectives, DirectiveThrottleConcurrency) || contRes.ResourceHint == "" {
		t.Fatalf("ManagedContinueResult missing elevated directives: %+v", contRes)
	}

	// 3. MaviPollResult check on a live supervised Mavi session.
	maviSess := newScriptedSupervisorSession(5002, codingagent.Event{Text: "hello"})
	maviSess.blockOnEnd = true
	runner, err := NewMaviManagedRunner(func(context.Context, codingagent.Options) (ManagedSession, error) {
		return maviSess, nil
	}, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	runner.SetResourceSteward(steward)

	startRaw, _ := json.Marshal(MaviStartParams{
		SessionID: "mavi-elevated-1",
		Provider:  "claude",
		Cwd:       t.TempDir(),
		Mode:      "ask",
	})
	if _, serr := runner.MaviStart(context.Background(), startRaw); serr != nil {
		t.Fatalf("MaviStart should be admitted under elevated pressure, got %+v", serr)
	}
	pollRaw, _ := json.Marshal(MaviPollParams{SessionID: "mavi-elevated-1", WaitMS: 10})
	pollRes, perr := runner.MaviPoll(context.Background(), pollRaw)
	if perr != nil {
		t.Fatalf("MaviPoll failed: %+v", perr)
	}
	if pollRes.ResourceTier != ResourceTierElevated || !slices.Contains(pollRes.ResourceDirectives, DirectiveThrottleConcurrency) || pollRes.ResourceHint == "" {
		t.Fatalf("MaviPollResult missing elevated directives: %+v", pollRes)
	}
	if pollRes.Ended {
		t.Fatal("elevated pressure must not end an active Mavi session")
	}
}

func TestHostResourceSevereGatesManagedPrepareAndMaviStartUntilRecovery(t *testing.T) {
	steward := newSyntheticHostResourceSteward(HostResourceConfig{SkipInitialSample: true})
	factoryCalls := 0
	client, runner := newTestManagedRunnerForSteward(func(context.Context, codingagent.Options) (ManagedSession, error) {
		factoryCalls++
		s := newScriptedSupervisorSession(6000+factoryCalls, codingagent.Event{Text: "ok"})
		s.blockOnEnd = true
		return s, nil
	}, steward)
	t.Cleanup(func() { _ = runner.Close() })

	// Drive steward to severe (3 severe samples).
	for range 3 {
		steward.Observe(severeMemSample())
	}
	if steward.Status().Tier != ResourceTierSevere {
		t.Fatalf("expected severe tier, got %q", steward.Status().Tier)
	}

	prepReq := Request{
		ID:     "prep-1",
		Op:     "work.runs.managed.prepare",
		Params: json.RawMessage(`{"id":"run-1","request_id":"req-1","expected_revision":1}`),
	}
	maviReq := Request{
		ID: "mavi-1",
		Op: OpMaviStart,
		Params: func() json.RawMessage {
			b, _ := json.Marshal(MaviStartParams{
				SessionID: "mavi-gated-1",
				Provider:  "claude",
				Cwd:       t.TempDir(),
				Mode:      "ask",
			})
			return b
		}(),
	}

	resps := roundTrip(t, Options{
		Modules: []Module{WorkbenchModule{Client: client, Managed: runner}},
	}, prepReq, maviReq)

	for i, resp := range resps {
		if resp.OK || resp.Error == nil {
			t.Fatalf("request %d expected E_BUSY rejection under severe pressure, got %+v", i, resp)
		}
		if resp.Error.Code != ErrBusy || !resp.Error.Retryable {
			t.Fatalf("request %d error = %+v, want retryable %s", i, resp.Error, ErrBusy)
		}
	}
	if factoryCalls != 0 {
		t.Fatalf("expected 0 provider launches during severe gating, got %d", factoryCalls)
	}

	// 4 calm samples are not enough to exit severe.
	for range 4 {
		steward.Observe(calmSample())
	}
	stillBlocked := roundTrip(t, Options{
		Modules: []Module{WorkbenchModule{Client: client, Managed: runner}},
	}, maviReq)[0]
	if stillBlocked.OK || stillBlocked.Error == nil || stillBlocked.Error.Code != ErrBusy {
		t.Fatalf("expected E_BUSY after only 4 calm samples, got %+v", stillBlocked)
	}

	// 5th calm sample clears severe and resumes admission.
	steward.Observe(calmSample())
	if steward.Status().Tier != ResourceTierClear {
		t.Fatalf("expected clear tier after 5 calm samples, got %q", steward.Status().Tier)
	}
	admitted := roundTrip(t, Options{
		Modules: []Module{WorkbenchModule{Client: client, Managed: runner}},
	}, maviReq)[0]
	if !admitted.OK {
		t.Fatalf("expected work.mavi.start to succeed after 5 calm samples, got %+v", admitted.Error)
	}
	if factoryCalls != 1 {
		t.Fatalf("expected 1 provider launch after recovery, got %d", factoryCalls)
	}
}

func TestHostResourceStateFileFreshAndStaleFallback(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skipf("live fallback targets linux and darwin, got %s", runtime.GOOS)
	}
	statePath := filepath.Join(t.TempDir(), "memguard", "state.json")
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)

	// Write a fresh snapshot with a distinctive pressure_level=2 and mem_avail_mib=1536.
	snap := hosttelemetry.HostSnapshot{
		PressureLevel:   hosttelemetry.IntPtr(hosttelemetry.PressureWarning),
		Load1:           hosttelemetry.Float64Ptr(2.0),
		Load1PerCPU:     hosttelemetry.Float64Ptr(0.5),
		CPUs:            4,
		SwapUsedBytes:   hosttelemetry.Uint64Ptr(256 * 1024 * 1024),
		SwapUsedFrac:    hosttelemetry.Float64Ptr(0.01),
		PhysBytes:       hosttelemetry.Uint64Ptr(64 * 1024 * 1024 * 1024),
		MemAvailMiB:     hosttelemetry.Float64Ptr(1536),
		DiskFreeGiB:     hosttelemetry.Float64Ptr(50),
		SampledAtUnixMS: now.UnixMilli(),
	}
	if err := hosttelemetry.WriteSnapshotAtomic(statePath, snap); err != nil {
		t.Fatalf("WriteSnapshotAtomic: %v", err)
	}

	// 1. Fresh state file (< 10s) is read directly by HostResourceSteward.
	curNow := now.Add(3 * time.Second)
	steward := NewHostResourceSteward(HostResourceConfig{
		StateFile: statePath,
		DiskPath:  ".",
		Now:       func() time.Time { return curNow },
	})
	st := steward.Status()
	if st.Sample.PressureLevel == nil || *st.Sample.PressureLevel != hosttelemetry.PressureWarning {
		t.Fatalf("expected fresh state file pressure_level=2, got %+v", st.Sample.PressureLevel)
	}
	if st.Sample.MemAvailMiB == nil || *st.Sample.MemAvailMiB != 1536 {
		t.Fatalf("expected fresh state file mem_avail_mib=1536, got %+v", st.Sample.MemAvailMiB)
	}
	if st.RawTier != ResourceTierElevated {
		t.Fatalf("expected raw tier elevated from state file, got %q", st.RawTier)
	}

	// 2. Stale state file (> 10s) falls back to live direct kernel sampling.
	curNow = now.Add(15 * time.Second)
	st2 := steward.Tick(context.Background())
	if st2.Sample.SampledAtUnixMS == now.UnixMilli() {
		t.Fatal("expected stale state file (>10s) to fall back to direct kernel sampler")
	}
	if len(st2.MissingSensors) != 0 {
		t.Fatalf("expected live fallback to read all sensors on %s, got missing=%v", runtime.GOOS, st2.MissingSensors)
	}
}
