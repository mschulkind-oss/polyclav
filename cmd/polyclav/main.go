package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mschulkind-oss/polyclav/internal/audio"
	"github.com/mschulkind-oss/polyclav/internal/bootstrap"
	"github.com/mschulkind-oss/polyclav/internal/clapcache"
	"github.com/mschulkind-oss/polyclav/internal/config"
	"github.com/mschulkind-oss/polyclav/internal/controls"
	"github.com/mschulkind-oss/polyclav/internal/controls/pages"
	"github.com/mschulkind-oss/polyclav/internal/launchkey"
	"github.com/mschulkind-oss/polyclav/internal/launchkey/components"
	"github.com/mschulkind-oss/polyclav/internal/launchkey/driver"
	"github.com/mschulkind-oss/polyclav/internal/midi"
	"github.com/mschulkind-oss/polyclav/internal/midiprobe"
	"github.com/mschulkind-oss/polyclav/internal/osc"
	"github.com/mschulkind-oss/polyclav/internal/patches"
	"github.com/mschulkind-oss/polyclav/internal/player"
	"github.com/mschulkind-oss/polyclav/internal/state"
	"github.com/mschulkind-oss/polyclav/internal/supervisor"
	"github.com/mschulkind-oss/polyclav/internal/velocity"
	"github.com/mschulkind-oss/polyclav/internal/web"
)

// defaultSoundfontDest is the soundfont root used by bootstrap and by the
// example config's soundfont paths: `<data dir>/soundfonts`, i.e.
// ~/.local/share/polyclav/soundfonts on Linux and macOS and
// %LOCALAPPDATA%\polyclav\soundfonts on Windows (see config.DataDir).
func defaultSoundfontDest() string { return filepath.Join(config.DataDir(), "soundfonts") }

// defaultSfizzLibDest is where bootstrap installs polyclav's own prebuilt
// libsfizz (see internal/bootstrap/sfizz.go — built for macOS and Linux
// only) — a sibling of defaultSoundfontDest, and the fixed path
// audio-core/src/sfizz_sys.rs's bootstrap-installed-lib search checks
// first.
func defaultSfizzLibDest() string { return filepath.Join(config.DataDir(), "lib") }

// defaultClipsDir is where the audition player picks up user .mid/.midi clips
// (docs/AUDITION.md).
func defaultClipsDir() string { return filepath.Join(config.DataDir(), "clips") }

// idleWatchdogThreshold arms the Launchkey/MIDI idle watchdogs (see
// launchkey.ReconcilerConfig.IdleThreshold, midi.MultiplexerConfig.IdleThreshold).
// Deliberately generous: going quiet on the Launchkey's DAW port (knobs/
// pads/transport) for well over this long is completely normal if you're
// just playing notes, so this only produces one Warn-level incident log
// per silent stretch — a timestamped record for later correlation, not a
// live alert. See the 2026-07-11 Launchkey-wedge investigation.
const idleWatchdogThreshold = 15 * time.Minute

