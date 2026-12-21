package sandbox

import (
	"errors"
	"os"
	"strings"
	"testing"
)

func TestCgroupContentIndicatesContainer(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    bool
	}{
		{
			name:    "bare host cgroup v2 init.scope",
			content: "0::/init.scope\n",
			want:    false,
		},
		{
			name:    "bare host cgroup v2 root",
			content: "0::/\n",
			want:    false,
		},
		{
			name:    "bare host cgroup v2 user slice",
			content: "0::/user.slice/user-1000.slice/session-1.scope\n",
			want:    false,
		},
		{
			name:    "bare host cgroup v2 docker daemon service is not a container",
			content: "0::/system.slice/docker.service\n",
			want:    false,
		},
		{
			name: "bare host cgroup v1 systemd init.scope",
			content: strings.Join([]string{
				"12:devices:/init.scope",
				"11:pids:/init.scope",
				"1:name=systemd:/init.scope",
				"0::/init.scope",
			}, "\n"),
			want: false,
		},
		{
			name: "docker cgroup v1 cgroupfs",
			content: strings.Join([]string{
				"12:cpuset:/docker/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				"11:memory:/docker/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			}, "\n"),
			want: true,
		},
		{
			name:    "docker cgroup v1 systemd driver",
			content: "1:name=systemd:/system.slice/docker-0123456789abcdef.scope\n",
			want:    true,
		},
		{
			name:    "docker cgroup v2 systemd driver",
			content: "0::/system.slice/docker-0123456789abcdef.scope\n",
			want:    true,
		},
		{
			name:    "docker cgroup v2 cgroupfs",
			content: "0::/docker/0123456789abcdef\n",
			want:    true,
		},
		{
			name:    "podman rootless cgroup v2",
			content: "0::/user.slice/user-1000.slice/user@1000.service/user.slice/libpod-abcdef0123456789.scope/container\n",
			want:    true,
		},
		{
			name:    "podman rootful cgroup v2",
			content: "0::/machine.slice/libpod-abcdef0123456789.scope\n",
			want:    true,
		},
		{
			name:    "kubernetes kubepods cgroup v2",
			content: "0::/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod123.slice/cri-containerd-456.scope\n",
			want:    true,
		},
		{
			name:    "crio cgroup v2",
			content: "0::/kubepods.slice/crio-deadbeef.scope\n",
			want:    true,
		},
		{
			name:    "lxc payload cgroup v2",
			content: "0::/lxc.payload.worker1\n",
			want:    true,
		},
		{
			name:    "empty and malformed lines",
			content: "\nnot-a-cgroup-line\n0::\n",
			want:    false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := cgroupContentIndicatesContainer(tc.content); got != tc.want {
				t.Fatalf("cgroupContentIndicatesContainer(%q) = %v, want %v", tc.content, got, tc.want)
			}
		})
	}
}

