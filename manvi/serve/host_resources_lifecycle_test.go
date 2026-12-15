package serve

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/bharathvbcr/Manvi/manvi/codingagent"
)

// TestHostResourceStewardWithoutPlatformSensorsDoesNotGate pins what a steward
// does on a platform with no sensor implementation at all (Windows and every
// OS other than linux and darwin). It must say it is not active and which
// sensors it lacks, and it must not refuse launches: an unsupported platform is
// not a failed reading, and treating it as one refused every managed run.
func TestHostResourceStewardWithoutPlatformSensorsDoesNotGate(t *testing.T) {
	steward := newHostResourceSteward(HostResourceConfig{}, false)
	st := steward.Status()
	if st.Active {
		t.Fatalf("a steward with no platform sensors reported active: %+v", st)
	}
	if st.Tier != ResourceTierClear {
		t.Fatalf("tier = %q, want clear for an inactive steward", st.Tier)
	}
	for _, sensor := range []string{sensorDiskFreeGiB, sensorLoad1PerCPU, sensorMemAvailMiB, sensorSwapUsedMiB} {
		if !slices.Contains(st.MissingSensors, sensor) {
			t.Fatalf("missing_sensors = %v, want %q listed", st.MissingSensors, sensor)
		}
	}
	if len(st.Reasons) == 0 {
		t.Fatal("an inactive steward must say why it is inactive")
	}
	if e := steward.CheckAdmission(); e != nil {
		t.Fatalf("an inactive steward refused admission: %+v", e)
	}
	steward.Start(context.Background())
	steward.Stop()
	if e := steward.CheckAdmission(); e != nil {
		t.Fatalf("an inactive steward refused admission after Start: %+v", e)
	}
}

// TestManagedRunnerConstructorsAttachNoUnsampledSteward pins that a runner is
// built without a host resource steward. A steward nobody starts keeps the
// snapshot it took at construction forever, so a runner that built one would
// gate launches (or report a tier) from a reading that never refreshes, and
// hello would advertise host_resource_steward for it. The serve command
// attaches one shared, started steward instead.
func TestManagedRunnerConstructorsAttachNoUnsampledSteward(t *testing.T) {
	factory := func(context.Context, codingagent.Options) (ManagedSession, error) {
		return nil, errors.New("unused")
	}
	runner, err := NewMaviManagedRunner(factory, func(err error) string { return err.Error() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = runner.Close() })
	if got := runner.ResourceSteward(); got != nil {
		t.Fatalf("NewMaviManagedRunner attached an unsampled steward: %p", got)
	}
	resps := roundTrip(t, Options{Modules: []Module{MaviModule{Managed: runner}}},
		Request{ID: "h1", Op: OpHello, Params: json.RawMessage(`{"protocol":1}`)},
	)
	if !resps[0].OK {
		t.Fatalf("hello failed: %+v", resps[0].Error)
	}
	var hello HelloResult
	if err := json.Unmarshal(resps[0].Result, &hello); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(hello.ManagedCapabilities, "host_resource_steward") {
		t.Fatalf("hello advertised host_resource_steward with no steward attached: %v", hello.ManagedCapabilities)
	}
}