func main() {
	// Subcommand dispatch — `polyclav bootstrap [...]` runs the
	// soundfont downloader and exits. Everything else falls through
	// to the daemon path (preserving --config / --version semantics).
	if len(os.Args) > 1 && os.Args[1] == "bootstrap" {
		os.Exit(runBootstrap(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "doctor" {
		os.Exit(runDoctor(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "render" {
		os.Exit(runRender(os.Args[2:]))
	}
	if len(os.Args) > 1 && os.Args[1] == "midi" {
		os.Exit(runMIDI(os.Args[2:]))
	}
	if len(os.Args) > 1 && (os.Args[1] == "version" || os.Args[1] == "--version") {
		printVersion()
		return
	}

	configPath := flag.String("config", "", "path to config.toml (default: $XDG_CONFIG_HOME/polyclav/config.toml)")
	showVersion := flag.Bool("version", false, "print version and exit")
	playClip := flag.String("play", "", "audition clip id to play at startup (see docs/AUDITION.md; empty = none)")
	playLoop := flag.Bool("loop", false, "loop the --play clip until shutdown")
	playTempo := flag.Float64("tempo", 1.0, "tempo multiplier for --play (0.25..2.0; 0 = 1.0)")
	webFlag := flag.String("web", "", "enable the web UI, overriding [web] in config.toml: a listen address (e.g. 127.0.0.1:8666 or :8666), or \"on\" for the configured/default address")
	midiAllowFlag := flag.String("midi-allow", "", "comma-separated MIDI device name substrings allowed to send notes, overriding [midi].allow_devices in config.toml for this run (see `polyclav midi list` for names)")
	logLevelFlag := flag.String("log-level", "info", "log verbosity: debug, info, warn, or error. debug adds MIDI hotplug port-list-changed lines — cheap enough to leave on")
	flag.Parse()

	if *showVersion {
		printVersion()
		return
	}

	logLevel, err := parseLogLevel(*logLevelFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	handler := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: logLevel})
	logger := slog.New(handler)

	lock, err := acquireDefaultDaemonLock()
	if err != nil {
		logger.Error("refusing to start a second polyclav", "err", err)
		fmt.Fprintln(os.Stderr, "polyclav:", err)
		os.Exit(1)
	}
	defer lock.Close()

	path := *configPath
	if path == "" {
		cfgDir, err := os.UserConfigDir()
		if err != nil {
			logger.Error("resolve user config dir", "err", err)
			os.Exit(1)
		}
		path = defaultConfigPath(cfgDir)
	}

	// First-run config write: if no config.toml exists at the
	// resolved path, drop the embedded example there so the user has
	// a sane starting point (rather than the previous Defaults()
	// fallback which had zero patches and silently produced an unlit
	// surface — see the "functioning config or refuse" story).
	firstRun, err := ensureConfigExists(path, logger)
	if err != nil {
		logger.Error("seed default config", "path", path, "err", err)
		os.Exit(1)
	}

	cfg, err := config.Load(path)
	if err != nil {
		logger.Error("load config", "path", path, "err", err)
		os.Exit(1)
	}
	if err := config.Validate(cfg); err != nil {
		var mde *config.MissingDepsError
		if errors.As(err, &mde) {
			// firstRun alone stops being true forever after the very
			// first invocation ever touches this path — but a user who
			// ran polyclav once, didn't bootstrap, and is running it
			// again is in exactly the same situation: an unmodified
			// example config with no soundfonts downloaded yet.
			// isStockExampleConfig catches that case too.
			offerBootstrap := firstRun || isStockExampleConfig(path)
			if offerBootstrap && promptRunBootstrapNow(os.Stdin, os.Stdout, mde) {
				bctx, bstop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
				newCfg, berr := runFirstRunBootstrap(bctx, path, os.Stdin, os.Stdout, os.Stderr)
				bstop()
				if berr != nil {
					fmt.Fprintf(os.Stderr, "polyclav cannot start: %v\n", berr)
					os.Exit(1)
				}
				cfg = newCfg
			} else {
				printStartupError(os.Stderr, path, mde, offerBootstrap)
				os.Exit(1)
			}
		} else {
			logger.Error("validate config", "path", path, "err", err)
			os.Exit(1)
		}
	}
	// Empty xr18_host means OSC mixer control is disabled (the default);
	// surface that explicitly so the startup log is unambiguous.
	xr18Host := cfg.OSC.XR18.Host
	if xr18Host == "" {
		xr18Host = "(disabled)"
	}
	applyWebFlag(cfg, *webFlag)
	applyMIDIAllowFlag(cfg, *midiAllowFlag)
	// Same treatment for the web UI (off by default) and the global
	// velocity curve. The curve resolved here is the [midi.velocity]
	// default only — per-patch overrides are re-resolved on every patch
	// change below; Load already validated the settings, so an error is
	// unexpected.
	webListen := "(disabled)"
	if cfg.Web.Enabled {
		webListen = cfg.Web.Listen
	}
	velLabel := "linear"
	if curve, verr := resolveVelocity(cfg.MIDI.Velocity, nil); verr != nil {
		logger.Warn("resolve global velocity curve", "err", verr)
	} else {
		velLabel = curve.Describe()
	}
	logger.Info("config loaded", "path", path,
		"xr18_host", xr18Host, "xr18_port", cfg.OSC.XR18.Port,
		"soundfont", cfg.Soundfont.Path,
		"web", webListen, "velocity", velLabel)

	// MIDI input is opt-in (see config.MIDIConfig.AllowDevices). An empty
	// allowlist is a fully valid config — it just makes no sound — so
	// this is a banner, not a startup error. Enumeration is best-effort:
	// a machine with no working MIDI subsystem still gets the banner,
	// just without the copy-paste port names.
	if len(cfg.MIDI.AllowDevices) == 0 {
		names, perr := midi.PortNames()
		if perr != nil {
			logger.Warn("enumerate midi input ports", "err", perr)
			names = nil
		}
		// Classified with an empty allowlist — exactly the state being
		// reported — so the banner's per-port hints match what `polyclav
		// midi list` would print for the same machine.
		printNoMIDIDevicesBanner(os.Stdout, path, midi.ClassifyPorts(names, nil))
	} else {
		logger.Info("midi input devices selected", "allow_devices", strings.Join(cfg.MIDI.AllowDevices, ", "))
	}

	// Graceful sfizz degradation: if libsfizz isn't available, .sfz patches
	// can't play. Warn by name so it's obvious why those pads are silent —
	// SF2/SF3, native, and plugin patches are unaffected. See `polyclav doctor`.
	if sfz := sfzPatchNames(cfg); len(sfz) > 0 && !audio.SfizzAvailable() {
		logger.Warn("libsfizz not found — SFZ patches will be silent (install sfizz to enable)",
			"sfz_patches", strings.Join(sfz, ", "))
	}

	statePath := filepath.Join(filepath.Dir(path), "state.toml")
	initialState, err := state.Load(statePath)
	if err != nil {
		logger.Error("load state", "path", statePath, "err", err)
		os.Exit(1)
	}
	logger.Info("state loaded", "path", statePath, "current_patch", initialState.CurrentPatch, "patches", len(initialState.Patches))
	stateStore := state.NewStore(statePath, 2*time.Second, logger, initialState)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	stateDone := make(chan struct{})
	go func() {
		_ = stateStore.Run(ctx)
		close(stateDone)
	}()

	audio.SetSoundfont(cfg.Soundfont.Path)
	audio.SetLatencyFrames(cfg.Audio.LatencyFrames) // 0 = engine default; must precede Start
	if err := audio.Start(); err != nil {
		logger.Error("audio start", "err", err)
	}

	registry := patches.New(patches.FromConfig(cfg.Patches))
	hub := controls.NewHub()
	ctl := controls.New(logger, audioBackend{}, registry, stateStore, hub)

	// Defaults when [mastering] is absent. comp_amount is deliberately
	// modest: the compressor is a loudness control now (threshold, ratio and
	// makeup all rise with it), so 0.5 would boot noticeably hotter than the
	// old gentle-4:1 default.
	var compAmount float32 = 0.25
	var limiterCeilingDB float32 = -0.3
	ch := controls.DefaultMasteringCharacter()
	if cfg.Mastering != nil {
		compAmount = cfg.Mastering.CompAmount
		limiterCeilingDB = cfg.Mastering.LimiterCeilingDB
		if cfg.Mastering.Ratio != nil {
			ch.Ratio = *cfg.Mastering.Ratio
		}
		if cfg.Mastering.RangeDB != nil {
			ch.RangeDB = *cfg.Mastering.RangeDB
		}
		if cfg.Mastering.HeadroomDB != nil {
			ch.HeadroomDB = *cfg.Mastering.HeadroomDB
		}
		if cfg.Mastering.AttackMs != nil {
			ch.AttackMs = *cfg.Mastering.AttackMs
		}
		if cfg.Mastering.ReleaseMs != nil {
			ch.ReleaseMs = *cfg.Mastering.ReleaseMs
		}
	}
	ctl.InitMastering(compAmount, limiterCeilingDB)
	ctl.InitMasteringCharacter(ch)

	// pushSynth is the synth fork of the MIDI funnel — keyboard and
	// audition-player events both land here. The velocity curve applies to
	// NoteOn only and ONLY on this fork; the OSC mapper must keep seeing
	// raw velocities (docs/VELOCITY_CURVES.md).
	//
	// Every NoteOn also feeds the web UI's velocity monitor
	// (docs/VELOCITY_CURVES.md "Live tweaking"): a "note" hub change
	// carrying the raw and remapped velocity, throttled by noteGate to
	// ~30 events/s. Extras are dropped, never queued — the monitor is a
	// visualization, and it must never back-pressure the MIDI path.
	var memLocker *audio.MemLocker
	if cfg.Audio.LockMemory {
		memLocker = audio.NewMemLocker(time.Duration(cfg.Audio.MemoryLockIdleMinutes)*time.Minute, logger)
	}

	noteGate := newRateGate(33 * time.Millisecond)
	pushSynth := func(ev midi.Event) {
		memLocker.Touch()
		switch ev.Kind {
		case midi.NoteOn:
			// Raw velocity is captured BEFORE the curve so the monitor
			// plots true (in, out) pairs.
			raw := ev.Vel
			applied := ctl.ApplyVelocity(raw)
			audio.PushMIDI(audio.MIDIEvent{Kind: audio.MIDINoteOn, Channel: ev.Channel, Note: ev.Note, Vel: applied})
			if noteGate() {
				hub.Publish(controls.Change{Type: "note", Data: map[string]any{
					"in":   int(raw),
					"out":  int(applied),
					"note": int(ev.Note),
				}})
			}
		case midi.NoteOff:
			audio.PushMIDI(audio.MIDIEvent{Kind: audio.MIDINoteOff, Channel: ev.Channel, Note: ev.Note})
		case midi.ControlChange:
			audio.PushMIDI(audio.MIDIEvent{Kind: audio.MIDIControlChange, Channel: ev.Channel, CC: ev.CC, Value: ev.Value})
		case midi.PitchBend:
			audio.PushMIDI(audio.MIDIEvent{Kind: audio.MIDIPitchBend, Channel: ev.Channel, Bend: ev.Bend})
		}
	}

	// Audition player (docs/AUDITION.md): clip events go down the synth
	// fork only — never mapper.Dispatch, so clip notes can't fire mixer
	// bindings. Transport changes bridge onto the hub for the web UI.
	plr := player.New(logger, pushSynth)
	// User clips (docs/AUDITION.md P3): any .mid/.midi under the clips dir
	// joins the audition registry after the built-in patterns. Loaded here,
	// before the Player is shared with the web server or --play, per
	// LoadUserClips's not-during-playback contract. A missing dir is fine.
	clipsDir := defaultClipsDir()
	if n, cerr := plr.LoadUserClips(clipsDir); cerr != nil {
		logger.Warn("load user clips", "dir", clipsDir, "err", cerr)
	} else if n > 0 {
		logger.Info("user clips loaded", "dir", clipsDir, "count", n)
	}
	plr.OnChange(func(st player.State) {
		hub.Publish(controls.Change{Type: "player", Data: map[string]any{
			"playing": st.Playing,
			"clip":    st.ClipID,
			"loop":    st.Loop,
			"tempo":   st.Tempo,
		}})
	})

	if len(registry.All()) > 0 {
		if err := ctl.SelectPatchIndex(0); err != nil {
			logger.Warn("patch select initial", "err", err)
		}
		// If state.toml recorded a previously active patch and it still exists,
		// switch to it. Falls through silently on no-match — the user's
		// config.toml ordering wins for unknown names.
		if initialState.CurrentPatch != "" {
			found := false
			for _, p := range registry.All() {
				if p.Name == initialState.CurrentPatch {
					found = true
					break
				}
			}
			if found {
				if err := ctl.SelectPatch(initialState.CurrentPatch); err != nil {
					logger.Warn("patch select from state", "name", initialState.CurrentPatch, "err", err)
				}
			}
		}
		// SelectPatch/SelectPatchIndex restore the patch's saved knob
		// values and record it as current in the state store; only the
		// log line remains main's job.
		if cur := registry.Current(); cur != nil {
			logger.Info("initial patch selected", "name", cur.Name, "soundfont", cur.Soundfont, "gain_db", cur.GainDB)
		}
	}

	memLocker.Start(ctx)
	defer memLocker.Close()

	// The global [midi.velocity] spec lives in a mutable holder rather
	// than being read off the boot-time cfg: the web UI's velocity save
	// (PUT /api/velocity {save:true}) rewrites the config FILE, and the
	// patch follower below re-resolves the curve on every patch change —
	// resolving from boot-time config would silently revert the saved
	// curve for the rest of the session. web.Deps.SetGlobalVelocity
	// updates the holder after each successful file write, keeping file
	// and daemon in agreement. Session-only applies (save=false) leave
	// the holder alone on purpose — they are deliberately session-scoped
	// and a patch change reverts them to config.
	gvel := newGlobalVelocity(cfg.MIDI.Velocity)

	// installVelocity resolves the curve for the given patch (per-patch
	// override or global default) and installs it at the funnel point.
	installVelocity := makeInstallVelocity(logger, ctl, gvel)
	installVelocity(registry.Current())
	logger.Info("velocity curve installed", "curve", ctl.VelocityLabel())

	// --play: start auditioning right after the initial patch is loaded.
	// An unknown clip id refuses to boot (exit 1 with the library listed)
	// — a typo should not produce a silent daemon.
	if *playClip != "" {
		if err := plr.Play(*playClip, *playLoop, *playTempo); err != nil {
			fmt.Fprintf(os.Stderr, "polyclav: %v\n", err)
			fmt.Fprintln(os.Stderr, "Available clips:")
			for _, c := range plr.Clips() {
				fmt.Fprintf(os.Stderr, "  %-14s %s\n", c.ID, c.Name)
			}
			os.Exit(1)
		}
	}

	var sup *supervisor.Supervisor
	var mapper *osc.Mapper
	var pg *pages.Pages
	clapParams := clapcache.New()
	var faderRouter *organFaderRouter
	pedalRouter := &organPedalRouter{registry: registry, cache: clapParams, setter: realClapParamSetter{}, expression: cfg.MIDI.OrganExpression}

	drawbarLEDs := newOrganDrawbarLEDs()
	activeOrgan := func() bool {
		cur, active, st := registry.Current(), registry.Active(), registry.Status()
		return cur != nil && active != nil && cur.Name == active.Name && st.State == patches.LoadStateActive && patchType(cur.Type) == "clap" && cur.LaunchkeyOrgan.Enabled && cur.LaunchkeyOrgan.Ownership == "organ"
	}
	drawbarSync := newOrganDrawbarSync(drawbarLEDs, launchkeyFaderButtonSetter{get: func() *launchkey.Reconciler {
		if sup == nil {
			return nil
		}
		return sup.Launchkey()
	}}, activeOrgan, pedalRouter.LeslieOn)
	// patchBank is read off the DAW goroutine by the limiter pad flash, so it
	// is atomic rather than a plain int.
	patchBank := atomic.Int32{}
	// paintPatchRow repaints row 0 from the visible bank without touching the
	// display — the flash owns one pad at a time and restores the row through
	// this. pushPadColors adds the page-indicator row and the screen repaint.
	paintPatchRow := func() {
		lk := sup.Launchkey()
		all := registry.All()
		start := int(patchBank.Load()) * 8
		for col := 0; col < 8; col++ {
			color := components.Color(0)
			if idx := start + col; idx >= 0 && idx < len(all) {
				color = all[idx].PadColor
			}
			if err := lk.SetPadColor(0, col, color); err != nil {
				logger.Warn("launchkey set pad color", "col", col, "err", err)
			}
		}
	}
	// screenArbiter owns the two-line display: the patch name is the base
	// layer and takes precedence over value popups (drawbar/knob/bank),
	// which restore to it after 800 ms. See screen_arbiter.go for why the
	// precedence has to be explicit (a popup surviving a patch switch
	// left the screen stuck on a bare drawbar value).
	initialDisplay := ""
	if cur := registry.Current(); cur != nil {
		initialDisplay = cur.Display
	}
	screen := newScreenArbiter(func(line1, line2 string) error {
		if sup == nil || sup.Launchkey() == nil {
			return nil
		}
		return sup.Launchkey().SetDisplayText(line1, line2)
	}, 800*time.Millisecond, initialDisplay, "")

	pushPadColors := func() {
		paintPatchRow()
		// The device forgets pad LEDs across power cycles: repaint the
		// page-indicator row (row 1) alongside the patch row (row 0).
		pg.RefreshPads()
		if cur := registry.Current(); cur != nil {
			if err := screen.ShowPatch(cur.Display, ""); err != nil {
				logger.Warn("launchkey set display text", "err", err)
			}
		}
	}

	publishRawMIDI := func(ev midi.RawEvent) {
		hub.Publish(controls.Change{Type: "midi-raw", Data: ev.Data()})
	}

	onMIDIEvent := func(ev midi.Event) {
		if pedalRouter.Handle(ev) {
			if status, show := lesliePedalStatus(ev, pedalRouter); show {
				if sup != nil && sup.Launchkey() != nil && sup.Launchkey().State() == "active" {
					if err := screen.ShowPopup("LESLIE", status); err != nil {
						logger.Warn("launchkey leslie display", "err", err)
					}
				}
			}
			if err := drawbarSync.Sync(); err != nil {
				logger.Warn("launchkey drawbar LED sync", "err", err)
			}
			return
		}
		pushSynth(ev)
		if mapper != nil {
			// The mapper always sees the RAW event — OSC bindings key on
			// unremapped velocity (docs/VELOCITY_CURVES.md).
			mapper.Dispatch(ev)
		}
	}

	onDAWEvent := func(ev driver.Event) {
		switch e := ev.(type) {
		case driver.KnobEvent:
			// The pages state machine owns all knob→param routing
			// (docs/ROADMAP.md §2.1; page 1 keeps the pre-pages knob 1-4
			// behavior: volume/reverb/comp/cutoff). It mutates through the
			// controls layer only and writes the label+value popup through
			// the screen adapter below, which arms the 800 ms restore.
			pg.HandleKnob(e.Index, e.Delta)
		case driver.EncoderBankEvent:
			// The two buttons beside the encoders page the generic
			// parameter browser: curated host pages first, then the active
			// instrument's own parameters (CLAP today). Press/release only;
			// the release edge is ignored so one press pages once.
			if !e.Pressed {
				return
			}
			if e.Up {
				pg.PrevParamPage()
			} else {
				pg.NextParamPage()
			}
		case driver.FaderEvent:
			if faderRouter != nil {
				faderRouter.HandleFader(e)
			}
		case driver.FaderButtonEvent:
			if dispatchFaderButton(e, activeOrgan(), drawbarLEDs, drawbarSync, pedalRouter, organScreenFunc(func(line1, line2 string) {
				if sup != nil && sup.Launchkey() != nil && sup.Launchkey().State() == "active" {
					if err := screen.ShowPopup(line1, line2); err != nil {
						logger.Warn("launchkey fader button display", "err", err)
					}
				}
			})) {
				return
			}
		case driver.TransportEvent:
			// ROADMAP §2.5 transport table — status as shipped:
			//
			//   Play      → audition-player toggle of the last-used clip.
			//               (§2.5 proposed LFO tap-tempo; there is no
			//               tempo-synced LFO, and the player toggle is the
			//               transport-shaped capability we do have.)
			//   Stop      → unmapped. §2.5 wants panic / all-notes-off;
			//               controls exposes no panic surface yet — deferred
			//               with it.
			//   Record    → OBSOLETE, unmapped. §2.5/§3.4's "arm save"
			//               button predates the controls layer: every synth
			//               edit already persists (debounced) to state.toml,
			//               so there is nothing to arm.
			//   Loop      → unmapped (reserved in §2.5 as well).
			//   Rewind/FF → unmapped (reserved for XR18 control per §2.5).
			//   Track ←/→ → unmapped for now. §2.2 proposed page switching
			//               here; pages moved to Scene ↑/↓, keeping Track
			//               free for a future octave shift or patch bank.
			//   Scene ↑   → previous knob page (§2.2 adapted).
			//   Scene ↓   → next knob page.
			//   Shift     → unmapped (fine-adjust modifier stays an open
			//               §2.2 question).
			if !e.Pressed {
				return
			}
			if next, ok := patchBankAfterTransport(int(patchBank.Load()), len(registry.All()), e.Button); ok {
				patchBank.Store(int32(next))
				pushPadColors()
				start, end := patchBankRangeLabel(int(patchBank.Load()), len(registry.All()))
				if err := screen.ShowPopup("PATCH BANK", fmt.Sprintf("%d-%d", start, end)); err != nil {
					logger.Warn("launchkey patch bank display", "err", err)
				}
				return
			}
			dispatchTransport(pg, e.Button)
		case driver.PadEvent:
			logger.Info("pad event", "row", e.Row, "col", e.Col, "pressed", e.Pressed, "vel", e.Velocity)
			if e.Row != 0 || !e.Pressed {
				return
			}
			patchIndex, ok := patchIndexForBankPad(int(patchBank.Load()), e.Col, len(registry.All()))
			if !ok {
				return
			}
			// SelectPatchIndex restores the patch's saved knob values,
			// records it as current, and publishes the change.
			if err := ctl.SelectPatchIndex(patchIndex); err != nil {
				logger.Warn("patch select", "col", e.Col, "index", patchIndex, "err", err)
				return
			}
			// The hub patch follower (below) owns the Launchkey screen
			// repaint for EVERY patch-select surface — pads included — so
			// the display is updated exactly once per change.
			if cur := registry.Current(); cur != nil {
				logger.Info("patch selected", "col", e.Col, "index", patchIndex, "name", cur.Name, "soundfont", cur.Soundfont, "gain_db", cur.GainDB)
			}
		}
	}

	// Heartbeat pointer semantics (config.XR18Config.Heartbeat): nil (key
	// absent) → the X-Air "/xinfo" default; explicit "" → presence polling
	// disabled, sends become fire-and-forget UDP.
	heartbeat := "/xinfo"
	if cfg.OSC.XR18.Heartbeat != nil {
		heartbeat = *cfg.OSC.XR18.Heartbeat
	}

	// publishDeviceState mirrors a hardware reconciler transition onto the
	// hub so the dashboard's device chips update live instead of freezing
	// at their page-load snapshot. The payload shape ({device, state}) is
	// what static/index.html's "device" SSE listener consumes; the state
	// strings are each reconciler's own State() vocabulary, matching the
	// snapshot's devices object.
	publishDeviceState := func(device, state string) {
		hub.Publish(controls.Change{Type: "device", Data: map[string]any{
			"device": device,
			"state":  state,
		}})
	}

	supCfg := supervisor.Config{
		Launchkey: launchkey.ReconcilerConfig{
			PollInterval:     1 * time.Second,
			IdleThreshold:    idleWatchdogThreshold,
			RestoreDAWLayout: cfg.Launchkey.RestoreDAWLayout,
			OnDAWEvent:       onDAWEvent,
			RawSink:          publishRawMIDI,
			// The callbacks run inside the supervisor's reconciler
			// goroutines, which start strictly after `sup` is assigned —
			// reading it here is race-free.
			OnReconnect: func() {
				pushPadColors()
				drawbarSync.Reset()
				if err := drawbarSync.Sync(); err != nil {
					logger.Warn("launchkey drawbar LED sync", "err", err)
				}
				publishDeviceState("launchkey", sup.Launchkey().State())
			},
			OnDisconnect: func() {
				drawbarSync.Reset()
				logger.Info("launchkey gone")
				publishDeviceState("launchkey", sup.Launchkey().State())
			},
		},
		XR18: osc.ReconcilerConfig{
			Host:          cfg.OSC.XR18.Host,
			Port:          cfg.OSC.XR18.Port,
			Heartbeat:     heartbeat,
			PollInterval:  5 * time.Second,
			Timeout:       3 * time.Second,
			MissThreshold: 3,
			OnStateChange: func(state string) { publishDeviceState("xr18", state) },
		},
		// Reads note input from every SELECTED keyboard
		// (cfg.MIDI.AllowDevices — empty means none, and startup already
		// said so loudly). Launchkey extras (knobs/pads/screen/transport)
		// are unaffected, handled independently above via the
		// Launchkey-only ReconcilerConfig, which auto-detects on its own
		// fixed string.
		MIDI: midi.MultiplexerConfig{
			Allow:         cfg.MIDI.AllowDevices,
			PollInterval:  1 * time.Second,
			IdleThreshold: idleWatchdogThreshold,
			Sink:          onMIDIEvent,
			RawSink:       publishRawMIDI,
		},
	}
	sup = supervisor.New(logger, supCfg)
	mapper = osc.NewMapper(sup.XR18(), logger, cfg.OSC.XR18.Bindings)
	faderRouter = &organFaderRouter{registry: registry, cache: clapParams, setter: realClapParamSetter{}, mapper: mapper, screen: organScreenFunc(func(line1, line2 string) {
		if err := screen.ShowPopup(line1, line2); err != nil {
			logger.Warn("launchkey organ display", "err", err)
		}
	})}

	// Knob-page state machine (docs/ROADMAP.md §2): page state and all
	// knob→param routing live in internal/controls/pages; main only adapts
	// the launchkey reconciler into its screen/pad seams. pg is assigned
	// before sup.Run starts the reconciler goroutines, so onDAWEvent and
	// pushPadColors reading it is race-free (the same ordering argument as
	// sup itself, per the supCfg comment above).
	pg = pages.New(ctl,
		screenAdapter{write: func(line1, line2 string) error {
			err := screen.ShowPopup(line1, line2)
			if err != nil {
				logger.Warn("launchkey pages display", "err", err)
			}
			return err
		}},
		padAdapter{set: func(row, col int, color components.Color) error {
			err := sup.Launchkey().SetPadColor(row, col, color)
			if err != nil {
				logger.Warn("launchkey page indicator pad", "row", row, "col", col, "err", err)
			}
			return err
		}},
	)
	pg.AttachPlayer(playerToggle{plr: plr})
	// The generic parameter browser's instrument-owned pages come from the
	// active CLAP instance; for every other backend the source yields an
	// empty list and the browser is just the curated host pages.
	pg.AttachParams(clapParamSource{cache: clapParams, setter: realClapParamSetter{}})
	// Seed the page machine with the already-selected boot patch; the
	// followPages hub follower below keeps it in sync from here on.
	if cur := registry.Current(); cur != nil {
		pg.OnPatchChange(cur.Type)
	}

	// Follow patch changes from ANY surface (pads, web selects, future
	// OSC): re-resolve the velocity curve and repaint the Launchkey
	// display. Level-triggered on purpose — the subscription buffer is
	// drop-oldest, so a burst that drops a "patch" event must not leave a
	// stale curve installed or a stale name on the screen; every received
	// event re-checks registry.Current() against the last patch each
	// follower applied. Between the initial installVelocity above and this
	// point no surface can select a patch (pads and the web UI both need
	// the supervisor), so seeding the followers with the current name
	// misses nothing. SetVelocityRemap publishes type "velocity", which
	// the level check ignores as a no-change — no feedback loop.
	currentPatchName := func() string {
		if cur := registry.Current(); cur != nil {
			return cur.Name
		}
		return ""
	}
	followVelocity := newPatchFollower(currentPatchName(), registry.Current, installVelocity)
	followDisplay := newPatchLoadFollower(currentPatchName(), registry.Status(), registry.Current, registry.Status, func(cur *patches.Patch, st patches.LoadStatus) bool {
		if cur == nil {
			return true
		}
		// The patch display is the screen's base layer: it takes
		// precedence over any drawbar/knob popup in flight (see
		// screen_arbiter.go).
		if err := screen.ShowPatch(cur.Display, patchLoadDisplayLine(st)); err != nil {
			logger.Warn("launchkey set display text", "err", err)
			return false
		}
		return true
	})
	// Page availability follows the patch type: leaving the native engine
	// snaps the knob pages back to MAIN and refreshes the indicator pads.
	followPages := newPatchFollower(currentPatchName(), registry.Current, func(cur *patches.Patch) bool {
		typ := ""
		if cur != nil {
			typ = cur.Type
		}
		pg.OnPatchChange(typ)
		return true
	})
	patchCh, patchCancel := hub.Subscribe(64)
	defer patchCancel()
	go func() {
		for range patchCh {
			followVelocity()
			followDisplay()
			followPages()
			if err := drawbarSync.Sync(); err != nil {
				logger.Warn("launchkey drawbar LED sync", "err", err)
			}
		}
	}()

	// Clip/limit indicator: audio-core reports the limiter's worst-case gain
	// for each callback; when it is actually compressing, show the reduction
	// on the screen's second line and flash the loaded patch's pad red — the
	// guitar-POD "you're in the red" — so a squashed peak isn't mistaken for
	// distortion elsewhere in the chain. The screen marker yields to knob
	// popups and re-asserts once the screen is idle.
	limiterState := &limiterMeter{}
	var (
		limiterLabel string
		limiterWrite time.Time
	)
	// activePatchColumn is the row-0 pad of the loaded patch in the visible
	// patch bank, or -1 when it isn't on this bank (or no patch is loaded).
	activePatchColumn := func() int {
		cur := registry.Current()
		if cur == nil {
			return -1
		}
		all := registry.All()
		for i := range all {
			if all[i].Name == cur.Name {
				return patchPadColumnFor(int(patchBank.Load()), i)
			}
		}
		return -1
	}
	// updateLimiterPad flashes the loaded patch's pad red while the limiter is
	// engaged. Pad colors are per-patch, not a selection indicator, so one pad
	// going red is unambiguous. The pure limiterPadFlash state decides when to
	// repaint the row and when to write red; main maps that onto the device.
	limiterPad := &limiterPadFlash{}
	updateLimiterPad := func(engaged bool, now time.Time) {
		col := -1
		if engaged {
			col = activePatchColumn()
		}
		restoreRow, setRed := limiterPad.step(engaged, col, now)
		if restoreRow {
			paintPatchRow()
		}
		if setRed >= 0 {
			if err := sup.Launchkey().SetPadColor(0, setRed, components.ColorVibrantRed); err != nil {
				logger.Warn("launchkey limiter pad", "err", err)
			}
		}
	}
	pollLimiter := func(now time.Time) {
		if sup == nil || sup.Launchkey() == nil || sup.Launchkey().State() != "active" {
			return
		}
		peak := limiterState.observe(float32(audio.GetMetrics().LimiterMinGainMilli)/1000, now)
		updateLimiterPad(peak >= limiterEngageDB, now)
		label := limiterScreenLabel(peak)
		if label == "" {
			if limiterLabel == "" {
				return
			}
			limiterLabel = ""
			if cur := registry.Current(); cur != nil && screen.Idle() {
				if err := screen.ShowPatch(cur.Display, ""); err != nil {
					logger.Warn("launchkey limiter display", "err", err)
				}
			}
			return
		}
		if !screen.Idle() {
			return // a knob popup or flash owns the screen; re-assert when idle
		}
		if label == limiterLabel && now.Sub(limiterWrite) < limiterIndicatorRefresh {
			return
		}
		cur := registry.Current()
		if cur == nil {
			return
		}
		limiterLabel = label
		limiterWrite = now
		if err := screen.WriteDirect(cur.Display, label); err != nil {
			logger.Warn("launchkey limiter display", "err", err)
		}
	}

	// The web level meter is a ~25 Hz visualization, not a control: a 20 ms
	// ticker drives the poll loop, and a non-blocking 33 ms gate admits one
	// frame every ~40 ms (the gate stretches the 20 ms tick to a ~40 ms
	// effective period). Dropping extras keeps it from ever back-pressuring
	// the loop (the velocity monitor's noteGate is the precedent).
	levelsGate := newRateGate(33 * time.Millisecond)

	go func() {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				for {
					ev, ok := audio.PollBackendEvent()
					if !ok {
						break
					}
					switch ev.Kind {
					case audio.BackendEventActive:
						if registry.MarkActive(ev.Generation) {
							if cur := registry.Current(); cur != nil {
								stateStore.SetCurrentPatch(cur.Name)
								if patchType(cur.Type) == "clap" {
									if ps, err := audio.ActiveClapParams(); err != nil {
										logger.Warn("read active clap params", "err", err)
										clapParams.Clear()
									} else {
										clapParams.Replace(ps)
									}
								} else {
									clapParams.Clear()
								}
							}
							hub.Publish(controls.Change{Type: "patch"})
							hub.Publish(controls.Change{Type: "plugin-status", Data: map[string]any{"generation": ev.Generation, "state": "active"}})
						}
					case audio.BackendEventFailed:
						// The old backend stays live, so the failed patch's
						// staged params must never land on it.
						audio.ClearStagedPatchParams()
						if registry.MarkFailed(ev.Generation, "audio-core loader failed") {
							clapParams.Clear()
							if cur := registry.Current(); cur != nil {
								stateStore.SetCurrentPatch(cur.Name)
							}
							logger.Warn("patch load failed", "generation", ev.Generation)
							hub.Publish(controls.Change{Type: "patch"})
							hub.Publish(controls.Change{Type: "plugin-status", Data: map[string]any{"generation": ev.Generation, "state": "failed", "last_error": "audio-core loader failed"}})
						}
					case audio.BackendEventStale:
						logger.Debug("stale patch load discarded", "generation", ev.Generation)
						hub.Publish(controls.Change{Type: "plugin-status", Data: map[string]any{"generation": ev.Generation, "state": "stale"}})
					}
				}
				for {
					ev, ok := audio.PollClapFeedback()
					if !ok {
						break
					}
					clapParams.Update(ev.ClapID, ev.Value)
					if err := drawbarSync.Sync(); err != nil {
						logger.Warn("launchkey drawbar LED sync", "err", err)
					}
					hub.Publish(controls.Change{Type: "plugin-param", Data: map[string]any{"clap_id": ev.ClapID, "value": ev.Value, "kind": ev.Kind}})
				}
				pollLimiter(time.Now())
				if levelsGate() {
					hub.Publish(levelsChange(audio.GetMetrics()))
				}
			}
		}
	}()

	// Web UI — started only after the supervisor exists, because the SSE
	// snapshot reports device reconciler states through Deps.Devices. A
	// serve failure (port in use, bad listen addr) is logged, not fatal:
	// the hardware surfaces keep working without the browser one.
	if cfg.Web.Enabled {
		probe := midiprobe.NewSession(hub, logger)
		srv := web.New(web.Deps{
			Logger:      logger,
			Controls:    ctl,
			Hub:         hub,
			Registry:    registry,
			Player:      plr,
			Devices:     sup,
			MIDIDevices: sup.MIDI(),
			Probe:       probe,
			ClapParams:  clapParams,
			ConfigTOML:  func() ([]byte, error) { return os.ReadFile(path) },
			ConfigPath:  path,
			// Keeps the daemon's global velocity spec in sync with a
			// velocity curve SAVED to the config file, so the patch
			// follower's re-resolve installs the saved curve instead of
			// the boot-time one (see gvel above).
			SetGlobalVelocity: gvel.Set,
			Version:           buildVersion(),
		})
		logger.Info("web ui starting", "url", "http://"+cfg.Web.Listen+"/")
		go func() {
			if err := srv.Serve(ctx, cfg.Web.Listen); err != nil {
				logger.Error("web server", "err", err)
			}
		}()
	}

	errCh := make(chan error, 1)
	go func() { errCh <- sup.Run(ctx) }()

	select {
	case <-ctx.Done():
		logger.Info("shutdown signal received")
	case err := <-errCh:
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("supervisor exited", "err", err)
		} else {
			logger.Info("supervisor exited")
		}
	}

	select {
	case <-errCh:
	case <-time.After(2 * time.Second):
		logger.Warn("supervisor did not exit within 2s")
	}

	// Stop the player before the audio engine so its NoteOff hygiene
	// (releasing anything still ringing) lands on a live engine, then persist
	// the active CLAP backend while the engine is still available.
	plr.Stop()
	ctl.SaveActiveClapState()
	stop()
	select {
	case <-stateDone:
	case <-time.After(2 * time.Second):
		logger.Warn("state store did not flush within 2s")
	}
	audio.Stop()
	logger.Info("shutdown complete")
	os.Exit(0)
}

// audioBackend adapts the internal/audio package functions to the
// controls.Audio seam (mirrors realAudioBackend in internal/patches).
type audioBackend struct{}

var _ controls.Audio = audioBackend{}

func (audioBackend) StagePatchParams(sp controls.StagedPatchParams) {
	cp := audio.NewChainParams()
	cp.MasterVolume = sp.MasterVolume
	cp.CompAmount = sp.Compressor
	cp.ReverbMix = sp.Reverb
	cp.DrivePedalAmount = sp.DrivePedalAmount
	cp.ChorusRateHz = sp.ChorusRateHz
	cp.ChorusDepth = sp.ChorusDepth
	cp.ChorusMix = sp.ChorusMix
	cp.TremoloRateHz = sp.TremoloRateHz
	cp.TremoloDepth = sp.TremoloDepth
	cp.AnalogDelayTimeMs = sp.AnalogDelayTimeMs
	cp.AnalogDelayFeedback = sp.AnalogDelayFeedback
	cp.AnalogDelayMix = sp.AnalogDelayMix
	audio.StagePatchParams(cp)
}
func (audioBackend) SetMasterVolume(v float32)        { audio.SetMasterVolume(v) }
func (audioBackend) SetReverb(v float32)              { audio.SetReverb(v) }
func (audioBackend) SetCompressor(v float32)          { audio.SetCompressor(v) }
func (audioBackend) SetDrivePedal(v float32)          { audio.SetDrivePedal(v) }
func (audioBackend) SetChorusRateHz(hz float32)       { audio.SetChorusRateHz(hz) }
func (audioBackend) SetChorusDepth(v float32)         { audio.SetChorusDepth(v) }
func (audioBackend) SetChorusMix(v float32)           { audio.SetChorusMix(v) }
func (audioBackend) SetTremoloRateHz(hz float32)      { audio.SetTremoloRateHz(hz) }
func (audioBackend) SetTremoloDepth(v float32)        { audio.SetTremoloDepth(v) }
func (audioBackend) SetAnalogDelayTimeMs(ms float32)  { audio.SetAnalogDelayTimeMs(ms) }
func (audioBackend) SetAnalogDelayFeedback(v float32) { audio.SetAnalogDelayFeedback(v) }
func (audioBackend) SetAnalogDelayMix(v float32)      { audio.SetAnalogDelayMix(v) }
func (audioBackend) SetFxOrder(packed uint32)         { audio.SetFxOrder(packed) }
func (audioBackend) SaveClapState() ([]byte, error)   { return audio.SaveClapState() }
func (audioBackend) SetNativeCutoffHz(hz float32)     { audio.SetNativeCutoffHz(hz) }
func (audioBackend) SetMasteringCompressor(v float32) { audio.SetMasteringCompressor(v) }
func (audioBackend) SetLimiterCeilingDB(db float32)   { audio.SetLimiterCeilingDB(db) }
func (audioBackend) SetMasteringRatio(v float32)      { audio.SetMasteringRatio(v) }
func (audioBackend) SetMasteringRangeDB(v float32)    { audio.SetMasteringRangeDB(v) }
func (audioBackend) SetMasteringHeadroomDB(v float32) { audio.SetMasteringHeadroomDB(v) }
func (audioBackend) SetMasteringAttackMs(v float32)   { audio.SetMasteringAttackMs(v) }
func (audioBackend) SetMasteringReleaseMs(v float32)  { audio.SetMasteringReleaseMs(v) }
func (audioBackend) SetNativeResonance(v float32)     { audio.SetNativeResonance(v) }
func (audioBackend) SetNativeFilterEnv(a, d, s, r, amount float32) {
	audio.SetNativeFilterEnv(a, d, s, r, amount)
}
func (audioBackend) SetNativeOsc(idx int, wave string, octave int, detuneCents, level float32) error {
	return audio.SetNativeOsc(idx, wave, octave, detuneCents, level)
}
func (audioBackend) SetNativeNoise(level float32) { audio.SetNativeNoise(level) }
func (audioBackend) SetNativeGlide(s float32)     { audio.SetNativeGlide(s) }
func (audioBackend) SetNativeAmpEnv(a, d, s, r float32) {
	audio.SetNativeAmpEnv(a, d, s, r)
}
func (audioBackend) SetNativePulseWidth(w float32) { audio.SetNativePulseWidth(w) }
func (audioBackend) SetNativeDrive(d float32)      { audio.SetNativeDrive(d) }
func (audioBackend) SetNativeVelRouting(toCutoff, toAmp float32) {
	audio.SetNativeVelRouting(toCutoff, toAmp)
}
func (audioBackend) SetNativeKbdTrack(amt float32) { audio.SetNativeKbdTrack(amt) }
func (audioBackend) SetNativeLFO(wave string, rateHz, toPitchCents, toCutoffOct, toAmp float32) error {
	return audio.SetNativeLFO(wave, rateHz, toPitchCents, toCutoffOct, toAmp)
}
func (audioBackend) SetNativeBendRange(st float32) { audio.SetNativeBendRange(st) }
func (audioBackend) SetNativeVoiceMode(mode string) error {
	return audio.SetNativeVoiceMode(mode)
}
func (audioBackend) SetNativeOversample(on bool) { audio.SetNativeOversample(on) }

// screenAdapter and padAdapter bridge the launchkey reconciler (plus
// main's restore-timer / logging concerns) into the pages package's
// driver-agnostic ScreenWriter/PadWriter seams.
type screenAdapter struct {
	write func(line1, line2 string) error
}

func (a screenAdapter) SetDisplayText(line1, line2 string) error { return a.write(line1, line2) }

type padAdapter struct {
	set func(row, col int, color components.Color) error
}

func (a padAdapter) SetPadColor(row, col int, color components.Color) error {
	return a.set(row, col, color)
}

// playerToggle adapts the audition player to pages.PlayerControl: the
// transport Play button restarts the last-used clip when stopped and
// stops it when playing (player.State retains ClipID/Loop/Tempo after a
// stop precisely so it can be resumed). ok=false until something has
// played this session — there is no clip to restart yet.
type playerToggle struct{ plr *player.Player }

func (t playerToggle) Toggle() (playing bool, clip string, ok bool) {
	st := t.plr.State()
	if st.Playing {
		t.plr.Stop()
		return false, st.ClipID, true
	}
	if st.ClipID == "" {
		return false, "", false
	}
	if err := t.plr.Play(st.ClipID, st.Loop, st.Tempo); err != nil {
		return false, st.ClipID, false
	}
	return true, st.ClipID, true
}

// dispatchTransport maps a pressed transport button onto the pages state
// machine — split from onDAWEvent so the §2.5 mapping is unit-testable.
// Unlisted buttons are intentionally unbound; see the status table at
// the TransportEvent case in onDAWEvent.
func patchIndexForBankPad(bank, col, total int) (int, bool) {
	if bank < 0 || col < 0 || col >= 8 {
		return 0, false
	}
	idx := bank*8 + col
	if idx < 0 || idx >= total {
		return 0, false
	}
	return idx, true
}

// patchPadColumnFor is patchIndexForBankPad's inverse: the row-0 pad column
// for a patch at `index` in the full list within `bank`, or -1 when that patch
// is not on this bank. The limiter flash uses it to find the loaded patch's
// pad.
func patchPadColumnFor(bank, index int) int {
	col := index - bank*8
	if col < 0 || col >= 8 {
		return -1
	}
	return col
}

func patchBankAfterTransport(bank, total int, b driver.TransportButton) (int, bool) {
	if total <= 8 {
		return bank, false
	}
	maxBank := (total - 1) / 8
	switch b {
	case driver.TransportTrackLeft:
		if bank <= 0 {
			return bank, false
		}
		return bank - 1, true
	case driver.TransportTrackRight:
		if bank >= maxBank {
			return bank, false
		}
		return bank + 1, true
	default:
		return bank, false
	}
}

func patchBankRangeLabel(bank, total int) (int, int) {
	start := bank*8 + 1
	end := start + 7
	if total > 0 && end > total {
		end = total
	}
	return start, end
}

func dispatchTransport(pg *pages.Pages, b driver.TransportButton) {
	switch b {
	case driver.TransportSceneUp:
		pg.PrevPage()
	case driver.TransportSceneDown:
		pg.NextPage()
	case driver.TransportTrackLeft, driver.TransportTrackRight:
		// Track buttons are handled by the patch-bank layer when multiple
		// banks exist. They stay inert here so Scene remains knob-page navigation.
	case driver.TransportPlay:
		pg.TogglePlay()
	}
}

// levelsChange builds the SSE payload for the throttled web level meter
// from the engine's latest metrics: one integer milli-value per key (0 =
// no callback yet, 1000 = unity gain / 0 dBFS).
func levelsChange(m audio.Metrics) controls.Change {
	return controls.Change{Type: "levels", Data: map[string]any{
		"comp_min_gain_milli":    int(m.MasteringMinGainMilli),
		"comp_in_peak_milli":     int(m.MasteringInPeakMilli),
		"comp_out_peak_milli":    int(m.MasteringOutPeakMilli),
		"limiter_min_gain_milli": int(m.LimiterMinGainMilli),
	}}
}

// newRateGate returns a non-blocking rate limiter: each call reports
// whether the caller may proceed, allowing at most one pass per minGap.
// Extra calls are dropped, never queued — the gate exists to throttle the
// velocity monitor's hub traffic without ever delaying a NoteOn. Safe for
// concurrent use (pushSynth runs on both the MIDI callback goroutine and
// the audition player's scheduler); the CAS means a race between two
// callers admits exactly one.
func newRateGate(minGap time.Duration) func() bool {
	var last atomic.Int64
	return func() bool {
		now := time.Now().UnixNano()
		prev := last.Load()
		if now-prev < int64(minGap) {
			return false
		}
		return last.CompareAndSwap(prev, now)
	}
}

// newPatchFollower returns a level-triggered change handler for hub
// subscribers: each call compares the current patch's name against the
// last name for which apply succeeded, and re-invokes apply when they
// differ. Level-triggered (current state, not event payloads) because
// hub subscriptions are drop-oldest under bursts: a dropped "patch"
// event must not strand stale per-patch state — the next event of ANY
// type re-syncs. apply returning false means "not applied": the same
// change is retried on the next call. Not goroutine-safe; call from a
// single subscriber goroutine.
func newPatchFollower(last string, current func() *patches.Patch, apply func(*patches.Patch) bool) func() {
	return func() {
		cur := current()
		name := ""
		if cur != nil {
			name = cur.Name
		}
		if name == last {
			return
		}
		if apply(cur) {
			last = name
		}
	}
}

// newPatchLoadFollower tracks both patch identity and backend readiness.
// The ordinary patch follower only tracks the name; after a backend finishes
// loading, the patch name is unchanged, but the screen must clear "Loading".
// The hub's drop-oldest policy is safe here: any later event re-reads state.
func newPatchLoadFollower(lastName string, lastStatus patches.LoadStatus,
	current func() *patches.Patch, status func() patches.LoadStatus,
	apply func(*patches.Patch, patches.LoadStatus) bool) func() {
	return func() {
		cur := current()
		name := ""
		if cur != nil {
			name = cur.Name
		}
		st := status()
		if name == lastName && st == lastStatus {
			return
		}
		if apply(cur, st) {
			lastName, lastStatus = name, st
		}
	}
}

func patchLoadDisplayLine(st patches.LoadStatus) string {
	switch st.State {
	case patches.LoadStateLoading:
		if st.Index >= 0 {
			return "Loading"
		}
	case patches.LoadStateFailed:
		return "Load failed"
	}
	return ""
}

// applyWebFlag overlays the --web CLI flag onto the loaded config. An
// empty value leaves the config untouched. "on" (or "true") enables the
// server on the config's listen address; anything else is taken as the
// listen address itself. The CLI always wins over [web] in config.toml
// so `polyclav --web :8666` works without editing the config.
func applyWebFlag(cfg *config.Config, val string) {
	if val == "" {
		return
	}
	cfg.Web.Enabled = true
	if val != "on" && val != "true" {
		cfg.Web.Listen = val
	}
	if cfg.Web.Listen == "" {
		cfg.Web.Listen = "127.0.0.1:8666"
	}
}

// applyMIDIAllowFlag overlays the --midi-allow CLI flag onto the loaded
// config, following the same override-not-merge convention as
// applyWebFlag: an empty flag leaves cfg.MIDI.AllowDevices as loaded
// from the config file; a non-empty flag REPLACES it entirely for this
// run (not merged with the file's list) — the CLI always wins, same as
// --web replacing (not toggling) the listen address.
func applyMIDIAllowFlag(cfg *config.Config, val string) {
	if val == "" {
		return
	}
	var names []string
	for _, n := range strings.Split(val, ",") {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	cfg.MIDI.AllowDevices = names
}

// printNoMIDIDevicesBanner explains the single most confusing state
// polyclav can boot into: it starts fine, the audio engine runs, the
// Launchkey's pads even light up — and pressing a key makes no sound,
// because [midi].allow_devices is an ALLOWLIST and nothing is on it.
//
// Deliberately a loud, unmissable block rather than one more structured
// log line: it is the difference between "polyclav is broken" and "I
// haven't picked a keyboard yet", and it has to survive being skimmed in
// a wall of startup logs. Written to the same stream as the logger
// (stdout) so ordering is preserved under overmind/journald.
//
// ports is the currently-enumerated input port list, already classified
// (empty if enumeration failed) — naming the user's actual hardware turns
// the fix from a documentation lookup into a copy-paste.
func printNoMIDIDevicesBanner(w io.Writer, configPath string, ports []midi.PortInfo) {
	const rule = "════════════════════════════════════════════════════════════════════"
	fmt.Fprintln(w)
	fmt.Fprintln(w, rule)
	fmt.Fprintln(w, "  NO MIDI INPUT DEVICES ARE SELECTED — nothing will make sound.")
	fmt.Fprintln(w, rule)
	fmt.Fprintln(w, "  [midi].allow_devices is empty, and it is an ALLOWLIST: a keyboard")
	fmt.Fprintln(w, "  sends notes only once you name it. Nothing is named right now, so")
	fmt.Fprintln(w, "  every connected keyboard is being ignored.")
	fmt.Fprintln(w)
	if len(ports) == 0 {
		fmt.Fprintln(w, "  No MIDI input ports are connected either. Plug a keyboard in, then")
		fmt.Fprintln(w, "  run `polyclav midi list` to see its name.")
	} else {
		fmt.Fprintln(w, "  Connected MIDI input ports:")
		width := bannerNameWidth(ports)
		for _, p := range ports {
			if hint := bannerPortHint(p.Status); hint != "" {
				fmt.Fprintf(w, "      %-*s  (%s)\n", width, p.Name, hint)
			} else {
				fmt.Fprintf(w, "      %s\n", p.Name)
			}
		}
		pick := suggestAllowEntry(bannerSuggestedPort(ports))
		fmt.Fprintln(w)
		fmt.Fprintln(w, "  Pick one — a short, stable fragment of the name is enough.")
		fmt.Fprintf(w, "  Add to %s:\n", configPath)
		fmt.Fprintln(w)
		fmt.Fprintf(w, "      [midi]\n      allow_devices = [%q]\n", pick)
		fmt.Fprintln(w)
		fmt.Fprintln(w, "  Or tick the box in the web UI's MIDI devices panel, or start")
		fmt.Fprintln(w, "  polyclav with:")
		fmt.Fprintln(w)
		fmt.Fprintf(w, "      polyclav --midi-allow %q\n", pick)
	}
	fmt.Fprintln(w, rule)
	fmt.Fprintln(w)
}

// bannerPortHint labels the ports that are enumerated but are not
// keyboards, so the list doesn't read as "pick any of these" when two of
// the three entries would be a mistake. "" for an ordinary port.
func bannerPortHint(s midi.PortStatus) string {
	switch s {
	case midi.PortDAWOnly:
		return "control surface, not keys"
	case midi.PortLoopback:
		return "loopback, not a keyboard"
	default:
		return ""
	}
}

// bannerNameWidth is the column width that aligns the hints above,
// abandoned past 56 columns so one pathologically long port name can't
// push every hint off an 80-column terminal.
func bannerNameWidth(ports []midi.PortInfo) int {
	width := 0
	for _, p := range ports {
		if n := len(p.Name); n > width {
			width = n
		}
	}
	if width > 56 {
		return 0
	}
	return width
}

// bannerSuggestedPort picks which port to build the copy-paste line from:
// the first plain, selectable one. Suggesting the Midi Through loopback
// just because it enumerates first would be actively harmful advice —
// it echoes the bus back into the synth. Falls back to the first port
// when every candidate is flagged, so there is always a suggestion.
func bannerSuggestedPort(ports []midi.PortInfo) string {
	for _, p := range ports {
		if bannerPortHint(p.Status) == "" {
			return p.Name
		}
	}
	return ports[0].Name
}

// alsaAddrSuffixRe matches the volatile " <client>:<port>" address ALSA
// appends to an enumerated port name (e.g. the " 36:0" in
// "CASIO USB-MIDI:CASIO USB-MIDI MIDI 1 36:0").
var alsaAddrSuffixRe = regexp.MustCompile(`\s+\d+:\d+$`)

// suggestAllowEntry trims an enumerated port name down to the stable
// fragment worth pasting into allow_devices: that ALSA address shifts on
// replug/reboot, so suggesting the full string would hand the user an
// entry that quietly stops matching later
// (docs/MIDI_DEVICE_MATCHING.md). Anything else is left alone — a name
// that is already stable is its own best substring.
func suggestAllowEntry(port string) string {
	if trimmed := strings.TrimSpace(alsaAddrSuffixRe.ReplaceAllString(port, "")); trimmed != "" {
		return trimmed
	}
	return port
}

// globalVelocity is a goroutine-safe holder for the daemon's global
// [midi.velocity] spec. It is seeded from the boot-time config and
// REPLACED when the web UI saves a velocity curve into config.toml
// (web.Deps.SetGlobalVelocity), so the file on disk and the spec the
// patch follower re-resolves from can never disagree. atomic.Pointer
// because Set runs on web request goroutines while Get runs on the hub
// follower goroutine.
type globalVelocity struct {
	p atomic.Pointer[config.VelocityConfig]
}

func newGlobalVelocity(seed config.VelocityConfig) *globalVelocity {
	g := &globalVelocity{}
	g.Set(seed)
	return g
}

// Set replaces the global velocity spec (stores a copy).
func (g *globalVelocity) Set(v config.VelocityConfig) { g.p.Store(&v) }

// Get returns the current global velocity spec by value.
func (g *globalVelocity) Get() config.VelocityConfig { return *g.p.Load() }

// makeInstallVelocity returns the follower apply func: it resolves the
// curve for the given patch (per-patch override, or the CURRENT global
// spec from gvel) and installs it at the MIDI funnel. Config was
// validated at Load, so an error is unexpected: warn and keep the
// previous curve rather than silently going linear. Returns whether a
// curve was installed (false = resolve failed, so the patch follower
// retries on the next hub event).
//
// Known limit: per-patch velocity overrides come from the boot-time
// patch registry (config is read once at startup), so a config-file
// edit to a patch's velocity_* fields — by hand or via PUT /api/config
// — still needs a restart. Only the GLOBAL spec is live-updatable, via
// the web UI's velocity save (gvel).
func makeInstallVelocity(logger *slog.Logger, ctl *controls.Controls, gvel *globalVelocity) func(*patches.Patch) bool {
	return func(p *patches.Patch) bool {
		curve, err := resolveVelocity(gvel.Get(), p)
		if err != nil {
			logger.Warn("velocity curve resolve", "err", err)
			return false
		}
		ctl.SetVelocityRemap(curve.Apply, curve.Describe())
		return true
	}
}

// resolveVelocity picks the velocity curve for patch p, most specific
// override first (docs/VELOCITY_CURVES.md):
//
//	per-patch points > per-patch curve/gamma > global points > global curve/gamma
//
// global is the daemon's CURRENT [midi.velocity] spec (the boot config's
// block, or whatever the web UI last saved — see globalVelocity). Within
// one scope points vs curve/gamma is a config.Load error, so the two
// same-scope rungs only both exist for configs built in code — the order
// still matters there so tests and future callers get one deterministic
// answer. For the patch fields and the global block alike, Gamma > 0
// with no curve name is the "custom" shorthand. p == nil (no patch
// selected) resolves the global curve. config.Load normalizes the global
// shorthand too; it is re-applied here so configs built in code (tests,
// Defaults()) behave identically. The global OutMin/OutMax were
// range-checked (0..127) at config.Load, so the uint8 conversions are
// lossless.
func resolveVelocity(global config.VelocityConfig, p *patches.Patch) (velocity.Curve, error) {
	if p != nil && len(p.VelocityPoints) > 0 {
		// Per-patch overrides carry no clamp fields (same as the
		// curve/gamma rung below): the velocity package defaults to 1..127.
		return newPointCurve(p.VelocityPoints, 0, 0)
	}
	if p != nil && (p.VelocityCurve != "" || p.VelocityGamma > 0) {
		name := p.VelocityCurve
		if name == "" {
			name = "custom"
		}
		return velocity.New(name, p.VelocityGamma, 0, 0)
	}
	v := global
	if len(v.Points) > 0 {
		return newPointCurve(v.Points, uint8(v.OutMin), uint8(v.OutMax))
	}
	name := v.Curve
	if name == "" && v.Gamma > 0 {
		name = "custom"
	}
	return velocity.New(name, v.Gamma, uint8(v.OutMin), uint8(v.OutMax))
}

// newPointCurve bridges the config-shaped [][]int point list (TOML has
// no fixed-size arrays) into the velocity package's [][2]uint8. Shape
// and range were already validated at config.Load; they are re-checked
// here — like the rest of resolveVelocity — so configs built in code
// fail loudly instead of silently truncating to uint8.
func newPointCurve(pts [][]int, outMin, outMax uint8) (velocity.Curve, error) {
	pairs := make([][2]uint8, len(pts))
	for i, pt := range pts {
		if len(pt) != 2 {
			return velocity.Curve{}, fmt.Errorf("velocity points[%d]: want an [x, y] pair, got %d values", i, len(pt))
		}
		if pt[0] < 0 || pt[0] > 127 || pt[1] < 0 || pt[1] > 127 {
			return velocity.Curve{}, fmt.Errorf("velocity points[%d]: [%d, %d] out of range 0..127", i, pt[0], pt[1])
		}
		pairs[i] = [2]uint8{uint8(pt[0]), uint8(pt[1])}
	}
	return velocity.NewFromPoints(pairs, outMin, outMax)
}

// buildVersion returns the main module's version from build info, or
// "devel" for untagged/dev builds — the short form used by the web UI's
// status payload (printVersion keeps the long human-readable dump).
func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := info.Main.Version; v != "" && v != "(devel)" {
			return v
		}
	}
	return "devel"
}

// ensureConfigExists is the first-run config bootstrap: if the user has
// no config.toml at the resolved path, mkdir -p the parent and drop
// the embedded polyclav.example.toml there. Never overwrites an
// existing file — only the absent case is handled. Errors from
// permission / disk-full bubble up; on success we log an INFO line so
// the user sees where the config landed. justCreated tells the caller
// whether this really is a brand-new install (config didn't exist a
// moment ago) as opposed to a pre-existing, deliberately-edited config
// that happens to be missing deps for some other reason — printStartupError
// uses it to decide how strongly to lead with "run polyclav bootstrap".
func ensureConfigExists(path string, logger *slog.Logger) (justCreated bool, err error) {
	if _, err := os.Stat(path); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("stat %q: %w", path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return false, fmt.Errorf("mkdir %q: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, config.ExampleConfig(), 0o644); err != nil {
		return false, fmt.Errorf("write %q: %w", path, err)
	}
	logger.Info("wrote default config", "path", path)
	return true, nil
}

// isStockExampleConfig reports whether the file at path is still
// byte-identical to the embedded example config — i.e. the user hasn't
// customized [[patches]] at all. Unlike ensureConfigExists's justCreated
// (true only for the exact process invocation that wrote the file, and
// never again after that), this stays true across every subsequent run
// until the user actually edits the config, which is what the
// auto-bootstrap offer really needs: someone who ran polyclav once,
// declined or never got to bootstrap, and is running it again is in the
// same "unmodified example, no soundfonts yet" situation as their very
// first run.
func isStockExampleConfig(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	return bytes.Equal(data, config.ExampleConfig())
}

// printStartupError renders a config-validation failure as a
// multi-line, human-formatted message on stderr — not via slog. The
// daemon log format (key=value pairs) is unreadable for a first-run
// user staring at a missing-soundfont message; this is the only path
// where we step outside structured logging.
//
// firstRun (from ensureConfigExists) is the common case for anyone who
// just installed polyclav (via `uvx polyclav`, Homebrew, or a fresh
// clone) and ran it for the first time: the embedded example config was
// just seeded and, predictably, its soundfonts aren't downloaded yet.
// That's not a real error to weigh options over — it leads with the one
// obvious fix instead of presenting it as one of three equal choices.
func printStartupError(w io.Writer, configPath string, mde *config.MissingDepsError, firstRun bool) {
	fmt.Fprintln(w, "polyclav cannot start: config validation failed")
	fmt.Fprintln(w)
	fmt.Fprintln(w, mde.Error())
	fmt.Fprintln(w)
	if firstRun {
		fmt.Fprintln(w, "Looks like this is your first run: get everything working with")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "    polyclav bootstrap")
		fmt.Fprintln(w)
		fmt.Fprintln(w, "then run polyclav again. Other options:")
		fmt.Fprintln(w, "  - Hear sound now (no download):  keep only a native patch (type=\"native\") — needs no files")
		fmt.Fprintf(w, "  - Trim broken patches instead:    edit %s\n", configPath)
	} else {
		fmt.Fprintln(w, "To fix, choose one:")
		fmt.Fprintln(w, "  - Hear sound now (no download):  keep only a native patch (type=\"native\") — needs no files")
		fmt.Fprintln(w, "  - Download example soundfonts:   polyclav bootstrap")
		fmt.Fprintf(w, "  - Trim broken patches:           edit %s\n", configPath)
	}
	fmt.Fprintln(w)
	fmt.Fprintln(w, "Documentation: docs/INSTALL.md")
}

// isInteractiveTTY reports whether f is a real terminal. It gates the
// first-run auto-bootstrap offer below so a non-interactive invocation
// (piped stdin, a service manager, CI) never blocks on a prompt nobody
// can answer, and never silently launches a network-downloading,
// disk-writing operation either — only a real human at a real prompt
// can say yes.
func isInteractiveTTY(f *os.File) bool {
	if f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

// promptYN prints prompt and reads one line from r; a blank response
// (just Enter) counts as yes, matching the "[Y/n]" convention and
// bootstrap's own confirm(). Unlike that one, ANY read error — including
// EOF — counts as no here: bootstrap's confirm() defaults EOF to accept
// because the user already explicitly typed the `bootstrap` subcommand,
// but this prompt fires on its own from a bare `polyclav` invocation, so
// silence must never be read as consent.
func promptYN(r io.Reader, w io.Writer, prompt string) bool {
	fmt.Fprint(w, prompt)
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		return false
	}
	resp := strings.ToLower(strings.TrimSpace(line))
	return resp != "n" && resp != "no"
}

// promptRunBootstrapNow shows the missing-deps summary and asks,
// on a real terminal only, whether to run bootstrap right now. Returns
// false without printing or prompting at all when stdin isn't a real
// terminal — the caller falls back to the static printStartupError
// message in that case, same as before this existed.
func promptRunBootstrapNow(stdin *os.File, stdout io.Writer, mde *config.MissingDepsError) bool {
	if !isInteractiveTTY(stdin) {
		return false
	}
	fmt.Fprintln(stdout, mde.Error())
	fmt.Fprintln(stdout)
	return promptYN(stdin, stdout, "Run `polyclav bootstrap` now to download soundfonts + sfizz? [Y/n]: ")
}

// runFirstRunBootstrap is the state-changing half of the first-run
// offer, split out from promptRunBootstrapNow so it's testable without
// a real terminal — it assumes the user already said yes. Runs
// bootstrap (soundfonts, chaining into its own license-consent prompt
// over the same stdin/stdout — deliberately not AcceptLicenses:true, so
// this stays one continuous prompt-and-confirm session rather than
// silently skipping that consent) and the sfizz install, then reloads
// and re-validates the config so the caller can continue starting the
// daemon with it directly instead of telling the user to run polyclav
// again themselves.
func runFirstRunBootstrap(ctx context.Context, path string, stdin io.Reader, stdout, stderr io.Writer) (*config.Config, error) {
	if err := bootstrap.Run(ctx, bootstrap.Options{
		Dest:         defaultSoundfontDest(),
		SkipExisting: true,
		Stdin:        stdin,
		Stdout:       stdout,
		Stderr:       stderr,
	}); err != nil {
		return nil, fmt.Errorf("bootstrap: %w", err)
	}
	if err := bootstrap.InstallSfizzLib(ctx, bootstrap.SfizzLibOptions{
		Dest:         defaultSfizzLibDest(),
		SkipExisting: true,
		Stdout:       stdout,
	}); err != nil {
		return nil, fmt.Errorf("sfizz install: %w", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		return nil, fmt.Errorf("reload config: %w", err)
	}
	if err := config.Validate(cfg); err != nil {
		return nil, fmt.Errorf("still not runnable after bootstrap: %w", err)
	}
	return cfg, nil
}

// runBootstrap dispatches to the bootstrap package after parsing its
// own flag set (a sub-FlagSet rooted at os.Args[2:] so the main daemon
// flag parser stays clean). Returns the exit code main() should use.
func runBootstrap(args []string) int {
	fs := flag.NewFlagSet("bootstrap", flag.ExitOnError)
	dest := fs.String("dest", "", "destination directory for soundfonts (default: "+defaultSoundfontDest()+")")
	acceptShort := fs.Bool("y", false, "accept all licenses without prompting (same as --accept-licenses)")
	accept := fs.Bool("accept-licenses", false, "accept all licenses without prompting")
	skipExisting := fs.Bool("skip-existing", true, "skip files already present at the target path")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "Usage: polyclav bootstrap [flags]")
		fmt.Fprintln(fs.Output())
		fmt.Fprintln(fs.Output(), "Download the example soundfonts referenced by polyclav.example.toml.")
		fmt.Fprintln(fs.Output(), "On macOS and Linux, also installs polyclav's own prebuilt libsfizz to")
		fmt.Fprintln(fs.Output(), defaultSfizzLibDest()+"/ (not affected by --dest) so SFZ patches")
		fmt.Fprintln(fs.Output(), "work with no further steps.")
		fmt.Fprintln(fs.Output())
		fmt.Fprintln(fs.Output(), "Flags:")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}

	d := *dest
	if d == "" {
		d = defaultSoundfontDest()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := bootstrap.Run(ctx, bootstrap.Options{
		Dest:           d,
		AcceptLicenses: *accept || *acceptShort,
		SkipExisting:   *skipExisting,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "bootstrap failed: %v\n", err)
		return 1
	}

	// A no-op on any OS polyclav doesn't build a prebuilt sfizz for. On
	// macOS and Linux, installs polyclav's own prebuilt libsfizz (see
	// internal/bootstrap/sfizz.go for why upstream's own releases can't
	// be used directly on either platform) so SFZ patches work with no
	// further steps — the whole point of folding this into bootstrap
	// instead of leaving it as a doctor recommendation.
	if err := bootstrap.InstallSfizzLib(ctx, bootstrap.SfizzLibOptions{
		Dest:         defaultSfizzLibDest(),
		SkipExisting: *skipExisting,
	}); err != nil {
		fmt.Fprintf(os.Stderr, "bootstrap: sfizz install failed: %v\n", err)
		return 1
	}
	return 0
}

// parseLogLevel maps the --log-level flag to a slog.Level. "" (the flag's
// zero value, unreachable via flag.String's own default but kept for
// direct callers/tests) is treated the same as "info".
func parseLogLevel(s string) (slog.Level, error) {
	switch strings.ToLower(s) {
	case "debug":
		return slog.LevelDebug, nil
	case "info", "":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return 0, fmt.Errorf("invalid --log-level %q (valid: debug, info, warn, error)", s)
	}
}

func printVersion() {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		fmt.Println("polyclav (no build info available — not built as a Go module?)")
		return
	}

	var (
		revision, commitTime              string
		dirty                             bool
		compiler, tags, ldflags, cgoFlags string
		cgoEnabled, goos, goarch, goamd64 string
	)
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.time":
			commitTime = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		case "-compiler":
			compiler = s.Value
		case "-tags":
			tags = s.Value
		case "-ldflags":
			ldflags = s.Value
		case "CGO_ENABLED":
			cgoEnabled = s.Value
		case "CGO_LDFLAGS":
			cgoFlags = s.Value
		case "GOOS":
			goos = s.Value
		case "GOARCH":
			goarch = s.Value
		case "GOAMD64":
			goamd64 = s.Value
		}
	}

	version := info.Main.Version
	if version == "" || version == "(devel)" {
		version = "(devel)"
	}
	fmt.Printf("polyclav %s\n", version)
	fmt.Printf("  module:      %s\n", info.Main.Path)
	if revision != "" {
		dirtyTag := ""
		if dirty {
			dirtyTag = " (dirty)"
		}
		fmt.Printf("  commit:      %s%s\n", revision, dirtyTag)
	}
	if commitTime != "" {
		fmt.Printf("  committed:   %s\n", commitTime)
	}
	fmt.Printf("  go:          %s\n", info.GoVersion)
	if goos != "" && goarch != "" {
		archStr := goos + "/" + goarch
		if goamd64 != "" {
			archStr += " (" + goamd64 + ")"
		}
		fmt.Printf("  os/arch:     %s\n", archStr)
	}
	if compiler != "" {
		fmt.Printf("  compiler:    %s\n", compiler)
	}
	if cgoEnabled != "" {
		fmt.Printf("  cgo:         %s\n", cgoEnabled)
	}
	if cgoFlags != "" {
		fmt.Printf("  cgo ldflags: %s\n", cgoFlags)
	}
	if tags != "" {
		fmt.Printf("  build tags:  %s\n", tags)
	}
	if ldflags != "" {
		fmt.Printf("  ldflags:     %s\n", ldflags)
	}

	if len(info.Deps) > 0 {
		fmt.Printf("\nDependencies (%d):\n", len(info.Deps))
		for _, dep := range info.Deps {
			// Replaced modules show "actual" via dep.Replace.
			line := fmt.Sprintf("  %-50s %s", dep.Path, dep.Version)
			if dep.Replace != nil {
				line += fmt.Sprintf(" => %s %s", dep.Replace.Path, dep.Replace.Version)
			}
			fmt.Println(line)
		}
	}
}
