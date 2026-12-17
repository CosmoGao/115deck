package buildinfo

import (
	"runtime"
	"strings"
	"testing"
)

func TestNormalizeVersion(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "empty defaults to dev", in: "", want: "0.1.0-dev"},
		{name: "whitespace defaults to dev", in: "   ", want: "0.1.0-dev"},
		{name: "plain semver", in: "0.1.0", want: "0.1.0"},
		{name: "leading lowercase v stripped", in: "v0.1.0", want: "0.1.0"},
		{name: "leading uppercase V stripped", in: "V1.2.3", want: "1.2.3"},
		{name: "padded tag stripped", in: "  v0.1.0\n", want: "0.1.0"},
		{name: "prerelease tag stripped", in: "v0.2.0-rc.1", want: "0.2.0-rc.1"},
		{name: "dev suffix preserved", in: "v0.1.0-dev", want: "0.1.0-dev"},
		{name: "non-numeric label unchanged", in: "main", want: "main"},
		{name: "non-numeric v-prefix unchanged", in: "vnext", want: "vnext"},
		{name: "single v unchanged", in: "v", want: "v"},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := NormalizeVersion(tc.in); got != tc.want {
				t.Fatalf("NormalizeVersion(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDisplayVersionAndString(t *testing.T) {
	t.Parallel()

	info := Info{
		Version:   "v0.1.0",
		Commit:    "a9bfeba12345",
		BuildDate: "2026-12-17T10:00:00Z",
		GoVersion: "go1.24.9",
	}

	if got := info.DisplayVersion(); got != "v0.1.0" {
		t.Fatalf("DisplayVersion() = %q, want %q", got, "v0.1.0")
	}

	wantLine := "115deck v0.1.0 (commit=a9bfeba12345, built=2026-12-17T10:00:00Z, go=go1.24.9)"
	if got := info.String(); got != wantLine {
		t.Fatalf("String() = %q, want %q", got, wantLine)
	}

	nonSemver := Info{Version: "main"}
	if got := nonSemver.DisplayVersion(); got != "main" {
		t.Fatalf("DisplayVersion() for non-semver = %q, want %q", got, "main")
	}
	if !strings.Contains(nonSemver.String(), "commit=unknown, built=unknown") {
		t.Fatalf("expected unknown fallbacks in String(), got %q", nonSemver.String())
	}
}

func TestCurrentNormalizesInjectedVars(t *testing.T) {
	origVersion, origCommit, origBuildDate := Version, Commit, BuildDate
	t.Cleanup(func() {
		Version = origVersion
		Commit = origCommit
		BuildDate = origBuildDate
	})

	Version = "v0.1.0"
	Commit = " 0123456789abcdef "
	BuildDate = " 2026-12-17T12:34:56Z "

	got := Current()
	if got.Version != "0.1.0" {
		t.Fatalf("Current().Version = %q, want %q", got.Version, "0.1.0")
	}
	if got.Commit != "0123456789abcdef" {
		t.Fatalf("Current().Commit = %q, want %q", got.Commit, "0123456789abcdef")
	}
	if got.BuildDate != "2026-12-17T12:34:56Z" {
		t.Fatalf("Current().BuildDate = %q, want %q", got.BuildDate, "2026-12-17T12:34:56Z")
	}
	if got.GoVersion != runtime.Version() {
		t.Fatalf("Current().GoVersion = %q, want %q", got.GoVersion, runtime.Version())
	}

	Version = "   "
	Commit = ""
	BuildDate = ""
	fallback := Current()
	if fallback.Version != "0.1.0-dev" || fallback.Commit != "unknown" || fallback.BuildDate != "unknown" {
		t.Fatalf("unexpected fallback Info: %+v", fallback)
	}
}