func TestCheckOuterContainerBoundaryCorroboration(t *testing.T) {
	noFile := func(string) ([]byte, error) { return nil, os.ErrNotExist }
	noLink := func(string) (string, error) { return "", os.ErrNotExist }
	hostNS := func(path string) (string, error) {
		switch path {
		case "/proc/self/ns/pid":
			return linuxInitPIDNSInode, nil
		case "/proc/self/ns/cgroup":
			return linuxInitCgroupNSInode, nil
		default:
			return "", os.ErrNotExist
		}
	}

	t.Run("no root marker fails closed even with container cgroup", func(t *testing.T) {
		got := checkOuterContainerBoundary(
			"linux",
			func() bool { return false },
			func(string) ([]byte, error) { return []byte("0::/system.slice/docker-1234.scope\n"), nil },
			func(string) (string, error) { return "pid:[4026539999]", nil },
		)
		if got {
			t.Fatal("expected false when root marker is absent")
		}
	})

	t.Run("bare linux host with stale root marker fails closed", func(t *testing.T) {
		got := checkOuterContainerBoundary(
			"linux",
			func() bool { return true },
			func(string) ([]byte, error) { return []byte("0::/init.scope\n"), nil },
			hostNS,
		)
		if got {
			t.Fatal("expected stale root marker on bare linux host to fail closed")
		}
	})

	t.Run("bare linux host with root marker and unreadable proc fails closed", func(t *testing.T) {
		got := checkOuterContainerBoundary(
			"linux",
			func() bool { return true },
			noFile,
			noLink,
		)
		if got {
			t.Fatal("expected uncorroborated root marker on linux without proc evidence to fail closed")
		}
	})

	t.Run("linux docker cgroup v1 corroborates root marker", func(t *testing.T) {
		got := checkOuterContainerBoundary(
			"linux",
			func() bool { return true },
			func(path string) ([]byte, error) {
				if path == "/proc/1/cgroup" {
					return []byte("12:memory:/docker/abcdef123456\n"), nil
				}
				return nil, os.ErrNotExist
			},
			hostNS,
		)
		if !got {
			t.Fatal("expected docker cgroup v1 to corroborate root marker")
		}
	})

	t.Run("linux podman cgroup v2 corroborates root marker", func(t *testing.T) {
		got := checkOuterContainerBoundary(
			"linux",
			func() bool { return true },
			func(path string) ([]byte, error) {
				if path == "/proc/1/cgroup" {
					return []byte("0::/machine.slice/libpod-abcdef123456.scope\n"), nil
				}
				return nil, os.ErrNotExist
			},
			hostNS,
		)
		if !got {
			t.Fatal("expected podman cgroup v2 to corroborate root marker")
		}
	})

	t.Run("linux cgroup v2 with private cgroupns (0::/) corroborated by non-init PID namespace", func(t *testing.T) {
		got := checkOuterContainerBoundary(
			"linux",
			func() bool { return true },
			func(string) ([]byte, error) { return []byte("0::/\n"), nil },
			func(path string) (string, error) {
				if path == "/proc/self/ns/pid" {
					return "pid:[4026532450]", nil
				}
				return linuxInitCgroupNSInode, nil
			},
		)
		if !got {
			t.Fatal("expected non-init PID namespace to corroborate cgroupns container")
		}
	})

	t.Run("linux --pid=host container corroborated by non-init cgroup namespace", func(t *testing.T) {
		got := checkOuterContainerBoundary(
			"linux",
			func() bool { return true },
			func(string) ([]byte, error) { return []byte("0::/\n"), nil },
			func(path string) (string, error) {
				if path == "/proc/self/ns/pid" {
					return linuxInitPIDNSInode, nil
				}
				if path == "/proc/self/ns/cgroup" {
					return "cgroup:[4026532451]", nil
				}
				return "", os.ErrNotExist
			},
		)
		if !got {
			t.Fatal("expected non-init cgroup namespace to corroborate --pid=host container")
		}
	})

	t.Run("macOS / non-linux without /proc preserves root marker detection", func(t *testing.T) {
		for _, goos := range []string{"darwin", "windows"} {
			got := checkOuterContainerBoundary(
				goos,
				func() bool { return true },
				noFile,
				noLink,
			)
			if !got {
				t.Fatalf("expected root marker on %s without /proc to succeed", goos)
			}
		}
	})
}

func TestCurrentIsolationPostureNeverDowngradesVerifiedContainer(t *testing.T) {
	StubOuterContainerMarkerForTest(t, true)
	for _, envPosture := range []string{"", string(PostureNative), string(PostureContained), string(PostureContainer)} {
		t.Setenv("WAYLODE_ISOLATION_POSTURE", envPosture)
		t.Setenv("WAYLODE_SANDBOX_OWNER", string(OwnerNone))
		if got := CurrentIsolationPosture(); got != PostureContainer {
			t.Fatalf("verified container with WAYLODE_ISOLATION_POSTURE=%q returned %q, want %q", envPosture, got, PostureContainer)
		}
	}

	// On a bare host, PostureContained and stricter owners remain honored monotonically.
	StubOuterContainerMarkerForTest(t, false)
	t.Setenv("WAYLODE_ISOLATION_POSTURE", string(PostureNative))
	t.Setenv("WAYLODE_SANDBOX_OWNER", string(OwnerWaylodeBwrap))
	if got := CurrentIsolationPosture(); got != PostureContained {
		t.Fatalf("WAYLODE_ISOLATION_POSTURE=native with WAYLODE_SANDBOX_OWNER=waylode_bwrap = %q, want %q", got, PostureContained)
	}
	t.Setenv("WAYLODE_ISOLATION_POSTURE", string(PostureContained))
	t.Setenv("WAYLODE_SANDBOX_OWNER", "")
	if got := CurrentIsolationPosture(); got != PostureContained {
		t.Fatalf("WAYLODE_ISOLATION_POSTURE=contained = %q, want %q", got, PostureContained)
	}
}

