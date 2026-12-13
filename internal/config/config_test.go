package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestDefaults(t *testing.T) {
	t.Setenv("BEEHIVE_CONFIG_DIR", t.TempDir())
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.AgentCmd != "opencode" || c.TTLMinutes != 60 || c.MaxTurns != 15 || c.RejectLimit != 3 || c.TurnIdleTimeoutMinutes != 15 {
		t.Fatalf("bad defaults: %+v", c)
	}
}

// TestAbortOnRemoteFailureDefault: unset => the effective setting is true (the
// historical fatal-on-unreachable-remote behavior), and the default pointer is
// non-nil so Load() always resolves it.
// TestAgentEphemeralDefault: unset agent_ephemeral reads false via the accessor
// (default is the shared long-lived server at AgentURL).
func TestAgentEphemeralDefault(t *testing.T) {
	t.Setenv("BEEHIVE_CONFIG_DIR", t.TempDir())
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.AgentEphemeral != nil {
		t.Fatalf("agent_ephemeral default should be nil (unset), got %v", *c.AgentEphemeral)
	}
	if c.AgentIsEphemeral() {
		t.Fatal("AgentIsEphemeral() should default to false")
	}
	if (Config{}).AgentIsEphemeral() {
		t.Fatal("zero Config AgentIsEphemeral() should be false")
	}
}

// TestAgentEphemeralOverride: an explicit `agent_ephemeral: true` in a config
// layer flips the effective setting on.
func TestAgentEphemeralOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BEEHIVE_CONFIG_DIR", dir)
	write(t, filepath.Join(dir, "config.yaml"), "agent_ephemeral: true\n")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.AgentEphemeral == nil || !*c.AgentEphemeral {
		t.Fatalf("agent_ephemeral: true not applied: %+v", c.AgentEphemeral)
	}
	if !c.AgentIsEphemeral() {
		t.Fatal("AgentIsEphemeral() should be true after explicit override")
	}
}

func TestAbortOnRemoteFailureDefault(t *testing.T) {
	t.Setenv("BEEHIVE_CONFIG_DIR", t.TempDir())
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.AbortOnRemoteFailure == nil {
		t.Fatal("AbortOnRemoteFailure default should be a non-nil pointer")
	}
	if !c.AbortsOnRemoteFailure() {
		t.Fatal("AbortsOnRemoteFailure() should default to true")
	}
}