func TestResolveEffectiveIsolationProbesV204ToV207(t *testing.T) {
	t.Run("V2-04: bare host rejects spoofed WAYLODE_SANDBOX_OWNER=oci_container", func(t *testing.T) {
		StubOuterContainerMarkerForTest(t, false)
		t.Setenv("WAYLODE_SANDBOX_OWNER", string(OwnerOCIContainer))
		t.Setenv("WAYLODE_ISOLATION_POSTURE", "")
		t.Setenv("WAYLODE_CONTAINER_RUNTIME", "")

		for _, pol := range []*IsolationPolicy{
			nil,
			{Posture: PostureNative},
			{Posture: PostureContained},
			{Posture: PostureContainer, Runtime: RuntimeDocker},
		} {
			if _, _, err := ResolveEffectiveIsolation(t.Context(), IsolationResolveRequest{
				Provider: "claude",
				Mode:     "build",
				Policy:   pol,
			}); err == nil {
				t.Fatalf("V2-04: expected fail-closed error for policy %+v with spoofed WAYLODE_SANDBOX_OWNER", pol)
			}
		}
	})

	t.Run("V2-05: bare host rejects spoofed WAYLODE_ISOLATION_POSTURE=container", func(t *testing.T) {
		StubOuterContainerMarkerForTest(t, false)
		t.Setenv("WAYLODE_SANDBOX_OWNER", "")
		t.Setenv("WAYLODE_ISOLATION_POSTURE", string(PostureContainer))
		t.Setenv("WAYLODE_CONTAINER_RUNTIME", string(RuntimeDocker))

		for _, pol := range []*IsolationPolicy{
			nil,
			{Posture: PostureNative},
			{Posture: PostureContained},
			{Posture: PostureContainer, Runtime: RuntimeDocker},
		} {
			if _, _, err := ResolveEffectiveIsolation(t.Context(), IsolationResolveRequest{
				Provider: "claude",
				Mode:     "build",
				Policy:   pol,
			}); err == nil {
				t.Fatalf("V2-05: expected fail-closed error for policy %+v with spoofed WAYLODE_ISOLATION_POSTURE=container", pol)
			}
		}
	})

	t.Run("V2-07: contained parent refuses native downgrade", func(t *testing.T) {
		StubOuterContainerMarkerForTest(t, false)
		t.Setenv("WAYLODE_SANDBOX_OWNER", "")
		t.Setenv("WAYLODE_ISOLATION_POSTURE", string(PostureContained))
		t.Setenv("WAYLODE_CONTAINER_RUNTIME", "")

		for _, pol := range []*IsolationPolicy{nil, {Posture: PostureNative}} {
			_, _, err := ResolveEffectiveIsolation(t.Context(), IsolationResolveRequest{
				Provider: "claude",
				Mode:     "build",
				Policy:   pol,
			})
			if err == nil || !strings.Contains(err.Error(), "monotonic containment") {
				t.Fatalf("V2-07: expected monotonic containment refusal for policy %+v, got %v", pol, err)
			}
		}

		// Contained -> Contained succeeds.
		eff, env, err := ResolveEffectiveIsolation(t.Context(), IsolationResolveRequest{
			Provider: "claude",
			Mode:     "build",
			Policy:   &IsolationPolicy{Posture: PostureContained},
		})
		if err != nil {
			t.Fatalf("contained->contained failed: %v", err)
		}
		if eff.Posture != PostureContained || eff.Owner != OwnerProviderClaude || len(env) == 0 {
			t.Fatalf("unexpected contained result: eff=%+v env=%v", eff, env)
		}
	})

	t.Run("verified outer container upgrades contained request and enforces container posture", func(t *testing.T) {
		StubOuterContainerMarkerForTest(t, true)
		t.Setenv("WAYLODE_SANDBOX_OWNER", "")
		t.Setenv("WAYLODE_ISOLATION_POSTURE", "")
		t.Setenv("WAYLODE_CONTAINER_RUNTIME", "")

		// Native request still refused inside verified container.
		if _, _, err := ResolveEffectiveIsolation(t.Context(), IsolationResolveRequest{
			Provider: "claude",
			Mode:     "build",
			Policy:   &IsolationPolicy{Posture: PostureNative},
		}); err == nil || !strings.Contains(err.Error(), "monotonic containment") {
			t.Fatalf("expected monotonic refusal for native inside verified container, got %v", err)
		}

		// Contained request upgrades to PostureContainer with verified owner.
		eff, env, err := ResolveEffectiveIsolation(t.Context(), IsolationResolveRequest{
			Provider: "claude",
			Mode:     "bypass",
			Policy: &IsolationPolicy{
				Posture: PostureContained,
				Runtime: RuntimeRemoteSSH,
				Egress:  EgressPolicy{Mode: EgressDenyAll},
			},
		})
		if err != nil {
			t.Fatalf("contained inside verified container failed: %v", err)
		}
		if eff.Posture != PostureContainer || eff.Owner != OwnerRemoteContainer || eff.EgressMode != EgressDenyAll {
			t.Fatalf("unexpected verified container receipt: %+v", eff)
		}
		if !strings.Contains(strings.Join(env, "\n"), "WAYLODE_SANDBOX_OWNER=remote_container") {
			t.Fatalf("missing remote_container owner in env: %v", env)
		}
	})

	t.Run("unsupported OS returns ErrUnsupportedOS for host-owned provider", func(t *testing.T) {
		StubOuterContainerMarkerForTest(t, false)
		t.Setenv("WAYLODE_SANDBOX_OWNER", "")
		t.Setenv("WAYLODE_ISOLATION_POSTURE", "")
		_, _, err := ResolveEffectiveIsolation(t.Context(), IsolationResolveRequest{
			Provider: "grok",
			Mode:     "build",
			Policy:   &IsolationPolicy{Posture: PostureContained},
			GOOS:     "windows",
		})
		if !errors.Is(err, ErrUnsupportedOS) {
			t.Fatalf("expected ErrUnsupportedOS, got %v", err)
		}
	})
}