// TestAbortOnRemoteFailureOverride: an explicit `abort_on_remote_failure: false`
// in a config layer flips the effective setting, and a nil pointer (never set)
// still reads true via the accessor.
func TestAbortOnRemoteFailureOverride(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("BEEHIVE_CONFIG_DIR", dir)
	write(t, filepath.Join(dir, "config.yaml"), "abort_on_remote_failure: false\n")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.AbortOnRemoteFailure == nil || *c.AbortOnRemoteFailure {
		t.Fatalf("abort_on_remote_failure: false not applied: %+v", c.AbortOnRemoteFailure)
	}
	if c.AbortsOnRemoteFailure() {
		t.Fatal("AbortsOnRemoteFailure() should be false after explicit override")
	}
	// A bare Config (no layer set the pointer) reads true through the accessor.
	if !(Config{}).AbortsOnRemoteFailure() {
		t.Fatal("a nil AbortOnRemoteFailure must read true via the accessor")
	}
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mkdir creates dir (and parents) or fails the test; used to make a candidate
// user config scope "exist" for resolveDir's existence probe.
func mkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

// TestResolveDir locks in the USER-FIRST resolution order and its existence
// probing (config-dir-user-first): $BEEHIVE_CONFIG_DIR (verbatim, even if it does
// not exist) -> an EXISTING ${XDG_CONFIG_HOME:-~/.config}/beehive (a relative
// XDG_CONFIG_HOME ignored per the XDG spec) -> DefaultDir (/etc/beehive) as the
// unconditional final fallback (never stat-probed). Every case sets all three env
// vars so the real environment can never leak into the result.
func TestResolveDir(t *testing.T) {
	cases := []struct {
		name  string
		setup func(t *testing.T) string // sets env + dirs, returns the wanted dir
	}{
		{
			// The explicit override wins and is used verbatim even when it does not
			// exist (so a fresh scaffold can create it) — and even when a usable
			// per-user dir is also present.
			name: "override wins verbatim even if absent",
			setup: func(t *testing.T) string {
				home := t.TempDir()
				mkdir(t, filepath.Join(home, ".config", "beehive")) // present but not chosen
				t.Setenv("HOME", home)
				t.Setenv("XDG_CONFIG_HOME", "")
				override := filepath.Join(t.TempDir(), "no-such-dir")
				t.Setenv("BEEHIVE_CONFIG_DIR", override)
				return override
			},
		},
		{
			// XDG_CONFIG_HOME (absolute) is honored: an existing <xdg>/beehive wins,
			// over the ~/.config fallback (HOME points elsewhere).
			name: "existing XDG_CONFIG_HOME/beehive wins over HOME",
			setup: func(t *testing.T) string {
				t.Setenv("BEEHIVE_CONFIG_DIR", "")
				home := t.TempDir()
				mkdir(t, filepath.Join(home, ".config", "beehive")) // present but not chosen
				t.Setenv("HOME", home)
				xdg := t.TempDir()
				t.Setenv("XDG_CONFIG_HOME", xdg)
				want := filepath.Join(xdg, "beehive")
				mkdir(t, want)
				return want
			},
		},
		{
			// A relative XDG_CONFIG_HOME is invalid per the XDG spec: it is ignored
			// and resolution falls back to an existing ~/.config/beehive.
			name: "relative XDG_CONFIG_HOME ignored, falls back to ~/.config",
			setup: func(t *testing.T) string {
				t.Setenv("BEEHIVE_CONFIG_DIR", "")
				t.Setenv("XDG_CONFIG_HOME", "relative/config") // not absolute -> ignored
				home := t.TempDir()
				t.Setenv("HOME", home)
				want := filepath.Join(home, ".config", "beehive")
				mkdir(t, want)
				return want
			},
		},
		{
			// XDG unset: an existing ~/.config/beehive is picked.
			name: "existing ~/.config/beehive picked when XDG unset",
			setup: func(t *testing.T) string {
				t.Setenv("BEEHIVE_CONFIG_DIR", "")
				t.Setenv("XDG_CONFIG_HOME", "")
				home := t.TempDir()
				t.Setenv("HOME", home)
				want := filepath.Join(home, ".config", "beehive")
				mkdir(t, want)
				return want
			},
		},
		{
			// Existence probing: HOME is set but ~/.config/beehive does NOT exist, so
			// the user scope is skipped and the system default is used.
			name: "absent user dir falls through to /etc/beehive",
			setup: func(t *testing.T) string {
				t.Setenv("BEEHIVE_CONFIG_DIR", "")
				t.Setenv("XDG_CONFIG_HOME", "")
				t.Setenv("HOME", t.TempDir()) // no .config/beehive created
				return DefaultDir
			},
		},
		{
			// Existence probing on the XDG branch: an absolute XDG_CONFIG_HOME whose
			// beehive subdir is absent falls through to the system default.
			name: "absent XDG_CONFIG_HOME/beehive falls through to /etc/beehive",
			setup: func(t *testing.T) string {
				t.Setenv("BEEHIVE_CONFIG_DIR", "")
				t.Setenv("HOME", "")
				t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // absolute, but no beehive subdir
				return DefaultDir
			},
		},
		{
			// No override, no HOME, no XDG: there is no user scope, so the
			// unconditional system default is returned (never stat-probed).
			name: "HOME and XDG unset falls through to /etc/beehive",
			setup: func(t *testing.T) string {
				t.Setenv("BEEHIVE_CONFIG_DIR", "")
				t.Setenv("HOME", "")
				t.Setenv("XDG_CONFIG_HOME", "")
				return DefaultDir
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			want := tc.setup(t)
			if got := resolveDir(); got != want {
				t.Fatalf("resolveDir() = %q, want %q", got, want)
			}
		})
	}
}

// TestResolveLayering checks per-scope precedence field-by-field: a field set in
// a more specific layer wins (submodule > global > host > default), and an unset
// field falls through to the next-lower layer.
func TestResolveLayering(t *testing.T) {
	hostDir := t.TempDir()
	root := t.TempDir()
	t.Setenv("BEEHIVE_CONFIG_DIR", hostDir)

	// Host layer: sets agent_url (kept), and model/ttl/temperature/max_tokens
	// that more specific layers override.
	write(t, filepath.Join(hostDir, "config.yaml"), `
agent_url: http://host:1
model: host/model
ttl_minutes: 11
temperature: 0.1
max_tokens: 100
`)
	// In-repo global: overrides model+ttl, sets max_turns (kept), bumps temperature.
	write(t, filepath.Join(root, "config.yaml"), `
model: global/model
ttl_minutes: 22
max_turns: 7
temperature: 0.2
`)
	// Per-submodule: most specific; overrides model, temperature, max_tokens.
	write(t, filepath.Join(root, "submodules", "x", "config.yaml"), `
model: sub/model
temperature: 0.3
max_tokens: 500
`)

	c, err := Resolve(root, "x")
	if err != nil {
		t.Fatal(err)
	}

	// submodule wins (set in the most specific layer)
	if c.Model != "sub/model" {
		t.Errorf("Model = %q, want sub/model (submodule wins)", c.Model)
	}
	if c.Temperature != 0.3 {
		t.Errorf("Temperature = %v, want 0.3 (submodule wins)", c.Temperature)
	}
	if c.MaxTokens != 500 {
		t.Errorf("MaxTokens = %d, want 500 (submodule wins)", c.MaxTokens)
	}
	// global wins (submodule unset, global set)
	if c.TTLMinutes != 22 {
		t.Errorf("TTLMinutes = %d, want 22 (global wins over host)", c.TTLMinutes)
	}
	if c.MaxTurns != 7 {
		t.Errorf("MaxTurns = %d, want 7 (only global sets it)", c.MaxTurns)
	}
	// host wins (global+submodule unset, host set)
	if c.AgentURL != "http://host:1" {
		t.Errorf("AgentURL = %q, want http://host:1 (only host sets it)", c.AgentURL)
	}
	// default falls through (no layer sets it)
	if c.AgentCmd != "opencode" {
		t.Errorf("AgentCmd = %q, want opencode (default falls through)", c.AgentCmd)
	}
	if c.RejectLimit != 3 {
		t.Errorf("RejectLimit = %d, want 3 (default falls through)", c.RejectLimit)
	}
}

// TestResolveNoSubmoduleLayer confirms submodule="" resolves only host+global,
// and that an absent submodule file is a skipped layer (global stays most
// specific) rather than an error.
func TestResolveNoSubmoduleLayer(t *testing.T) {
	hostDir := t.TempDir()
	root := t.TempDir()
	t.Setenv("BEEHIVE_CONFIG_DIR", hostDir)

	write(t, filepath.Join(hostDir, "config.yaml"), "model: host/model\nagent_url: http://host:1\n")
	write(t, filepath.Join(root, "config.yaml"), "model: global/model\n")

	c, err := Resolve(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if c.Model != "global/model" {
		t.Errorf("Model = %q, want global/model (global wins, no submodule)", c.Model)
	}
	if c.AgentURL != "http://host:1" {
		t.Errorf("AgentURL = %q, want http://host:1 (host falls through)", c.AgentURL)
	}

	// A submodule with no override file falls through to global.
	c2, err := Resolve(root, "missing")
	if err != nil {
		t.Fatal(err)
	}
	if c2.Model != "global/model" {
		t.Errorf("Model = %q, want global/model (missing submodule file is a no-op)", c2.Model)
	}
}

// TestResolveBareInstall confirms a host with no config files at all resolves to
// the built-in Defaults (single-host install works unconfigured).
func TestResolveBareInstall(t *testing.T) {
	hostDir := t.TempDir()
	root := t.TempDir()
	t.Setenv("BEEHIVE_CONFIG_DIR", hostDir)

	c, err := Resolve(root, "x")
	if err != nil {
		t.Fatal(err)
	}
	want := Defaults(hostDir)
	if !reflect.DeepEqual(c, want) {
		t.Fatalf("bare Resolve = %+v, want Defaults %+v", c, want)
	}
	// The inert default: no build_env anywhere ⇒ BuildEnv stays nil, so a normal
	// host is unaffected (no export, byte-identical preamble).
	if c.BuildEnv != nil {
		t.Fatalf("bare Resolve BuildEnv = %v, want nil (inert default)", c.BuildEnv)
	}
}

// TestResolveMalformedErrors confirms a present-but-malformed layer surfaces an
// error instead of being silently swallowed.
func TestResolveMalformedErrors(t *testing.T) {
	hostDir := t.TempDir()
	root := t.TempDir()
	t.Setenv("BEEHIVE_CONFIG_DIR", hostDir)
	write(t, filepath.Join(root, "config.yaml"), "model: : : not yaml\n\t- broken")

	if _, err := Resolve(root, ""); err == nil {
		t.Fatal("expected error for malformed config layer, got nil")
	}
}

// TestResolveModelsLayering checks the per-kind model map (honeybee-model-routing):
// a kind set in a more specific layer wins, layers merge key-by-key (an unset kind
// falls through rather than the whole map being replaced), and a kind with no entry
// anywhere falls through to the single Model — so code Work keeps the strong model
// while trivial kinds route cheap.
func TestResolveModelsLayering(t *testing.T) {
	hostDir := t.TempDir()
	root := t.TempDir()
	t.Setenv("BEEHIVE_CONFIG_DIR", hostDir)

	// Host: the fallback Model (strong) + cheap review/reconcile.
	write(t, filepath.Join(hostDir, "config.yaml"), `
model: strong/model
models:
  review: cheap/host
  reconcile: cheap/host
`)
	// Global: override reconcile, add arbitrate (review untouched -> host shows through).
	write(t, filepath.Join(root, "config.yaml"), `
models:
  reconcile: cheap/global
  arbitrate: cheap/global
`)
	// Submodule (most specific): override review only.
	write(t, filepath.Join(root, "submodules", "x", "config.yaml"), `
models:
  review: cheap/sub
`)

	c, err := Resolve(root, "x")
	if err != nil {
		t.Fatal(err)
	}
	// submodule wins for review (set in the most specific layer)
	if got := c.ModelFor("review"); got != "cheap/sub" {
		t.Errorf("ModelFor(review) = %q, want cheap/sub (submodule wins)", got)
	}
	// global wins for reconcile (over host); merged key-by-key so review survives
	if got := c.ModelFor("reconcile"); got != "cheap/global" {
		t.Errorf("ModelFor(reconcile) = %q, want cheap/global (global over host)", got)
	}
	// arbitrate only set at global (host/submodule unset for it)
	if got := c.ModelFor("arbitrate"); got != "cheap/global" {
		t.Errorf("ModelFor(arbitrate) = %q, want cheap/global", got)
	}
	// work has no per-kind entry: falls through to the strong fallback Model
	if got := c.ModelFor("work"); got != "strong/model" {
		t.Errorf("ModelFor(work) = %q, want strong/model (fall through to Model)", got)
	}
}

// TestResolveTagsLayering checks the config-declared session-tag map
// (stats-tag-model): it deep-merges THREE levels down (facet -> facet-value ->
// tag-key), so a more specific layer overrides a single leaf label while its
// siblings fall through, a facet/value present in only one layer survives, and a
// blank leaf never overrides a lower layer (zero == unset) — the same layering
// discipline as Models/BuildEnv, one level deeper.
func TestResolveTagsLayering(t *testing.T) {
	hostDir := t.TempDir()
	root := t.TempDir()
	t.Setenv("BEEHIVE_CONFIG_DIR", hostDir)

	// Host: a cohort+region on submodule x, and a tier on one model.
	write(t, filepath.Join(hostDir, "config.yaml"), `
tags:
  submodule:
    x:
      cohort: host
      region: us
  model:
    strong/model:
      tier: frontier
`)
	// Global: override the cohort leaf (region untouched -> host shows through),
	// and add a tier for a different model value.
	write(t, filepath.Join(root, "config.yaml"), `
tags:
  submodule:
    x:
      cohort: global
  model:
    cheap/model:
      tier: budget
`)
	// Submodule (most specific): add a squad leaf, and a BLANK region that must
	// NOT wipe the host's value (zero == unset).
	write(t, filepath.Join(root, "submodules", "x", "config.yaml"), `
tags:
  submodule:
    x:
      squad: red
      region: ""
`)

	c, err := Resolve(root, "x")
	if err != nil {
		t.Fatal(err)
	}
	sub := c.Tags["submodule"]["x"]
	// global wins for the cohort leaf (over host)
	if sub["cohort"] != "global" {
		t.Errorf("tags submodule.x.cohort = %q, want global (global over host)", sub["cohort"])
	}
	// region set only at host, blanked at submodule: survives (key-by-key merge +
	// zero == unset)
	if sub["region"] != "us" {
		t.Errorf("tags submodule.x.region = %q, want us (host survives; blank leaf never overrides)", sub["region"])
	}
	// squad set only at the submodule layer
	if sub["squad"] != "red" {
		t.Errorf("tags submodule.x.squad = %q, want red", sub["squad"])
	}
	// A facet/value present in only one layer each survives the merge.
	if got := c.Tags["model"]["strong/model"]["tier"]; got != "frontier" {
		t.Errorf("tags model.strong/model.tier = %q, want frontier (host only)", got)
	}
	if got := c.Tags["model"]["cheap/model"]["tier"]; got != "budget" {
		t.Errorf("tags model.cheap/model.tier = %q, want budget (global only)", got)
	}
}

// TestModelForInert confirms the inert defaults: an empty config routes nothing
// ("" for every kind — the runner keeps the client's own model), and a host that
// set only a single Model resolves every kind to it (single-model host unchanged).
func TestModelForInert(t *testing.T) {
	var empty Config
	if got := empty.ModelFor("work"); got != "" {
		t.Errorf("empty ModelFor(work) = %q, want \"\" (inert: no routing configured)", got)
	}
	solo := Config{Model: "solo/model"}
	for _, kind := range []string{"work", "reconcile", "review", "arbitrate", "bootstrap"} {
		if got := solo.ModelFor(kind); got != "solo/model" {
			t.Errorf("single-model ModelFor(%s) = %q, want solo/model", kind, got)
		}
	}
}

// TestResolveBuildEnvLayering checks the build_env map layers per KEY (not
// whole-map): a key set in a more specific layer wins, a key set only in a lower
// layer falls through, and a submodule with NO build_env inherits the accumulated
// map unchanged (fall-through, not wiped). This is the runner-owned host build
// env (CGO_ENABLED=0 + redirected tmp/cache) the honeybee must stop re-deriving.
func TestResolveBuildEnvLayering(t *testing.T) {
	hostDir := t.TempDir()
	root := t.TempDir()
	t.Setenv("BEEHIVE_CONFIG_DIR", hostDir)

	// Host: sets the base host env (the LOCALS.md-documented static+root-fs fix).
	write(t, filepath.Join(hostDir, "config.yaml"), `
build_env:
  CGO_ENABLED: "0"
  GOTMPDIR: /host/tmp
  TMPDIR: /host/tmp
  GOCACHE: /host/cache
`)
	// Global: overrides one key (GOCACHE) and adds one (GOFLAGS); leaves the rest.
	write(t, filepath.Join(root, "config.yaml"), `
build_env:
  GOCACHE: /global/cache
  GOFLAGS: -mod=vendor
`)
	// Submodule: overrides one key (GOTMPDIR); everything else falls through.
	write(t, filepath.Join(root, "submodules", "x", "config.yaml"), `
build_env:
  GOTMPDIR: /sub/tmp
`)

	c, err := Resolve(root, "x")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"CGO_ENABLED": "0",             // host only, falls through both layers
		"TMPDIR":      "/host/tmp",     // host only, falls through
		"GOCACHE":     "/global/cache", // global overrides host
		"GOFLAGS":     "-mod=vendor",   // added by global
		"GOTMPDIR":    "/sub/tmp",      // submodule overrides host
	}
	if !reflect.DeepEqual(c.BuildEnv, want) {
		t.Fatalf("BuildEnv = %#v, want %#v", c.BuildEnv, want)
	}

	// A submodule with NO build_env inherits host+global unchanged (fall-through,
	// not wiped) — the map must survive a layer that sets nothing.
	c2, err := Resolve(root, "missing")
	if err != nil {
		t.Fatal(err)
	}
	want2 := map[string]string{
		"CGO_ENABLED": "0",
		"GOTMPDIR":    "/host/tmp",
		"TMPDIR":      "/host/tmp",
		"GOCACHE":     "/global/cache",
		"GOFLAGS":     "-mod=vendor",
	}
	if !reflect.DeepEqual(c2.BuildEnv, want2) {
		t.Fatalf("fall-through BuildEnv = %#v, want %#v", c2.BuildEnv, want2)
	}

	// Layering must not mutate a lower layer's map: re-resolving the host-only
	// scope still yields exactly the host keys (submodule/global edits built fresh
	// maps, never aliased the host's).
	hostOnly, err := Resolve(root, "")
	if err != nil {
		t.Fatal(err)
	}
	if v := hostOnly.BuildEnv["GOTMPDIR"]; v != "/host/tmp" {
		t.Fatalf("host-scope GOTMPDIR = %q, want /host/tmp (a more specific layer mutated the host map)", v)
	}
}

// TestResolveHarnessDefault confirms omitting the harness key at every layer
// resolves to "opencode" — the exact pre-existing behavior — and that PiBin/
// PiThinking stay their zero value, so an install that never sets `harness:`
// gets a byte-identical Config surface to before this field existed.
func TestResolveHarnessDefault(t *testing.T) {
	hostDir := t.TempDir()
	root := t.TempDir()
	t.Setenv("BEEHIVE_CONFIG_DIR", hostDir)
	write(t, filepath.Join(root, "config.yaml"), "model: global/model\n")

	c, err := Resolve(root, "x")
	if err != nil {
		t.Fatal(err)
	}
	if c.Harness != "opencode" {
		t.Errorf("Harness = %q, want opencode (default, no layer set it)", c.Harness)
	}
	if c.PiBin != "" || c.PiThinking != "" {
		t.Errorf("PiBin/PiThinking = %q/%q, want empty (opencode harness ignores them)", c.PiBin, c.PiThinking)
	}
}

// TestResolveHarnessLayering proves harness=pi resolves with the SAME
// most-specific-wins precedence as every other setting, at each of the three
// layers in turn, and that the pi-specific fields (pi_bin/pi_thinking) merge
// with the same rule.
func TestResolveHarnessLayering(t *testing.T) {
	t.Run("host sets it", func(t *testing.T) {
		hostDir := t.TempDir()
		root := t.TempDir()
		t.Setenv("BEEHIVE_CONFIG_DIR", hostDir)
		write(t, filepath.Join(hostDir, "config.yaml"), "harness: pi\npi_bin: /opt/pi/bin/pi\npi_thinking: high\n")

		c, err := Resolve(root, "x")
		if err != nil {
			t.Fatal(err)
		}
		if c.Harness != "pi" {
			t.Errorf("Harness = %q, want pi (only host sets it)", c.Harness)
		}
		if c.PiBin != "/opt/pi/bin/pi" {
			t.Errorf("PiBin = %q, want /opt/pi/bin/pi", c.PiBin)
		}
		if c.PiThinking != "high" {
			t.Errorf("PiThinking = %q, want high", c.PiThinking)
		}
	})

	t.Run("global overrides host", func(t *testing.T) {
		hostDir := t.TempDir()
		root := t.TempDir()
		t.Setenv("BEEHIVE_CONFIG_DIR", hostDir)
		write(t, filepath.Join(hostDir, "config.yaml"), "harness: opencode\n")
		write(t, filepath.Join(root, "config.yaml"), "harness: pi\npi_bin: pi\n")

		c, err := Resolve(root, "x")
		if err != nil {
			t.Fatal(err)
		}
		if c.Harness != "pi" {
			t.Errorf("Harness = %q, want pi (global wins over host)", c.Harness)
		}
	})

	t.Run("per-submodule overrides global", func(t *testing.T) {
		hostDir := t.TempDir()
		root := t.TempDir()
		t.Setenv("BEEHIVE_CONFIG_DIR", hostDir)
		write(t, filepath.Join(root, "config.yaml"), "harness: opencode\n")
		write(t, filepath.Join(root, "submodules", "x", "config.yaml"), "harness: pi\npi_thinking: low\n")

		c, err := Resolve(root, "x")
		if err != nil {
			t.Fatal(err)
		}
		if c.Harness != "pi" {
			t.Errorf("Harness = %q, want pi (submodule wins over global)", c.Harness)
		}
		if c.PiThinking != "low" {
			t.Errorf("PiThinking = %q, want low (submodule wins)", c.PiThinking)
		}

		// A sibling submodule with no override still resolves the global value.
		c2, err := Resolve(root, "y")
		if err != nil {
			t.Fatal(err)
		}
		if c2.Harness != "opencode" {
			t.Errorf("sibling submodule Harness = %q, want opencode (global falls through)", c2.Harness)
		}
	})
}

// model_ranking: the digest kind resolves to the highest-ranked model unless an
// explicit models.digest override is set; other kinds are unaffected; a higher
// layer's list replaces the lower one whole.
func TestModelRankingDigest(t *testing.T) {
	c := Config{Model: "base", ModelRanking: []string{" ", "best", "good"}}
	if got := c.ModelFor("digest"); got != "best" {
		t.Fatalf("digest = %q, want best", got)
	}
	if got := c.ModelFor("work"); got != "base" {
		t.Fatalf("work = %q, want base", got)
	}
	c.Models = map[string]string{"digest": "pinned"}
	if got := c.ModelFor("digest"); got != "pinned" {
		t.Fatalf("digest override = %q", got)
	}
	if got := (Config{Model: "base"}).ModelFor("digest"); got != "base" {
		t.Fatalf("no ranking: digest = %q, want base", got)
	}
	m := merge(Config{ModelRanking: []string{"a", "b"}}, Config{ModelRanking: []string{"c"}})
	if len(m.ModelRanking) != 1 || m.ModelRanking[0] != "c" {
		t.Fatalf("merge = %v, want [c]", m.ModelRanking)
	}
	if m := merge(Config{ModelRanking: []string{"a"}}, Config{}); len(m.ModelRanking) != 1 {
		t.Fatalf("unset upper layer must keep lower ranking: %v", m.ModelRanking)
	}
}
