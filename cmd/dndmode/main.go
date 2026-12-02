//go:build darwin

// Command dndmode is a macOS Apple-Silicon CLI utility that locks the
// keyboard/trackpad behind a configurable unlock code while keeping the system
// awake (Phase 4-5 functionality). Phase 2 adds the per-screen overlay:
// cocoa.Init creates NSApp + screen observers, controller creates one
// black NSWindow per display on CGShieldingWindowLevel, and the main
// goroutine blocks on cocoa.RunApp(ctx) — the [NSApp run] loop — until
// ctx.Cancel triggers a synthetic stop event.
//
// Input is intentionally NOT blocked in Phase 2 (Cmd+Tab still works);
// CGEventTap arrives in Phase 4. PreFlight permission checks arrive in
// Phase 3. This is the visual-only milestone for AppKit/Cocoa debugging.
package main

import (
	// runtimepin's init() calls runtime.LockOSThread() to pin main goroutine
	// to OS thread #0 (m0). MUST be the first import — cocoa.Init / RunApp /
	// NSWindow ops depend on the invariant that main lives on m0.
	_ "github.com/dsbasko/dndmode/internal/runtimepin"

	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/dsbasko/dndmode/internal/config"
	"github.com/dsbasko/dndmode/internal/config/hotkey"
	"github.com/dsbasko/dndmode/internal/macos/audiomute"
	"github.com/dsbasko/dndmode/internal/macos/biometric"
	"github.com/dsbasko/dndmode/internal/macos/caffeinate"
	"github.com/dsbasko/dndmode/internal/macos/cocoa"
	"github.com/dsbasko/dndmode/internal/macos/eventtap"
	"github.com/dsbasko/dndmode/internal/macos/focus"
	"github.com/dsbasko/dndmode/internal/macos/globalhotkey"
	"github.com/dsbasko/dndmode/internal/macos/permissions"
	"github.com/dsbasko/dndmode/internal/macos/powerassert"
	"github.com/dsbasko/dndmode/internal/matcher"
	"github.com/dsbasko/dndmode/internal/state"
	runtimepkg "github.com/dsbasko/dndmode/internal/state/runtime"
	watchpkg "github.com/dsbasko/dndmode/internal/state/watch"
	"github.com/dsbasko/dndmode/internal/supervisor"
)

const (
	// configRelPath is the user-relative config path. POSIX-stable via
	// os.UserHomeDir (mitigation).
	configRelPath = ".config/dndmode/config.yml"

	// runtimeRelPath is the user-relative runtime.json path — the single
	// source for that name. Step 5c reads it through $HOME; the
	// --set-password branch resolves it as a sibling of the config path it
	// was handed, so both must agree on the file name or the two live-peer
	// checks would be looking at different files.
	runtimeRelPath = ".config/dndmode/runtime.json"

	// Granular exit codes per the design notes (Phase 3 expansion). Slots 6/7
	// are Phase 5 (Shortcuts missing / runtime JSON
	// non-recoverable); slot 8 added by Phase 4 for top-level
	// panic recovery (per the design notes the design notes
	// originally suggested code 7, but exitRuntimeJSON owns that
	// slot in Phase 5, so the next-available 8 is the minimum-regression
	// resolution). Stderr wording per the UI spec Copywriting Contract.
	exitOK                  = 0 // success
	exitConfigErr           = 1 // P1 — bad YAML, invalid, ambiguous or too-short unlock code, bad flag value
	exitPlatformErr         = 2 // non-arm64, macOS < 14, IOKit fundamentals
	exitPermissionDenied    = 3 // SIGINT in polling loop
	exitSecureInputConflict = 4 // SecureEventInput active
	exitConcurrentInstance  = 5 // live-PID match on orphan IOPMAssertion
	exitFocusSetup          = 6 // Phase 5 required Shortcuts not found
	exitRuntimeJSON         = 7 // Phase 5 cannot delete stale runtime file
	exitInternalErr         = 8 // Phase 4 top-level recover() in run() (the design notes)
)

// cancelStopper adapts context.CancelFunc to the supervisor.Stopper
// interface. RequestStop is idempotent at the Stopper-call level (sync.Once
// in supervisor.fireStop guarantees single invocation), and ctx.cancel
// itself is idempotent.
type cancelStopper struct {
	cancel context.CancelFunc
}

func (c *cancelStopper) RequestStop(_ string) { c.cancel() }

// gatedWriter forwards writes to w only while *on is true; otherwise it
// silently discards them (reporting a full write so callers never see a short
// write or error). It backs dndmode's debug output gate: run() builds one over
// os.Stdout and one over os.Stderr, both reading the SAME *bool, and points the
// slog logger at the stderr one. Flipping that single flag — raised by the
// --debug flag (Step 1) or `debug: true` in config (Step 5) — switches every
// banner, diagnostic, and log line on or off at once. Default OFF: dndmode is
// silent so a visible terminal (overlay_style none/glass) never leaks the
// unlock code (security stance: reveal nothing — see config.Config.Debug and
// ).
type gatedWriter struct {
	w  io.Writer
	on *bool
}

func (g *gatedWriter) Write(p []byte) (int, error) {
	if !*g.on {
		return len(p), nil
	}
	return g.w.Write(p)
}

// resolveBoolFlag implements the --mute/--focus tri-state precedence: an empty
// flag value means "use the config default", a non-empty value is parsed with
// strconv.ParseBool (accepting 1/t/T/TRUE/true/0/f/F/FALSE/false). A junk value
// returns the ParseBool error so the caller can emit a source-naming stderr
// line and exit 1 — mirroring the invalid---style handling at Step 5b.1.
func resolveBoolFlag(flagVal string, configDefault bool) (bool, error) {
	if flagVal == "" {
		return configDefault, nil
	}
	return strconv.ParseBool(flagVal)
}

// parseTimer resolves the --timer flag's raw string into an auto-disable
// duration. An empty string (the common case — the operator did not pass
// --timer) returns 0 with no error, meaning "no deadline: run until the unlock code or
// signal". A non-empty value is parsed with time.ParseDuration, so it takes the
// same grammar as any Go duration ("30m", "1h30m", "90s"); a parse failure or a
// non-positive result (0 or negative — nonsensical for a countdown) returns an
// error whose message main() embeds in a --timer-naming stderr line before
// exiting 1, mirroring how resolveBoolFlag / config.ValidateOverlayStyle surface
// bad flag values. Kept pure (no side effects) so it is unit-tested directly
// (Test_parseTimer) like resolveBoolFlag.
func parseTimer(flagVal string) (time.Duration, error) {
	if flagVal == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(flagVal)
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("must be positive (e.g. 30m, 1h30m, 90s)")
	}
	return d, nil
}

// parseStyleFlag splits a --style value into its base style plus an optional
// ":<suffix>" whose meaning depends on the base:
//   - "glass:24"        => ("glass", *24, "", nil)  -- CIGaussianBlur radius override
//   - "terminal:python" => ("terminal", nil, "python", nil)  -- source language
//
// A bare style => (s, nil, "", nil). A suffix on any base other than glass or
// terminal, a non-numeric / out-of-range glass radius, or an unknown terminal
// language is an error. The base style itself is NOT validated here — the caller
// runs config.ValidateOverlayStyle so its error text can name the source (flag vs
// config). Kept pure so it is unit-tested directly (Test_parseStyleFlag) like
// parseTimer / resolveBoolFlag.
func parseStyleFlag(s string) (string, *float64, string, error) {
	base, suffix, hasSuffix := strings.Cut(s, ":")
	if !hasSuffix {
		return s, nil, "", nil
	}
	switch base {
	case config.OverlayStyleGlass:
		v, perr := strconv.ParseFloat(strings.TrimSpace(suffix), 64)
		if perr != nil {
			return "", nil, "", fmt.Errorf("blur radius %q must be a number", suffix)
		}
		if verr := config.ValidateGlassBlur(v); verr != nil {
			return "", nil, "", verr
		}
		return base, &v, "", nil
	case config.OverlayStyleTerminal:
		lang := strings.TrimSpace(suffix)
		if verr := config.ValidateTerminalLanguage(lang); verr != nil {
			return "", nil, "", verr
		}
		return base, nil, lang, nil
	default:
		return "", nil, "", fmt.Errorf("the ':<...>' suffix is only valid with glass or terminal (got %q)", base)
	}
}

// armTimer starts a one-shot timer that auto-disables dndmode after d by calling
// cancel — the ctx cancel from Step 3, NOT the NotifyContext stop, so the timer
// never unregisters a signal handler — so expiry drives the EXACT clean
// shutdown path as the unlock code or a signal: ctx cancels → cocoa.RunApp's
// watcher posts the synthetic stop event and [NSApp run] returns nil (full mode)
// / the caffeinate select wakes on ctx.Done() (none mode) → LIFO Cleanup → exit
// 0. A non-positive d disarms the timer (returns a no-op func) so callers can
// pass an unresolved --timer unconditionally. The returned func stops the timer
// and MUST be deferred by the caller: an early exit (unlock code/signal before expiry)
// would otherwise leave a stray AfterFunc goroutine armed to fire cancel after
// run() has already returned. cancel is idempotent, so a benign race between a
// near-simultaneous signal and the timer is harmless. time.AfterFunc runs its
// callback on its own goroutine; context.CancelFunc is documented thread-safe.
func armTimer(d time.Duration, cancel context.CancelFunc, log *slog.Logger) func() {
	if d <= 0 {
		return func() {}
	}
	t := time.AfterFunc(d, func() {
		log.Info("auto-disable timer elapsed; shutting down", slog.Duration("after", d))
		cancel()
	})
	return func() { t.Stop() }
}

func main() {
	os.Exit(run())
}

// cliFlags is the parsed command line. Every field is a pointer into the
// FlagSet, exactly what flag.Bool / flag.String return; run() dereferences
// them after Parse.
type cliFlags struct {
	debug, setPassword, watch, kill, status *bool
	style, mute, focus, timer               *string
}

// defineFlags registers every flag on fs and returns the pointers. It is the
// single place flags are declared, so usage_test can walk the FlagSet and
// check that --help (usageText) names each one.
func defineFlags(fs *flag.FlagSet) cliFlags {
	var fl cliFlags
	// --debug un-silences ALL console output for the run (banners + diagnostics +
	// debug-level logging). Default OFF = silent; only the exit code speaks.
	fl.debug = fs.Bool("debug", false, "enable all console output (banners + diagnostics + debug logging); default: silent, exit codes only")
	// --style overrides overlay_style from the YAML config (QUICK-gh8 follow-up):
	// when non-empty it WINS over cfg.OverlayStyle so an operator can pick a look
	// for a single run without editing ~/.config/dndmode/config.yml. Empty (the
	// default) means "use whatever the config says". Validated at Step 5b.1 with
	// the same ValidateOverlayStyle gate as the config value.
	fl.style = fs.String("style", "", "override overlay_style for this run (black|matrix|terminal[:go|python|typescript|rust|ys|sql|psql|mysql|oracle|varaq|elvish]|dvd|gold|bamboo|glass[:radius]|none); empty = use config")
	// --mute / --focus override the config keys for a single run (same
	// precedence as --style: non-empty WINS over YAML, empty = use config).
	// Tri-state strings ("" | "true" | "false") rather than flag.Bool because a
	// plain bool flag cannot express "absent → fall back to config" — a missing
	// --mute must mean "use cfg.Mute (default true)", not "false". Parsed via
	// strconv.ParseBool at Step 8b; junk → exitConfigErr (mirrors invalid --style).
	fl.mute = fs.String("mute", "", "override mute for this run (true|false); empty = use config")
	fl.focus = fs.String("focus", "", "override focus/DND for this run (true|false); empty = use config")
	// --timer sets a per-run auto-disable deadline: after the given Go duration
	// (time.ParseDuration grammar — "30m", "1h30m", "90s") elapses while dndmode is
	// ACTIVE, dndmode tears down and exits 0 exactly as if the unlock code were
	// pressed. Empty (the default) means no deadline — run until the unlock code or a
	// signal (SIGINT/SIGTERM/SIGHUP). Per-run ONLY: there is intentionally no config
	// key (a persistent auto-off default would surprise; typing --timer is the
	// deliberate opt-in). Works for EVERY overlay_style, including none/caffeinate,
	// because the timer merely triggers the same ctx-cancel shutdown both modes
	// already await (see armTimer). Parsed at Step 5b.2 via parseTimer; junk /
	// non-positive → exitConfigErr (mirrors invalid --style), naming --timer.
	fl.timer = fs.String("timer", "", "auto-disable after this long, then exit 0 (Go duration, e.g. 30m, 1h30m, 90s); empty = run until the unlock code or a signal")
	// --set-password is a one-shot maintenance command, not a session modifier:
	// it captures a new unlock sequence from real keystrokes (twice, so a typo
	// cannot lock the user out), rewrites unlock_code in the config as a salted
	// unlock_salt / unlock_hash pair, and exits. Dispatched at Step 2.5 below,
	// BEFORE Step 3, so it never builds a RestoreState and never touches Focus,
	// audio, the IOPMAssertion or the single-instance lock. Every other session
	// flag is refused alongside it (setPasswordFlags.conflictingFlag).
	fl.setPassword = fs.Bool("set-password", false, "capture a new unlock sequence and store it hashed in the config, then exit")
	// --watch turns the one-shot session into a resident trigger: instead of
	// locking immediately, dndmode registers the activate_hotkey combination
	// with Carbon, waits, and raises a full session every time it is pressed —
	// returning to waiting after each unlock.
	//
	// It runs in the BACKGROUND: the command re-executes this binary detached
	// from the terminal, waits until that process is ready, and returns
	// (daemon.go). The background process is an ordinary one — `ps` shows it,
	// --status describes it, --kill or SIGTERM ends it — and there is still no
	// launchd job: nothing restarts it and nothing starts it at login.
	//
	// While it waits the process holds nothing: no shield, no tap, no power
	// assertion, no runtime.json, no Focus. It does not need Accessibility to
	// wait, either — RegisterEventHotKey is matched by the OS, so dndmode never
	// observes a keystroke that is not its own trigger. Accessibility IS still
	// required for the sessions that follow, which is why the shell checks for
	// it up front (Step 9) rather than at the first press.
	fl.watch = fs.Bool("watch", false, "start a background process that waits for the activate_hotkey combination and locks on each press; see --status and --kill")
	// --kill / --status are the controls for that background process. Like
	// --set-password they are commands rather than session flags: dispatched
	// at Step 2.6 below, before Step 3, so they build no RestoreState and
	// refuse every session flag (controlFlags.conflict).
	fl.kill = fs.Bool("kill", false, "stop the background --watch process, then exit 0 (also 0 when none was running)")
	fl.status = fs.Bool("status", false, "report the background --watch process, then exit: 0 when it is running, 9 when it is not")
	return fl
}

// run is the testable entry point (main calls os.Exit(run())). Acceptance
// tests fork the binary as a subprocess; unit-level testing of run()
// directly is not done because too much main-thread Cocoa state crosses
// boundaries.
//
// Step ordering (Phase 3 —..,; verbatim per the design notes):
//
// 1. Parse --debug flag (P1) + --style overlay-style override flag.
// 2. slog logger to stderr (P1 /).
// 2.5. --set-password → runSetPassword and return. Deliberately ahead of Step
//
//	3: the command rewrites one config key and exits, so it must not build a
//	RestoreState, install the session signal handlers, or print the cleanup
//	banner. See setpassword.go.
//
// 2.6. --kill / --status → runWatchControl and return, for the same reason.
//
//	See control.go.
//
// 2.7. --watch without DNDMODE_WATCH_DAEMON → spawnWatchDaemon and return:
//
//	the terminal process is only the launcher; the background process it
//	starts runs everything below. See daemon.go.
//
//	 3. signal.NotifyContext(ctx, SIGINT, SIGTERM, SIGHUP) (replaces the
//	    plain-context cancel pattern used in Phase 2; SIGINT/SIGTERM/SIGHUP now
//	    flow into ctx.Done directly).
//	 4. RestoreState + defer Cleanup + stdout "cleaning up… done." banner (P1).
//	 5. Resolve home dir.
//	 6. Load config + resolve the unlock code.
//	 7. stdout config banner.
//	 8. permissions.CheckPlatform —; exit 2 on ErrNonArm64/ErrMacOSBelow14.
//
// 8.5. runtimepkg.IsLiveInstance (Phase 6, ordering) — cold-start
//
//	single-instance gate; alive peer → stderr template + exit 5 (mirrors Step
//	10.5 ErrConcurrentInstance dispatch). Runs AFTER platform check so
//	cross-arch / pre-Sonoma users surface exit 2 first; runtimeMgr is reused
//
// at Steps 10.5, 12, 13.3 (single Manager invariant per Phase 5).
// 9. permissions.WaitForGrants — polling; ctx.Canceled → exit 3.
// 9.5. focus.CheckShortcuts —..; ErrShortcutsMissing → exit 6.
// 10. permissions.IsSecureEventInputActive —; true → exit 4.
// 10.5. runtimepkg.RecoverFromCrash under withPublishLock (busy → exit 5,
//
//	broken → exit 7) —..; live-PID → exit 5;
//	ErrFileDeletePersistent → exit 7; other → exit 2. The lock is the same
//
// one Step 13.3 takes and is dropped before this step returns: recovery
//
//	deletes runtime.json, and an unserialized delete lands on a peer's
//	freshly published snapshot.
//
// 11. powerassert.CleanupOrphans —; ErrConcurrentInstance → exit 5.
//  12. rs.Push(runtimepkg.NewManager(...)) — Phase 5 replaces mock-runtime-file.
//  13. powerassert.Acquire("dndmode active") —; rs.Push(assertion).
//     13.3. acquirePublishLock (busy → exit 5, broken → exit 7) → peer re-check
//
// (live → exit 5) → config fingerprint re-check (changed → exit 1) →
//
//	runtimepkg.Manager.Write({pid, started_at, prior_focus=nil, assertion_id})
//
// atomic temp+rename per the design notes → release. Every refusal
// inside that section calls Manager.Disown first: the file it would
// otherwise delete belongs to a peer, not to this process.
// 13.7. focus.Activate (warn on fail per) + rs.Push(focus.NewReleaser(...))
// slot #4 in LIFO.
// 14. cocoa.Init — (moved DOWN after permission checks).
// 15. cocoa.NewController CreateWindowsForAllScreens — P2; rs.Push(controller).
//  16. supervisor.New(log, stopper) + supervisor.Start(ctx) — swapped BEFORE
//
// eventtap (Phase 4) because InstallAll needs sup.ExitTrigger() as
//
//		its sink channel.
//	 17. eventtap.InstallAll(unlockVerifier, sup.ExitTrigger(), log) — Phase 4;
//	    composes tap + watchdog + wake observer into a single Releaser;
//	    rs.Push(tapRel). Replaces the Phase 3 mock-tap placeholder.
//	 18. stdout "dndmode: active. press Ctrl-C.".
//	 19. cocoa.RunApp(ctx) → sup.Wait() → return exitOK; defer Cleanup LIFO;
//
// top-level recover defer (registered FIRST inside run, Phase 4
// ) catches any Cocoa-panic AFTER Cleanup, exits with exitInternalErr=8.
//
// cleanup execution order via push-stack LIFO unwind (Phase 4
// finalises tap-releaser): eventtap → windows → "dndmode active" → focus
// → runtime-file.
func run() int {
	// --- Debug output gate (see gatedWriter + config.Config.Debug) ---
	// EVERY user-facing console write — stdout banners, stderr diagnostics, the
	// slog logger, and the panic trace below — is routed through outW/errW and
	// suppressed while debugOn is false. debugOn starts false (SILENT default: a
	// visible terminal under overlay_style none/glass must never leak the
	// unlock code — security stance) and is raised by the --debug flag (Step 1)
	// then `debug: true` in config (Step 5). Both writers hold &debugOn, so
	// raising it un-gates everything written afterwards; it is never lowered
	// (debug is additive). Declared BEFORE the recover defer so that defer can
	// reference errW — it remains the FIRST defer registered (invariant:
	// runs LAST on unwind), since these declarations are not defers.
	var debugOn bool
	outW := &gatedWriter{w: os.Stdout, on: &debugOn}
	errW := &gatedWriter{w: os.Stderr, on: &debugOn}

	// --- (Phase 4 the design notes): top-level recover defer ---
	// Registered FIRST inside `run()` so Go's LIFO defer unwind runs this
	// defer LAST — AFTER `defer stop()` (Step 3 signal.NotifyContext) and
	// AFTER `defer func() { rs.Cleanup(); ... }` (Step 3 RestoreState).
	// By the time `recover()` here returns non-nil:
	//   - rs.Cleanup has already drained the LIFO release stack (overlay
	//     hidden, IOPMAssertion released, runtime.json removed, Focus
	//     deactivated, eventtap released);
	//   - signal handlers are unregistered;
	//   - stdout cleanup banner already printed.
	// All that remains is the os.Exit with a distinct code so subprocess
	// acceptance tests (TestAcceptance_LIFE10_PanicRecover, added by plan
	//) can assert the panic-vs-normal path. debug.Stack() is
	// captured BEFORE Exit so the operator sees a faithful trace.
	//
	// Exit code = exitInternalErr (8). the design notes originally suggested
	// 7, but Phase 5 already owns slot 7 (exitRuntimeJSON /). 8 is
	// the minimum-regression resolution per the design notes.
	defer func() {
		if r := recover(); r != nil {
			_, _ = fmt.Fprintf(errW, "dndmode: PANIC: %v\n%s\n", r, debug.Stack())
			os.Exit(exitInternalErr)
		}
	}()

	// --- Signal-handler lifetime (pairs with Step 3 below) ---
	// The unregister call for signal.NotifyContext is deferred HERE, ~200 lines
	// before the handlers are actually installed, because defer order is what
	// decides whether a second Ctrl-C is a no-op or a kill. Deferring it at Step
	// 3 (the natural place) registers it AFTER the rs.Cleanup defer below, so
	// LIFO unwind would unregister the handlers FIRST and run the whole teardown
	// — overlay, event tap, audio unmute, Focus off, runtime.json — with SIGINT
	// back at its default disposition. A second Ctrl-C during that ~100ms window
	// (the reflex when a program looks slow to quit) would then kill the process
	// mid-unwind, leaving Focus on, audio muted and runtime.json naming a PID
	// that no longer exists, which the next launch reads as a crash. Registered
	// before rs.Cleanup, it runs after it, so the handlers outlive every
	// releaser. TestAcceptance_DoubleSIGINT_NoOp pins the no-op semantics.
	//
	// stopSignals stays nil on every path that returns before Step 3 (bad flags,
	// --help, platform check); the nil guard is what makes that safe.
	var stopSignals func()
	defer func() {
		if stopSignals != nil {
			stopSignals()
		}
	}()

	// --- Step 1: Parse flags (stdlib flag) ---
	// The definitions and the reasoning behind each flag live in defineFlags;
	// --help prints usageText (usage.go) rather than flag.PrintDefaults.
	fl := defineFlags(flag.CommandLine)
	flag.Usage = printUsage
	flag.Parse()
	// Raise the output gate for the whole run when --debug is set. `debug: true`
	// in config can also raise it after Load (Step 5); either source enables
	// output. Never lowered — debug is additive.
	debugOn = *fl.debug

	// --- Step 2: slog logger — writes through the gated errW ---
	// Level is always Debug; the errW gate (not the level) decides visibility, so
	// enabling debug from EITHER --debug or `debug: true` surfaces the same lines.
	// When debugOn is false errW discards everything, so the logger stays silent.
	log := slog.New(slog.NewTextHandler(errW, &slog.HandlerOptions{Level: slog.LevelDebug}))

	// --- Step 2.5: --set-password (returns; never reaches the session steps) ---
	// Placed AFTER the logger (so the branch has one) and BEFORE Step 3 on
	// purpose: RestoreState and its deferred Cleanup exist to unwind a dndmode
	// session, and this command starts none. Running it below Step 3 would make
	// a config edit print "cleaning up… done." and, worse, put the branch on the
	// same teardown path as a live overlay.
	//
	// os.Stdout is passed UNGATED for the two prompts and the success line;
	// errW keeps every diagnostic behind the debug gate. runSetPassword's doc
	// comment justifies both halves of that split.
	//
	// &debugOn, not debugOn: the branch loads the config itself (Step 5 is
	// below it and it never gets there), so it is the one that has to apply
	// `debug: true` to the gate errW and the logger already hold.
	if *fl.setPassword {
		return runSetPassword(context.Background(), setPasswordFlags{
			style:  *fl.style,
			timer:  *fl.timer,
			mute:   *fl.mute,
			focus:  *fl.focus,
			watch:  *fl.watch,
			kill:   *fl.kill,
			status: *fl.status,
		}, os.Stdout, errW, &debugOn, log)
	}

	// --- Step 2.6: --kill / --status (return; never reach the session steps) ---
	// Same placement and the same reasoning as --set-password: these manage
	// the background watch process and start nothing, so they must not build
	// a RestoreState or print the cleanup banner. Their output is ungated —
	// see control.go for why.
	if *fl.kill || *fl.status {
		return runWatchControl(controlFlags{
			style:       *fl.style,
			timer:       *fl.timer,
			mute:        *fl.mute,
			focus:       *fl.focus,
			watch:       *fl.watch,
			setPassword: *fl.setPassword,
			kill:        *fl.kill,
			status:      *fl.status,
		}, os.Stdout, os.Stderr, log)
	}

	// --- Step 2.7: --watch launcher (return; the background process does the rest) ---
	// The process the user typed `dndmode --watch` into is only the launcher:
	// it re-executes this binary detached and waits for it to report ready
	// (daemon.go). Everything below this line, when *fl.watch is set, runs in
	// that background process — identified by daemonReadyPipe — which inherits
	// the terminal's stdout/stderr for the duration of its startup, so every
	// diagnostic it prints lands exactly where the foreground mode's did.
	//
	// The launcher runs BEFORE Step 3 for the same reason the commands above
	// do: it starts no session of its own and must not print a cleanup banner
	// for one. Flag validation, config loading and every permission check
	// happen once, in the background process, which is the one that has to
	// pass them.
	var readyPipe *os.File
	if *fl.watch {
		pipe, isDaemon, perr := daemonReadyPipe()
		if perr != nil {
			// Ungated: the message tells the user how to fix their
			// environment, and nothing about it is secret.
			_, _ = fmt.Fprintf(os.Stderr, "dndmode: %v\n", perr)
			return exitPlatformErr
		}
		if !isDaemon {
			return spawnWatchDaemon(os.Stderr)
		}
		readyPipe = pipe
	}

	// --- Step 3: RestoreState + deferred Cleanup with stdout banner ---
	rs := state.NewRestoreState(log)
	defer func() {
		if err := rs.Cleanup(); err != nil {
			log.Error("cleanup returned aggregated error", slog.Any("err", err))
		}
		// Single user-facing line on stdout. Printed AFTER Cleanup
		// completes — proof that defer chain ran.
		_, _ = fmt.Fprintln(outW, "dndmode: cleaning up… done.")
	}()

	// --- Step 4: Resolve config path (mitigation) ---
	home, err := os.UserHomeDir()
	if err != nil {
		log.Error("resolve home dir", slog.Any("err", err))
		return exitPlatformErr
	}
	cfgPath := filepath.Join(home, configRelPath)

	// --- Step 5: Load config ---
	loader := config.NewLoader(cfgPath)
	// LoadWithSource, not Load: the raw bytes are what Step 5a fingerprints,
	// and they have to be the ones this parse consumed. See below.
	cfg, cfgRaw, created, err := loader.LoadWithSource()
	if err != nil {
		_, _ = fmt.Fprintln(errW, err)
		return exitConfigErr
	}
	// `debug: true` in config raises the output gate too (the --debug flag, Step
	// 1, is the per-run equivalent; either source enables output). Applied right
	// after a successful Load so the Step 6 banner and everything downstream honor
	// it. A config PARSE error above is governed by --debug alone (config not yet
	// read at that point) — run `dndmode --debug` to diagnose a silently-failing
	// config.
	if cfg.Debug {
		debugOn = true
	}

	// --- Step 5.9: bring an older config.yml up to date ---
	// A config written by an earlier release still WORKS — absent keys have
	// always normalized to defaults, and a value whose name changed since is
	// still accepted under its old spelling — but it documents only the keys that
	// existed when it was created, and this file is the only documentation most
	// users ever read. config.MigrateFile appends the missing commented sections
	// and respells the renamed values, and touches nothing else; it proves the
	// edit changed no setting before writing, so it cannot alter how this run
	// behaves.
	//
	// Placed BEFORE Step 5a rather than after, and that ordering is the whole
	// reason this is not simply appended anywhere convenient. The fingerprint
	// below is re-checked under the publish lock at Step 13.3, and a config
	// rewritten AFTER it was taken would look exactly like a --set-password
	// landing mid-startup: the run would refuse with "config changed while
	// dndmode was starting" and the user would see a migration they never asked
	// for abort their lock. Re-reading here means the fingerprint describes what
	// is actually on disk.
	//
	// Taken under the SAME publish lock --set-password holds, because both
	// rewrite this file. A lock we cannot get means someone else is mid-write:
	// skip silently and migrate on a later run. Nothing here is worth making a
	// user wait for, let alone worth refusing to lock over — every failure below
	// is advisory, logged at debug level, and leaves a working config in place.
	if !created {
		if release, lockErr := acquirePublishLock(filepath.Dir(cfgPath)); lockErr == nil {
			mig, migErr := config.MigrateFile(cfgPath)
			release()
			switch {
			case migErr != nil:
				log.Debug("config migration skipped", slog.Any("err", migErr))
			case mig.Changed():
				if len(mig.Documented) > 0 {
					log.Debug("config documentation updated", slog.Any("keys", mig.Documented))
				}
				if len(mig.Renamed) > 0 {
					log.Debug("config values respelled", slog.Any("keys", mig.Renamed))
				}
				// Re-read so cfg and cfgRaw describe the file as it now exists.
				// A failure here is not fatal either: the values already loaded
				// are still valid, and MigrateFile proved the rewrite was
				// semantically identical before it landed.
				if newCfg, newRaw, _, rerr := loader.LoadWithSource(); rerr != nil {
					log.Debug("re-read after migration failed; continuing with the loaded config",
						slog.Any("err", rerr))
				} else {
					cfg, cfgRaw = newCfg, newRaw
				}
			}
		} else {
			log.Debug("config migration skipped: publish lock unavailable", slog.Any("err", lockErr))
		}
	}

	// --- Step 5a: fingerprint the bytes Load just parsed ---
	// Compared again under the publish lock at Step 13.3. Everything between
	// those two points — the platform check, an unbounded WaitForGrants, crash
	// recovery, the IOPMAssertion acquire — runs while a concurrent `dndmode
	// --set-password` is free to rewrite this exact file, and the verifier
	// resolved at Step 5b below would then be a secret the config no longer
	// names. See acquirePublishLock for the full shape of that race and why the
	// two sides cannot see each other without a shared lock.
	//
	// Over cfgRaw and NEVER over a fresh read of cfgPath: SaveUnlockHash
	// publishes by atomic rename, so a rename landing between Load's read and a
	// re-read here would pair the OLD verifier with the NEW file's fingerprint,
	// and Step 13.3 would then find nothing changed and start the shield with
	// the superseded secret — the failure this check exists to catch, produced
	// by the check itself. See config.Loader.LoadWithSource.
	cfgFingerprint := configFingerprintOf(cfgRaw)

	// --- Step 5b: Resolve + validate the unlock code ---
	// config.ResolveUnlockCode owns the unlock_code / unlock_hash /
	// deprecated-hotkey precedence table and every length rule; main only
	// phrases the outcome. The error text names the KEY, never the value — a
	// diagnostic that echoed the secret would defeat the whole
	// silent-by-default stance (see gatedWriter above).
	//
	// It returns a matcher.Verifier rather than the parsed steps, so main
	// never holds the plaintext secret in a form it could print. That is also
	// why the weak-code verdict comes back as a BOOLEAN computed in the
	// resolver: the steps it is derived from do not survive the call, and
	// re-parsing here to recover them would duplicate the precedence table.
	unlockVerifier, unlockSource, unlockWeak, err := config.ResolveUnlockCode(&cfg)
	if err != nil {
		_, _ = fmt.Fprintf(errW, "dndmode: %v. Fix %s.\n", err, cfgPath)
		return exitConfigErr
	}

	// --- Step 5b.1: Resolve + validate overlay style (QUICK-gh8, T-gh8-01) ---
	// Precedence: the --style flag (Step 1), when non-empty, OVERRIDES
	// cfg.OverlayStyle — a per-run look selection that ignores the YAML config
	// entirely. Empty flag falls back to the config value. Either source is
	// value-validated HERE, before any window is created: yaml.Strict() rejects
	// unknown KEYS but not unknown VALUES, so a junk style would otherwise parse
	// fine. The error template names the offending SOURCE (flag vs config file)
	// so the operator knows where to fix it. overlayStyle (normalized:
	// ""=>"black") is declared in this scope so it is still visible at Step 15
	// (passed into NewController). styleSource feeds the Step 6 banner.
	overlayStyle := cfg.OverlayStyle
	styleSource := "config"
	var blurOverride *float64 // set only by a --style glass:N suffix
	var langOverride string   // set only by a --style terminal:<lang> suffix
	if *fl.style != "" {
		base, bo, lo, perr := parseStyleFlag(*fl.style)
		if perr != nil {
			_, _ = fmt.Fprintf(errW, "dndmode: invalid --style %q: %v.\n", *fl.style, perr)
			return exitConfigErr
		}
		overlayStyle = base
		blurOverride = bo
		langOverride = lo
		styleSource = "flag"
	}
	if err := config.ValidateOverlayStyle(overlayStyle); err != nil {
		if styleSource == "flag" {
			_, _ = fmt.Fprintf(errW, "dndmode: invalid --style %q: %v.\n", overlayStyle, err)
		} else {
			_, _ = fmt.Fprintf(errW, "dndmode: invalid overlay_style %q: %v. Fix overlay_style in ~/.config/dndmode/config.yml (valid: black, matrix, terminal, dvd, gold, bamboo, glass, none).\n", overlayStyle, err)
		}
		return exitConfigErr
	}
	overlayStyle = config.NormalizeOverlayStyle(overlayStyle)

	// Resolve the glass blur radius (only meaningful for overlay_style glass): a
	// --style glass:N suffix (blurOverride, already validated in parseStyleFlag)
	// wins; otherwise the config glass_blur value (nil => DefaultGlassBlur via
	// NormalizeGlassBlur), validated HERE so a junk glass_blur in YAML fails fast
	// like an invalid style. Threaded into NewController at Step 15.
	glassBlur := config.NormalizeGlassBlur(cfg.GlassBlur)
	if blurOverride != nil {
		glassBlur = *blurOverride
	} else if err := config.ValidateGlassBlur(glassBlur); err != nil {
		_, _ = fmt.Fprintf(errW, "dndmode: invalid glass_blur %g: %v. Fix glass_blur in %s.\n", glassBlur, err, cfgPath)
		return exitConfigErr
	}

	// Resolve the terminal source language (only meaningful for overlay_style
	// terminal): the --style terminal:<lang> suffix (langOverride, already
	// validated in parseStyleFlag) wins; otherwise the config terminal_language
	// value, validated HERE so a junk value in YAML fails fast like an invalid
	// style. Normalized ("" => go). Threaded into NewController at Step 15;
	// ignored for every non-terminal style. Mirrors the glass_blur resolution.
	terminalLanguage := cfg.TerminalLanguage
	if langOverride != "" {
		terminalLanguage = langOverride
	} else if err := config.ValidateTerminalLanguage(terminalLanguage); err != nil {
		_, _ = fmt.Fprintf(errW, "dndmode: invalid terminal_language %q: %v. Fix terminal_language in %s.\n", terminalLanguage, err, cfgPath)
		return exitConfigErr
	}
	terminalLanguage = config.NormalizeTerminalLanguage(terminalLanguage)

	// --- Step 5b.2: Resolve + validate the auto-disable timer (flag-only) ---
	// The timer is a per-run flag with no config key, so there is nothing to fall
	// back to: an empty flag means "no deadline". A non-empty value is validated
	// HERE — before the signal ctx, platform check, none-mode branch, and every
	// permission prompt — so a typo (e.g. --timer 5x) fails fast with exit 1 instead
	// of after the user has already granted Accessibility. timerDur == 0 disarms the
	// timer; armTimer (full path Step 18 / runCaffeinateOnly) no-ops on it. The
	// stderr template names --timer as the source, mirroring the invalid --style
	// branch above.
	timerDur, err := parseTimer(*fl.timer)
	if err != nil {
		_, _ = fmt.Fprintf(errW, "dndmode: invalid --timer %q: %v.\n", *fl.timer, err)
		return exitConfigErr
	}

	// --- Step 5b.3: Resolve + validate the activation combination (--watch) ---
	// Resolved HERE, beside the timer and for the identical reason: a typo in
	// activate_hotkey, a combination with no modifier, or one that collides
	// with the unlock code must fail with exit 1 while the user is still at the
	// terminal — not after an unbounded WaitForGrants has walked them through a
	// System Settings dialog for a run that was never going to start.
	//
	// Only RESOLUTION happens this early. Registering with Carbon waits until
	// the watch branch at the bottom of run(), because a registration is a
	// system-wide claim on the combination and holding one through the
	// permission steps would take it away from other applications for a run
	// that may yet exit.
	//
	// Skipped entirely without --watch: activate_hotkey is meaningless to a
	// one-shot session, and a config carrying a broken one must not stop a
	// plain `dndmode` from locking.
	var activateSpec hotkey.Spec
	if *fl.watch {
		activateSpec, err = config.ResolveActivateHotkey(&cfg, unlockVerifier)
		if err != nil {
			_, _ = fmt.Fprintf(errW, "dndmode: %v. Fix %s.\n", err, cfgPath)
			return exitConfigErr
		}
		// overlay_style none locks nothing, so a --watch that waits to raise
		// it would wait to do nothing — and, before this check, would have
		// taken the Step 8a caffeinate-only branch in the background with no
		// hotkey and no way to become ready, leaving the launcher hanging.
		// Refused here, next to the other --watch resolution failures, while
		// the user is still at the terminal.
		if overlayStyle == config.OverlayStyleNone {
			if styleSource == "flag" {
				_, _ = fmt.Fprintln(errW, "dndmode: --watch cannot be combined with --style none: awake-only mode has nothing to lock on a keypress.")
			} else {
				_, _ = fmt.Fprintf(errW, "dndmode: --watch cannot be used with overlay_style none: awake-only mode has nothing to lock on a keypress. Change overlay_style in %s or pass --style.\n", cfgPath)
			}
			return exitConfigErr
		}
	}

	// --- Step 6: Print banner (stdout-only) ---
	if created {
		_, _ = fmt.Fprintf(outW, "dndmode: created default config at %s\n", cfgPath)
	}
	// The banner confirms only THAT a code was resolved and which key it came
	// from — never its value and never its length. With overlay_style glass the
	// terminal stays visible while input is locked, and stdout lands in
	// scrollback / tmux besides; the package convention is explicit that the
	// length of the secret is part of the secret, because knowing it collapses
	// a brute force from "every length 1..32" to one fixed width. Printing
	// either here would contradict the reveal-nothing stance stated on
	// gatedWriter.
	_, _ = fmt.Fprintf(outW, "dndmode: config=%s unlock_code=ok (source=%s) overlay_style=%s (%s)\n",
		cfgPath, unlockSource, overlayStyle, styleSource)
	// Both advisories below ride the same gatedWriter as the banner, so they
	// only ever reach a terminal the operator explicitly un-silenced. Neither
	// names a step nor the code's length.
	if unlockSource == config.UnlockSourceHotkey {
		_, _ = fmt.Fprintf(outW,
			"dndmode: the 'hotkey' config key is deprecated — rename it to 'unlock_code' (the same value is a 1-step code).\n")
	}
	if unlockWeak {
		// Phrased against the public WeakUnlockSteps threshold rather than the
		// actual length: the threshold is already documented in the README and
		// the config template, so naming it reveals nothing the reader could
		// not look up, while "%d steps" would hand out the exact width.
		//
		// The flag comes from Step 5b rather than from a second
		// config.IsWeakUnlockCode call here, because the steps it judges are
		// gone by now — see the note on unlockVerifier. For an unlock_hash
		// source it is identically false: a stored digest keeps no length, so
		// this warning is one the hashed form can never emit.
		_, _ = fmt.Fprintf(outW,
			"dndmode: warning — the unlock code is short; %d steps or more is strongly recommended (every keypress is a fresh match attempt).\n",
			config.WeakUnlockSteps)
	}
	switch overlayStyle {
	case config.OverlayStyleGlass:
		_, _ = fmt.Fprintf(outW, "dndmode: glass_blur=%g\n", glassBlur)
	case config.OverlayStyleTerminal:
		_, _ = fmt.Fprintf(outW, "dndmode: terminal_language=%s\n", terminalLanguage)
	}
	if timerDur > 0 {
		_, _ = fmt.Fprintf(outW, "dndmode: timer=%s — auto-disable after this long\n", timerDur)
	}

	// --- Step 3 (Phase 3): signal-driven ctx ---
	// signal.NotifyContext converts SIGINT/SIGTERM/SIGHUP into ctx cancellation.
	// stop() unregisters the signal handlers — and it is the ONLY thing allowed
	// to, which is why the shutdown request threaded through the rest of run()
	// is `cancel` (the plain parent cancel) and never `stop`. Its deferred call
	// lives at the top of run() so it runs AFTER the cleanup chain, not before.
	//
	// The distinction is load-bearing, not cosmetic. stop() both cancels AND
	// calls signal.Stop, so handing it to the supervisor as the Stopper would
	// tear down the LAST SIGINT registration the instant shutdown begins:
	// supervisor.run drops its own registration on return (defer signal.Stop),
	// and a second Ctrl-C — the reflex when a program looks slow to quit —
	// would then hit the DEFAULT disposition and kill the process mid-cleanup,
	// with Focus still on, audio still muted and runtime.json still on disk
	// naming a live PID. Keeping the NotifyContext registration alive until
	// run() returns makes that second signal a no-op instead
	// (TestAcceptance_DoubleSIGINT_NoOp pins it).
	//
	// stopper wraps this cancel func.
	// supervisor.go retains its own signal.Notify(sigCh, ...) — double subscription is intentional:
	// Go runtime broadcasts signals to all registered channels; cancel is idempotent;
	// supervisor's fireStop is sync.Once-guarded (P1).
	// See <signal_subscription_rationale> for full rationale.
	rootCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ctx, stop := signal.NotifyContext(rootCtx, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	stopSignals = stop // deferred at the top of run() — see the comment there

	// --- Step 8 (Phase 3): Platform check (exit 2) ---
	ver := permissions.CurrentOSVersion()
	if err := permissions.CheckPlatform(permissions.CurrentArch(), ver); err != nil {
		switch {
		case errors.Is(err, permissions.ErrNonArm64):
			_, _ = fmt.Fprintf(errW,
				"dndmode: requires macOS on Apple Silicon (arm64), got %s/%s.\n",
				runtime.GOOS, runtime.GOARCH)
		case errors.Is(err, permissions.ErrMacOSBelow14):
			_, _ = fmt.Fprintf(errW,
				"dndmode: requires macOS 14 (Sonoma) or newer, got %d.%d.\n",
				ver.Major, ver.Minor)
		default:
			_, _ = fmt.Fprintf(errW, "dndmode: platform check failed: %v. Re-run on macOS 14+ Apple Silicon.\n", err)
		}
		return exitPlatformErr
	}

	// --- Step 5d: refuse to start a second watch process ---
	// The record is the only handle --status / --kill have on the background
	// process, and a second one would overwrite it and leave the first
	// unreachable — still holding the combination, so the second would fail
	// at Carbon registration anyway, but with a message that blames Raycast.
	// Checked here, after the platform check (a wrong-arch host still gets
	// exit 2 first) and BEFORE WaitForGrants, so a duplicate --watch never
	// puts up a permission prompt for a run that was never going to start.
	// Re-checked under the publish lock when the record is written
	// (becomeWatchDaemon), which is what closes the window between two
	// --watch started together.
	//
	// An unreadable record is inconclusive and NOT fatal here: the Carbon
	// registration refuses on its own if a real watch process holds the
	// combination. Ungated stderr for the refusal, like every other line of
	// watch-mode lifecycle output.
	watchMgr := watchpkg.NewManager(filepath.Join(home, watchRecordRelPath), log)
	if *fl.watch {
		if st, werr := watchpkg.Inspect(watchMgr, watchpkg.NewKernProber()); werr != nil {
			log.Warn("watch pre-check inconclusive", slog.Any("err", werr))
		} else if st.Running {
			_, _ = fmt.Fprintf(os.Stderr,
				"dndmode: already watching (PID %d). Run `dndmode --kill` to stop it first, or `dndmode --status` to see it.\n",
				st.Record.PID)
			return exitConcurrentInstance
		} else if st.Stale {
			log.Debug("stale watch record will be replaced", slog.Int("pid", st.Record.PID))
		}
	}

	// --- Step 8a (overlay_style=none): caffeinate-only fast path ---
	// "none" is not a look — it short-circuits the entire locking pipeline. We
	// branch here, AFTER the platform check (so a wrong-arch / pre-Sonoma host
	// still surfaces exit 2) but BEFORE every permission / Shortcuts / IOKit
	// step: none mode needs NO Accessibility grant, NO dndmode-on/off Shortcuts,
	// NO IOPMAssertion, NO overlay window, NO event tap. It only holds
	// caffeinate. The deferred rs.Cleanup + top-level recover (registered at the
	// top of run) still apply, so the caffeinate child is torn down and the
	// stdout cleanup banner still prints on exit.
	if overlayStyle == config.OverlayStyleNone {
		return runCaffeinateOnly(ctx, cancel, cfg.AllowDisplaySleep, timerDur, rs, log, outW, errW)
	}

	// --- Step 8b: resolve effective mute / focus (flag overrides config) ---
	// Resolved AFTER the none-mode branch on purpose: caffeinate-only mode never
	// touches audio or Focus (the user may still be at the machine), so its flag
	// values are irrelevant and must not gate the fast path. Both follow the
	// --style precedence: a non-empty flag WINS over YAML, empty falls back to
	// config (config.NormalizeMute applies the nil⇒true rule on the YAML side).
	// Junk flag values exit 1 (exitConfigErr) with a source-naming stderr line,
	// exactly like an invalid --style.
	effectiveMute, err := resolveBoolFlag(*fl.mute, config.NormalizeMute(cfg.Mute))
	if err != nil {
		_, _ = fmt.Fprintf(errW, "dndmode: invalid --mute %q: %v.\n", *fl.mute, err)
		return exitConfigErr
	}
	effectiveFocus, err := resolveBoolFlag(*fl.focus, cfg.Focus)
	if err != nil {
		_, _ = fmt.Fprintf(errW, "dndmode: invalid --focus %q: %v.\n", *fl.focus, err)
		return exitConfigErr
	}

	// --- Step 5c (Phase 6): single-instance enforcement ---
	// Cold-start check: bail fast if another live dndmode instance owns
	// runtime.json — AFTER platform check (Step 8 surfaces ErrNonArm64 /
	// ErrMacOSBelow14 with exit 2 first), BEFORE TCC prompts / IOKit
	// acquires. Distinct from Step 10.5 RecoverFromCrash (which handles
	// dead-PID resource release + sentinel-error dispatch); is the
	// LIVE-peer fail-fast gate returning a plain (alive bool, pid int, err
	// error) triple — no errors.Is sentinel dispatch (per the design notes
	// the design notes deviation).
	//
	// The Manager and LiveChecker constructed here are reused at Steps 10.5
	// 11 + 12 + 13.3 (single-instance discipline applies to all
	// seam constructors, not just runtimeMgr — Phase 5 promise made
	// general across powerassert.LiveChecker too).
	runtimeMgr := runtimepkg.NewManager(filepath.Join(home, runtimeRelPath), log)
	liveChecker := powerassert.NewKernLiveChecker()
	if alive, peerPID, err := runtimepkg.IsLiveInstance(runtimeMgr, liveChecker, log); err != nil {
		// Read failure (corrupted file, permission denied) — not fatal here.
		// Step 10.5 RecoverFromCrash will surface persistent IO/permission
		// errors via ErrFileDeletePersistent → exit 7. stays
		// warn-not-fatal because corrupted state is recovery's domain.
		log.Warn("pre-check inconclusive", slog.Any("err", err))
	} else if alive {
		_, _ = fmt.Fprintf(errW,
			"dndmode: another instance is already active (PID=%d). Send SIGTERM or wait for its exit, then re-run.\n",
			peerPID)
		return exitConcurrentInstance
	} else if peerPID > 0 {
		// dead-PID branch — runtime.json exists but snap.PID is dead.
		// returns this triple so the caller can log debug context
		// (per livecheck.go docstring "caller can log debug context but takes
		// no action itself"). Step 10.5 RecoverFromCrash owns the cleanup;
		// this log line lets an operator chasing "why did recovery fire"
		// trace the pre-observation.
		log.Debug("prior runtime.json with dead PID; recovery will clean it up", slog.Int("pid", peerPID))
	}

	// --- Step 9 (Phase 3): WaitForGrants ---
	// Indefinite polling — only ctx.Done() (SIGINT/SIGTERM/SIGHUP) prunes.
	// one-shot prompt Settings deep-link per missing permission at
	// entry; cycle interval 500ms per.
	promptFn := func() { permissions.PromptAccessibility() }
	chk := permissions.NewCgoChecker()
	link := permissions.NewDeepLinker()
	// Gate the permission-wait status like every other banner: the real os.Stdout
	// only when debug is on (so NewStatusWriter's *os.File TTY detection still
	// gives the \r-repaint UX), io.Discard otherwise so a waiting run stays fully
	// silent. Passing the gatedWriter here instead would defeat TTY detection.
	var statusOut = io.Discard
	if debugOn {
		statusOut = os.Stdout
	}
	statusW := permissions.NewStatusWriter(statusOut)
	if err := permissions.WaitForGrants(ctx, chk, link, statusW, promptFn, log, 500*time.Millisecond); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			_, _ = fmt.Fprintln(errW, "dndmode: aborted while waiting for permissions.")
			return exitPermissionDenied
		}
		_, _ = fmt.Fprintf(errW, "dndmode: wait for grants failed: %v. Check Console.app for TCC daemon errors and re-run.\n", err)
		return exitPlatformErr
	}

	// --- Step 9.5 (Phase 5..): Shortcuts presence check ---
	// Single source of truth for the runner — reused at Step 10.5
	// (RecoverFromCrash) and Step 13.7 (Activate). exec.CommandContext
	// inside the runner binds the subprocess to ctx so SIGINT during
	// any of these calls auto-kills the shortcuts CLI child.
	// Focus is now OPT-IN (effectiveFocus): the Shortcuts presence gate (and its
	// exit-6 branch) runs ONLY when the user enabled focus. With focus disabled
	// — the new default — dndmode never shells out to /usr/bin/shortcuts, so a
	// host without the dndmode-on/off Shortcuts no longer blocks startup.
	runner := focus.NewExecRunner()
	if effectiveFocus {
		if err := focus.CheckShortcuts(ctx, runner); err != nil {
			if errors.Is(err, focus.ErrShortcutsMissing) {
				_, _ = fmt.Fprintln(errW,
					"dndmode: required Shortcuts not found (need: dndmode-on, dndmode-off).\n\n"+
						"To create them:\n"+
						"  1. Open the Shortcuts app (⌘+Space → \"Shortcuts\").\n"+
						"  2. New Shortcut → search \"Set Focus\" → drag in.\n"+
						"  3. Set: Turn Do Not Disturb On Until Turned Off.\n"+
						"  4. Save as: dndmode-on\n"+
						"  5. Repeat steps 2-4 with \"Turn Do Not Disturb Off\", save as: dndmode-off\n\n"+
						"Then re-run dndmode.")
				return exitFocusSetup
			}
			_, _ = fmt.Fprintf(errW, "dndmode: shortcuts check failed: %v. Inspect /usr/bin/shortcuts availability and re-run.\n", err)
			return exitPlatformErr
		}
	}

	// --- Step 10 (Phase 3): SecureEventInput check (exit 4) ---
	if permissions.IsSecureEventInputActive() {
		_, _ = fmt.Fprintln(errW,
			"dndmode: Secure Event Input is active (typically Terminal sudo prompt, password fields, or 1Password). Close those, then re-run.")
		return exitSecureInputConflict
	}

	// --- Step 10.5 (Phase 5..): Crash recovery from runtime.json ---
	// Reads ~/.config/dndmode/runtime.json (if present), validates liveness
	// via POSIX kill(pid, 0) (same seam as Phase 3 NewKernLiveChecker), and
	// on dead PID explicitly releases the stored assertion_id (precise —
	// not heuristic). BEFORE powerassert.CleanupOrphans so the
	// explicit-id path wins; CleanupOrphans remains as fallback for crashes
	// BEFORE Manager.Write fired (window between Step 13 and Step 13.3).
	// (runtimeMgr and liveChecker were constructed at Step 5c — reused here
	// per Phase 5 single-instance discipline; extends this to
	// powerassert.LiveChecker.)
	//
	// Under the publish lock, and under it for the whole call: recovery reads
	// the snapshot, acts on it for as long as two 5s subprocesses take, and
	// then deletes the file at that path — which by then can be a peer's newly
	// published runtime.json rather than the stale one it read. See
	// withPublishLock for the full sequence; the short version is that a
	// delete landing there makes a LIVE session invisible to the peer re-check
	// at Step 13.3 and to --set-password's probe, which is the failure the lock
	// exists to prevent. The lock is dropped before this block returns, so the
	// second acquire at Step 13.3 cannot contend with this one.
	if err := withPublishLock(filepath.Dir(runtimeMgr.Path()), func() error {
		return runtimepkg.RecoverFromCrash(ctx, runtimeMgr,
			powerassert.NewCgoReleaser(),
			runner,
			audiomute.NewExecRunner(),
			liveChecker,
			log,
		)
	}); err != nil {
		// Nothing to Disown on any branch here: rs.Push(runtimeMgr) is still a
		// step away (Step 12), so the cleanup stack cannot reach the file.
		if errors.Is(err, errPublishLockBusy) {
			// Same two holders as at Step 13.3, and the same answer — refuse
			// before anything is acquired rather than recover against a file
			// someone else is about to replace.
			_, _ = fmt.Fprintln(errW,
				"dndmode: another dndmode is publishing its state, or a --set-password is setting a new unlock code. Wait for it to finish, then re-run.")
			return exitConcurrentInstance
		}
		if errors.Is(err, errPublishLockUnusable) {
			// exit 7 to match what the publish section and --set-password
			// return for the same broken lock; the sentence names the
			// directory because that is the thing to fix.
			_, _ = fmt.Fprintf(errW,
				"dndmode: cannot claim the publish lock, so crash recovery cannot be serialized against a concurrent dndmode or --set-password: %v.\n"+
					"Check that %s is writable, then re-run.\n",
				err, filepath.Dir(runtimeMgr.Path()))
			return exitRuntimeJSON
		}
		if errors.Is(err, runtimepkg.ErrConcurrentInstance) {
			_, _ = fmt.Fprintf(errW,
				"dndmode: %v. Send SIGTERM or wait for its exit, then re-run.\n", err)
			return exitConcurrentInstance
		}
		if errors.Is(err, runtimepkg.ErrFileDeletePersistent) {
			//: concrete user action — `rm -f <path>`
			// instead of the vague "Fix permissions and re-run". The
			// user-facing template names the absolute path twice on
			// purpose: once in the diagnostic, once in the rm command,
			// so copy-paste from terminal selection is unambiguous.
			_, _ = fmt.Fprintf(errW,
				"dndmode: cannot delete stale runtime file (%s): %v.\n"+
					"Run: rm -f %s\n"+
					"Then re-run dndmode.\n",
				runtimeMgr.Path(), err, runtimeMgr.Path())
			return exitRuntimeJSON
		}
		_, _ = fmt.Fprintf(errW, "dndmode: crash recovery failed: %v\n", err)
		return exitPlatformErr
	}

	// --- Step 11 (Phase 3): Orphan IOPMAssertion cleanup ---
	// errors.Is(err, ErrConcurrentInstance) → live-PID match (another dndmode
	// already holds the awake-lock) → exit 5; short-circuit: do NOT
	// release while uncertain. Enumerate-failure (non-ErrConcurrentInstance)
	// → exit 2 (IOKit fundamental). Release-failure is handled inside
	// CleanupOrphans (warn+continue, never propagated as a return value).
	if err := powerassert.CleanupOrphans(
		powerassert.NewCgoEnumerator(),
		powerassert.NewCgoReleaser(),
		liveChecker,
		log,
	); err != nil {
		if errors.Is(err, powerassert.ErrConcurrentInstance) {
			_, _ = fmt.Fprintf(errW,
				"dndmode: %v. Send SIGTERM or wait for its exit, then re-run.\n", err)
			return exitConcurrentInstance
		}
		_, _ = fmt.Fprintf(errW, "dndmode: orphan cleanup failed: %v. Inspect 'pmset -g assertions' for stuck entries and re-run.\n", err)
		return exitPlatformErr
	}

	// --- Session boundary (watch mode) ---------------------------------------
	// Everything from Step 12 down is ONE session: the resources a shielded
	// stretch acquires and releases. Above it sits the shell — flags, config,
	// platform and permission checks, crash recovery — which happens once per
	// process no matter how many sessions follow.
	//
	// The split exists because --watch runs this repeatedly. ctx, cancel and rs
	// are PARAMETERS that deliberately shadow the shell's identically-named
	// variables, which is what lets the body below stay byte-for-byte what it
	// was as straight-line code while its lifetime becomes per-session:
	//
	//   - one-shot mode passes the root ctx and the shell's own rs, so the
	//     behaviour is exactly what it always was;
	//   - watch mode passes a per-session child ctx and a FRESH rs, because
	//     RestoreState.Cleanup is sync.Once-guarded and a reused one would
	//     silently decline to release the second session's resources.
	//
	// The same reasoning applies to the supervisor built inside: it is
	// sync.Once-guarded too, so it is constructed per session rather than
	// hoisted into the shell.
	runSession := func(ctx context.Context, cancel context.CancelFunc, rs *state.RestoreState, ownsRunLoop bool) int {
		// --- Step 12 (Phase 5 replaces P3 mock-runtime-file with real Manager) ---
		// Pushed BEFORE Manager.Write so Release is idempotent for the failure
		// window: if powerassert.Acquire (Step 13) fails, the deferred Cleanup
		// fires Release on a file that was never written — os.Remove on
		// ErrNotExist returns nil. runtimeMgr was constructed at Step 5c.
		//
		// "A file that was never written" is only ONE of the two things that path
		// can find, though, and the other one is not ours to delete: a peer that
		// started while this process sat in WaitForGrants can have published its own
		// runtime.json at that exact path. So every return between here and the
		// successful Write calls runtimeMgr.Disown() first — see Manager.Disown for
		// why deleting the peer's file is worse than leaving a stale one.
		rs.Push(runtimeMgr)

		// --- Step 13 (Phase 3): Acquire IOPMAssertion ---
		// Push immediately after successful create per P1 push-after-create
		// discipline. The real Assertion replaces the Phase 2 assertion-slot
		// mock placeholder in unwind — released 3rd, between controller
		// и runtime-mock. After Phase 3 the third releaser logs as
		// `releaser=dndmode active` (per Assertion.Name() == "dndmode active").
		// The assertion TYPE is selected from cfg.AllowDisplaySleep (inverted
		// polarity): default false → PreventUserIdleDisplaySleep (display kept
		// awake); true → legacy PreventUserIdleSystemSleep (display may idle-off).
		assertion, err := powerassert.Acquire("dndmode active", cfg.AllowDisplaySleep, log)
		if err != nil {
			// Same rule as every refusal in the publish section below: this process
			// has not written runtime.json, so a file at that path was published by
			// a peer that started while we waited for grants, and the deferred
			// Cleanup must not delete it.
			runtimeMgr.Disown()
			_, _ = fmt.Fprintf(errW, "dndmode: acquire awake-lock failed: %v. Check IOKit availability and re-run.\n", err)
			return exitPlatformErr
		}
		rs.Push(assertion) // released 3rd in LIFO (between controller и runtime-mock)

		// --- Step 13.3 (Phase 5): Resolve prior mute state, then write runtime.json ---
		// When effectiveMute, query the CURRENT system-audio mute state BEFORE
		// building the Snapshot literal — the recorded prior_muted must reflect the
		// state from before we touch audio (Step 13.7). On a GetMuted error: warn +
		// skip the whole mute step (priorMuted stays nil). NEVER mute without a
		// recorded prior state, otherwise exit could leave the user's audio muted
		// forever. priorMuted == nil ⇒ audio is never touched at Step 13.7.
		muteRunner := audiomute.NewExecRunner()
		var priorMuted *bool
		if effectiveMute {
			if got, gerr := muteRunner.GetMuted(ctx); gerr != nil {
				log.Warn("query system mute state failed; skipping audio mute", slog.Any("err", gerr))
			} else {
				priorMuted = &got
			}
		}

		// Publishing runtime.json is what makes this process visible to a
		// concurrent --set-password: its peer probe reads that file and nothing
		// else. So the re-check for a live peer, the check that the config is still
		// the one Step 5b resolved and the write that announces us have to be one
		// indivisible section, taken under the same lock --set-password holds
		// across its own probe-and-save. Hold it for exactly those three steps —
		// two reads and a rename — and no longer: a capture that has to wait on
		// this lock would be waiting on us for no reason.
		//
		// A lock that cannot be taken at all is FATAL here, and the tempting
		// argument for starting anyway does not survive the arithmetic. That
		// argument runs: the shield coming up is this program's entire purpose, so
		// a rare coordination failure must not be traded for a common total one.
		// But every way this open-or-flock can fail short of "someone else holds
		// it" — unwritable directory, read-only or full filesystem, a config dir
		// that vanished mid-startup — is a way the runtimeMgr.Write a few lines
		// down is about to fail too, with exit 2. Starting without the lock
		// therefore rescues almost no run that would otherwise have worked; what it
		// does is remove the one thing that makes the handoff to --set-password
		// atomic. A session that publishes without holding the lock can land
		// between that command's last probe and its rename, and then the shield
		// answers to the PREVIOUS secret while config.yml names the new one and the
		// operator who set it has been told it took. Refusing here is recoverable
		// and the sentence names the directory to fix; that outcome is not
		// recoverable from the keyboard.
		releaseLock, lockErr := acquirePublishLock(filepath.Dir(runtimeMgr.Path()))
		switch {
		case lockErr == nil:
			// Released explicitly at the end of the section rather than by a defer:
			// a defer here would run when run() returns, i.e. when the session
			// ENDS, and a lock held for the whole shielded stretch would make every
			// --set-password wait out the bounded retry before refusing — with the
			// wrong sentence, since by then the honest answer is the live-peer one.
			// Every path out of the section below releases it first.
			defer releaseLock() // belt and braces: the explicit calls run first, and release is idempotent
		case errors.Is(lockErr, errPublishLockBusy):
			// Held for longer than the bounded wait. Two holders are possible and
			// only one of them is a rename away from done: another starting session
			// (wedged, if it is still holding after two seconds) or a
			// --set-password, which holds the lock across its whole capture and so
			// legitimately outlasts any wait worth making a user sit through.
			// Refusing is right in both cases — the second one owns the keyboard
			// through a tap that would sit in front of ours anyway — and the
			// sentence below names both.
			//
			// Disown for the same positional reason as every other exit from this
			// section: this process has not written runtime.json, so a file at that
			// path is the lock holder's — and the holder that made us wait out the
			// whole bounded retry is exactly the one that may already have renamed
			// its snapshot into place and not yet released. Deleting it on the way
			// out would leave that live session invisible to every probe.
			runtimeMgr.Disown()
			_, _ = fmt.Fprintln(errW,
				"dndmode: another dndmode is publishing its state, or a --set-password is setting a new unlock code. Wait for it to finish, then re-run.")
			return exitConcurrentInstance
		default:
			// Not busy — broken. Separate sentence from the busy branch because the
			// user action is different: that one is "wait", this one names the
			// directory whose lock file could not be opened or locked. exit 7
			// (exitRuntimeJSON) matches what --set-password returns for the same
			// failure, so the two halves of the coordination report it alike.
			//
			// Disown for the same reason as the busy branch above — with one more:
			// this branch never held the lock at all, so it has no claim whatsoever
			// on what is at that path, and a peer that DID hold it may have
			// published while we were failing to open the lock file.
			runtimeMgr.Disown()
			_, _ = fmt.Fprintf(errW,
				"dndmode: cannot claim the publish lock, so a concurrent dndmode or --set-password cannot be ruled out: %v.\n"+
					"Check that %s is writable, then re-run.\n",
				lockErr, filepath.Dir(runtimeMgr.Path()))
			return exitRuntimeJSON
		}

		// The peer Step 5c ruled out may have appeared since. That check ran before
		// an unbounded WaitForGrants, and two sessions started together BOTH pass
		// it — neither has written runtime.json yet, so neither can see the other.
		// The lock serializes them here, but serializing is only half of it: without
		// this read the second one overwrites the first one's file and installs its
		// own tap beside it, and whichever exits first deletes the shared file,
		// leaving the survivor shielding the machine and invisible to every probe
		// that looks there — --set-password's included, which would then capture a
		// new code beside a session that keeps answering only to the old one.
		//
		// Only a LIVE peer refuses. A dead PID or an unreadable file is deliberately
		// not fatal: Step 10.5 recovery already removed anything stale, so what can
		// be left is a peer that published and died inside this window (its file is
		// ours to replace, and its assertion is CleanupOrphans' problem) or a
		// corrupt file, which Step 5c also only warns about — and on that one
		// --set-password fails closed from its own side anyway.
		if alive, peerPID, perr := runtimepkg.IsLiveInstance(runtimeMgr, liveChecker, log); perr != nil {
			log.Warn("peer re-check inconclusive", slog.Any("err", perr))
		} else if alive {
			// Disown before the return: the file on disk is the PEER's, and the
			// deferred rs.Cleanup would otherwise delete it and produce exactly the
			// invisible-live-session this branch exists to prevent.
			runtimeMgr.Disown()
			releaseLock()
			_, _ = fmt.Fprintf(errW,
				"dndmode: another instance is already active (PID=%d). Send SIGTERM or wait for its exit, then re-run.\n",
				peerPID)
			return exitConcurrentInstance
		}

		// The file may have been rewritten while this process sat in WaitForGrants
		// or recovery. unlockVerifier is already resolved and cannot be re-derived
		// without applying the precedence table a second time, so the answer to a
		// changed config is to refuse rather than to adapt: starting would raise a
		// shield that answers to the PREVIOUS secret while config.yml names the new
		// one, and the operator who just ran --set-password has been told it took.
		// Re-running picks up the new file and costs a few seconds; the other
		// outcome costs however long it takes to remember the old code.
		if configFingerprint(cfgPath) != cfgFingerprint {
			// Same reason as the peer branch above: this process has not written
			// runtime.json, so anything at that path belongs to someone else.
			runtimeMgr.Disown()
			releaseLock()
			_, _ = fmt.Fprintf(errW,
				"dndmode: %s changed while dndmode was starting, so the unlock code loaded at startup may no longer be the one in the file. Nothing was locked — re-run.\n",
				cfgPath)
			return exitConfigErr
		}

		// Atomic temp+rename. Records pid + UTC start time + nil PriorFocus
		// (v1 never restores prior Focus) + the *real* assertion id
		// from Step 13 for crash recovery + prior_muted for audio restore.
		if err := runtimeMgr.Write(runtimepkg.Snapshot{
			PID:          os.Getpid(),
			StartedAt:    time.Now().UTC(),
			PriorFocus:   nil,
			AssertionID:  assertion.ID(),
			PriorMuted:   priorMuted,
			FocusEnabled: &effectiveFocus,
		}); err != nil {
			// The rename did not land, so the path still holds whatever was there
			// before — never this process's snapshot. Disown for the same reason as
			// the two branches above.
			runtimeMgr.Disown()
			releaseLock()
			_, _ = fmt.Fprintf(errW, "dndmode: write runtime.json failed: %v. Inspect %s and re-run.\n", err, runtimeMgr.Path())
			return exitPlatformErr
		}
		// End of the section. From here on this process is discoverable through
		// runtime.json, which is the handoff the lock existed to make atomic: a
		// --set-password that arrives now reads a live PID and refuses on its own.
		releaseLock()

		// --- Step 13.7 (Phase 5): Focus (opt-in) + audio mute lifecycle ---
		// Focus is opt-in (effectiveFocus). When enabled, Activate is best-effort
		//: on failure log a warning, do NOT block startup. Push the
		// Releaser regardless: deactivate must still run on Cleanup even if Activate
		// failed (idempotent two-layer guard; Run("dndmode-off") on an already-off
		// Focus is a no-op).
		if effectiveFocus {
			if err := focus.Activate(ctx, runner); err != nil {
				log.Warn("focus activate failed", slog.Any("err", err))
			}
			rs.Push(focus.NewReleaser(runner, log))
		}

		// Audio mute (best-effort): only when a prior state was recorded above
		// (priorMuted != nil). Push the Releaser REGARDLESS of SetMuted's outcome,
		// mirroring the focus releaser above (which is pushed even when Activate
		// fails): SetMuted can apply the mute and STILL return an error — ctx
		// cancelled right after osascript changed the volume, or a non-zero exit
		// after a partial effect. If we skipped the push on error, that leaked mute
		// would survive forever (normal Cleanup deletes runtime.json, so crash
		// recovery never sees it either). The Releaser is idempotent and its
		// priorMuted gate makes SetMuted(false) a no-op when audio was genuinely
		// left unmuted, so pushing after a real failure costs at most one harmless
		// unmute on Cleanup. Pushed AFTER the focus push so the LIFO unwind releases
		// audiomute BEFORE focus — both are independent best-effort silencing steps;
		// what matters is both unwind before the assertion (slot #3) and
		// runtime-file (slot #5).
		if priorMuted != nil {
			if err := muteRunner.SetMuted(ctx, true); err != nil {
				log.Warn("system audio mute failed", slog.Any("err", err))
			}
			rs.Push(audiomute.NewReleaser(muteRunner, *priorMuted, log))
		}

		// --- Step 14 (Phase 3): cocoa.Init — moved DOWN after permission checks ---
		// Rationale: TCC permission is binary-identity bound, not
		// process-state bound; if permission checks fail we exit BEFORE NSApp
		// setup — cleaner observability (ps / pmset). Also: assertion acquired
		// above is the cheapest resource — fail fast on IOKit errors before any
		// AppKit objects exist.
		// Main-threaded for the same reason Step 15 below is. In watch mode the
		// shell has already run this, so sync.Once makes it a no-op and the
		// thread would not matter — but relying on "somebody else already did
		// it" to satisfy an AppKit invariant is exactly how Step 15 came to
		// crash. Cheap, idempotent, inline on the one-shot path.
		var initErr error
		dispatchMainSync(func() { initErr = cocoa.Init(log) })
		if err := initErr; err != nil {
			_, _ = fmt.Fprintf(errW, "dndmode: cocoa init failed: %v. Check Console.app for AppKit asserts and re-run.\n", err)
			return exitPlatformErr
		}

		// --- Step 15 (Phase 3): Controller + per-screen overlay windows (P2) ---
		// Routed through the main thread, ALWAYS. NSWindow may only be
		// instantiated there, and AppKit does not return an error when it is
		// not — it raises NSInternalInconsistencyException and takes the
		// process down.
		//
		// As straight-line code this was implicitly satisfied: run() executes
		// on the main goroutine, which internal/runtimepin locks to thread 0.
		// Watch mode broke that silently, because the identical statement now
		// runs on a session goroutine — the body did not change, the thread it
		// runs on did.
		//
		// dispatchMainSync is a no-op detour for the one-shot path:
		// cocoa.DispatchMain runs fn INLINE when the caller is already on the
		// main thread, so that path keeps its exact previous behaviour,
		// including running before [NSApp run] has started.
		controller := cocoa.NewController(overlayStyle, glassBlur, terminalLanguage, log)
		var createErr error
		dispatchMainSync(func() { createErr = controller.CreateWindowsForAllScreens() })
		if err := createErr; err != nil {
			// A display was present but its window could not be built — a real
			// fault. Zero displays is NOT this branch; it returns nil (headless).
			_, _ = fmt.Fprintf(errW, "dndmode: create overlay windows failed: %v. Reconnect displays and re-run.\n", err)
			return exitPlatformErr
		}
		// Headless start (lid closed without an external monitor, or every display
		// asleep): nothing to draw on yet, so say so instead of pretending a shield
		// is up. The lock itself is real — the tap below blocks the keyboard and
		// trackpad, and the unlock code works blind — and the shield paints itself
		// as soon as a display comes back.
		if controller.WindowCount() == 0 {
			_, _ = fmt.Fprintln(errW,
				"dndmode: no display attached (lid closed without external monitor?). "+
					"Input is locked anyway; the overlay appears when a display returns.")
		}
		rs.Push(controller) // released 2nd in LIFO (Name == "windows")

		// --- Step 16 (Phase 4 supervisor; swapped before eventtap) ---
		// supervisor is created BEFORE eventtap.InstallAll (the original Phase 3
		// Step 16) because InstallAll requires `sup.ExitTrigger()` — the same
		// sink channel that both the matched-key poller and the
		// watchdog threshold-hit poller write to on an unlock-code/dead-tap
		// event. Original Step 17 thus runs as the new Step 16, and eventtap
		// follows as the new Step 17. Push order onto rs remains LIFO
		// compatible: controller (windows) pushed at Step 15, eventtap (tap)
		// pushed at Step 17 — tap is released FIRST in the LIFO unwind, then
		// windows, then assertion ("dndmode active"), then focus, then runtime.
		//
		// stopper.cancel is the Step 3 rootCtx cancel — deliberately NOT the
		// signal.NotifyContext stop func. Handing `stop` here would unregister
		// the last SIGINT handler the instant shutdown begins, so a second
		// Ctrl-C would kill the process mid-cleanup; see the Step 3 rationale.
		// supervisor.Start drives a goroutine that listens to its own signal.Notify
		// channel and to ctx.Done — both paths converge on cancel; see Step 3
		// rationale comment for why this double subscription is safe.
		stopper := &cancelStopper{cancel: cancel}
		sup := supervisor.New(log, stopper)
		sup.Start(ctx)

		// --- Step 17 (Phase 4 eventtap composite; replaces P3 mock-tap) ---
		// InstallAll wires three subsystems (CGEventTap, dispatch_source_t
		// watchdog, NSWorkspace wake observer) into a single Releaser that
		// releases in safe order: tap-disable + g_observed_tap=NULL
		// (Step 1) → CFRunLoopRemoveSource → CFRelease(source+tap) →
		// watchdog_stop → wake_remove. The atomic-null guard in
		// watchdog_darwin.m / wake_darwin.m closes the window
		// between Step 1 and Step 4-5 (handlers read g_observed_tap first and
		// no-op on NULL) without violating order.
		//
		// `sup.ExitTrigger()` is the sink — matched unlock code OR watchdog
		// threshold-hit both signal exit through it; supervisor then converges
		// on stopper.RequestStop → ctx.cancel → cocoa.RunApp returns →
		// sup.Wait → defer LIFO unwinds.
		//
		// unlockVerifier comes straight from Step 5b — `cfg` is not mutated
		// between there and here, so re-resolving would return an equivalent
		// verifier and its error branch could never fire. The single resolve is
		// also the single place the precedence table is applied, which is the
		// property config.ResolveUnlockCode's doc comment asks callers to
		// preserve; re-resolving to "get the steps back" is specifically what the
		// Verifier return type exists to prevent.
		//
		// The whole secret goes to InstallAll behind the interface: the poller
		// matches every tail of the keystroke ring against it, so a 9-step
		// passphrase, a 1-step legacy combination and a stored salted digest take
		// the identical path. matcher.UserIntentionalMask pre-masking already
		// happened on the construction side, inside config.ResolveUnlockCode.
		tapRel, err := eventtap.InstallAll(unlockVerifier, sup.ExitTrigger(), log)
		if err != nil {
			if errors.Is(err, eventtap.ErrTapInstallFailed) {
				_, _ = fmt.Fprintf(errW,
					"dndmode: install CGEventTap failed: %v.\n"+
						"Likely causes: Accessibility revoked between PreFlight and now (re-grant via System Settings → Privacy & Security → Accessibility), or another app holds SecureEventInput (close sudo / password fields).\n", err)
				return exitPlatformErr
			}
			_, _ = fmt.Fprintf(errW, "dndmode: install eventtap subsystems failed: %v\n", err)
			return exitPlatformErr
		}
		rs.Push(tapRel) // released right after Touch ID in LIFO (Name == "eventtap")

		// --- Step 17.5: Touch ID, a second unlock trigger (touch_id, default on) ---
		// Not a second Verifier: a matched fingerprint makes the same
		// non-blocking send on the same sink the unlock-code poller uses, and the
		// shutdown from there is identical. The unlock code stays mandatory — the
		// ErrEmptyUnlockCode gate above is untouched — because Touch ID can vanish
		// mid-session (lid closed onto an external display, lockout after five
		// wrong fingers) and the code is then the only way out.
		//
		// Pushed AFTER the tap so LIFO releases it FIRST: the in-flight
		// evaluation is cancelled, and its hidden system prompt taken down, while
		// the shield is still up.
		//
		// cfg.TouchID is read here, at session time, on purpose: in --watch
		// runOneWatchSession refreshes it from the file before every activation,
		// so `touch_id: false` takes effect on the next shield. Unavailable right
		// now is not an error — the loop waits for it and logs that once (WARN,
		// debug-gated). There is deliberately no synchronous probe here: it would
		// hold up the timer and the run loop below on a LocalAuthentication round
		// trip.
		if config.NormalizeTouchID(cfg.TouchID) {
			rs.Push(biometric.Start(sup.ExitTrigger(), log)) // released FIRST in LIFO (Name == "touch-id")
		}

		// --- Step 18.0 (Phase 4 — acceptance test hook) ---
		// Production-safe env-var-guarded panic injection. Used ONLY by
		// TestAcceptance_LIFE10_PanicRecover subprocess test. Default OFF
		// переменная не упоминается в README/docs; production пользователи не
		// увидят. При DNDMODE_TEST_PANIC=1 паника выстреливает после всех Push'ей,
		// что позволяет валидировать: (a) top-level recover в run() (
		// mitigation) catch'ит панику; (b) rs.Cleanup() уже отработал к моменту
		// os.Exit (через LIFO unwind defers); (c) exit code = exitInternalErr (8).
		if os.Getenv("DNDMODE_TEST_PANIC") == "1" {
			panic("test panic (DNDMODE_TEST_PANIC=1)")
		}

		// --- Step 17.9: Arm the per-run auto-disable timer (any overlay_style) ---
		// When --timer was given (timerDur > 0), start the countdown NOW — the moment
		// dndmode is fully active — not at launch, so the time the operator spent
		// granting permissions never eats into the deadline. On expiry armTimer cancels
		// ctx (via cancel, NOT the NotifyContext stop — see Step 3), driving the SAME clean
		// shutdown as the unlock code or SIGINT (Step 19's cocoa.RunApp returns nil →
		// sup.Wait → deferred LIFO Cleanup → exit 0). defer disarms it so an EARLY exit
		// (unlock code/signal before expiry) leaves no stray AfterFunc goroutine armed.
		stopTimer := armTimer(timerDur, cancel, log)
		defer stopTimer()

		// --- Step 18 (Phase 3): Active state banner (P2: AFTER controller create) ---
		_, _ = fmt.Fprintln(outW, "dndmode: active. press Ctrl-C.")

		// --- Step 19 (Phase 3): Block on [NSApp run] until ctx-cancel or unexpected exit ---
		// ownsRunLoop is false in watch mode: the shell called cocoa.RunApp once
		// and is still inside it, and RunApp is single-shot per process (a second
		// concurrent call panics by contract). There the session simply waits on
		// the supervisor instead — same trigger sources, same convergence on
		// stopper.RequestStop, just without taking the run loop it does not own.
		if ownsRunLoop {
			if err := cocoa.RunApp(ctx); err != nil {
				// P2: NSApp.run returned without ctx-cancellation (NSException,
				// AppKit assertion, [NSApp terminate:] from delegate, etc.).
				// Request a stop so the supervisor unwinds + Cleanup chain runs.
				stopper.RequestStop("cocoa exit: " + err.Error())
			}
		}

		// Wait for supervisor goroutine to drain.
		sup.Wait()

		// distinguish a watchdog-triggered abnormal shutdown from a
		// normal matched-unlock-code exit. The supervisor exit-trigger channel is
		// shared between the matched-key poller and the watchdog threshold
		// poller — both send a bare struct{}, so the supervisor cannot tell
		// the source from the signal alone. The watchdog flips its internal
		// latch to true BEFORE forwarding through the shared sink (see
		// watchdog_darwin.go), so by the time sup.Wait() returns the latch
		// is durably visible via the eventtap.WatchdogTrippedSinceLastStart()
		// read-only accessor. exitSecureInputConflict (4) is the reused slot
		// per the design notes: an abnormal platform stop. Without this branch,
		// watchdog-killed runs collapsed to exit 0 — operators saw a healthy
		// process and the next LiveChecker found no orphan, masking
		// the silent-disable failure.: replaced direct
		// .Load() on an exported atomic.Bool with the accessor function so
		// external packages cannot Store(true) and forge the exit-code
		// contract.
		if eventtap.WatchdogTrippedSinceLastStart() {
			return exitSecureInputConflict
		}

		// Return exitOK; defer chain runs (Cleanup LIFO + stdout cleanup banner).
		// LIFO release order (Phase 5 finalizes):
		// mock-tap → windows → "dndmode active" → focus → runtime-file.
		return exitOK
	}

	// --- Step 12..19 dispatch -------------------------------------------------
	// One-shot mode is unchanged: the session gets the root ctx, the shell's
	// own rs (whose deferred Cleanup prints the banner) and ownership of the
	// run loop, which is exactly the straight-line behaviour it always had.
	if !*fl.watch {
		return runSession(ctx, cancel, rs, true)
	}

	// --- Watch mode -----------------------------------------------------------
	// The shell is done. From here the process owns the run loop and does
	// nothing but wait: no shield, no tap, no assertion, no runtime.json, no
	// Focus. Sessions come and go underneath.
	//
	// cocoa.Init has to happen HERE rather than inside the session (where it
	// still runs, harmlessly — it is sync.Once-guarded), because the run loop
	// must exist before the first press can be delivered.
	if err := cocoa.Init(log); err != nil {
		_, _ = fmt.Fprintf(errW, "dndmode: cocoa init failed: %v. Check Console.app for AppKit asserts and re-run.\n", err)
		return exitPlatformErr
	}

	// Carbon delivers hot-key presses only to a process that is at least
	// Accessory. Under the Prohibited policy cocoa.Init establishes,
	// RegisterEventHotKey still returns noErr and the combination is really
	// claimed — it is the DELIVERY that never happens, which is the worst
	// possible shape for this bug: everything looks configured and nothing
	// fires. Raising the at-rest policy here is what makes watch mode work at
	// all, and raising it as a floor (rather than once) is what keeps it
	// working after the first session, since every overlay teardown returns to
	// that value.
	//
	// Accessory costs nothing that mattered: no Dock icon, no Cmd+Tab entry, no
	// menu bar. One-shot runs are untouched and stay Prohibited at rest.
	cocoa.SetAtRestPolicyAccessory()

	// Watch-mode lifecycle output bypasses the debug gate deliberately — see
	// the banner below for why. Everything the SESSIONS print still goes
	// through outW/errW and stays gated.
	watchOutW, watchErrW := io.Writer(os.Stdout), io.Writer(os.Stderr)

	// The label comes from the user's own config string rather than from
	// anything reconstructed out of the parsed Spec, so what is printed is what
	// they wrote.
	comboLabel := config.DefaultActivateHotkey
	if cfg.ActivateHotkey != nil {
		comboLabel = *cfg.ActivateHotkey
	}

	// activateSpec was resolved and validated back at Step 5b.3; all that is
	// left is to claim it.
	presses, hotkeyReg, err := globalhotkey.Register(activateSpec, log)
	if err != nil {
		if errors.Is(err, globalhotkey.ErrComboTaken) {
			_, _ = fmt.Fprintf(watchErrW,
				"dndmode: %s is already claimed by macOS, by another app (Raycast, Alfred, Karabiner…) or by another dndmode --watch. "+
					"Run `dndmode --status`, or pick a different activate_hotkey in %s.\n", comboLabel, cfgPath)
			return exitConfigErr
		}
		_, _ = fmt.Fprintf(watchErrW, "dndmode: cannot register %s: %v\n", comboLabel, err)
		return exitPlatformErr
	}
	rs.Push(hotkeyReg) // shell-level LIFO — released once, at process exit

	// --- Detach ---------------------------------------------------------------
	// Publish the record, print the one banner the terminal gets, send every
	// later line to the log and tell the launcher it may return. Written
	// UNGATED, unlike every other banner in this program: the gate exists so a
	// terminal left visible under overlay_style none/glass cannot leak hints
	// about the unlock secret, while these lines carry the ACTIVATION
	// combination, which is public by construction. After this call
	// watchOutW/watchErrW — os.Stdout and os.Stderr — are the log file.
	if code := becomeWatchDaemon(daemonDeps{
		dir:        filepath.Dir(cfgPath),
		record:     watchMgr,
		comboLabel: comboLabel,
		ready:      readyPipe,
		rs:         rs,
		term:       watchOutW,
		errW:       watchErrW,
		log:        log,
	}); code != exitOK {
		return code
	}

	// Sessions run on their own goroutine because the main one is about to be
	// consumed by [NSApp run] for the rest of the process's life.
	var sessions sync.WaitGroup
	sessions.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-presses:
				// select picks uniformly among ready cases, so a press that
				// arrives in the same instant as the cancellation can win.
				// Starting a session on an already-cancelled ctx would raise a
				// shield the very next statement tears down.
				if ctx.Err() != nil {
					return
				}
				runOneWatchSession(ctx, watchSessionDeps{
					loader:         loader,
					cfgPath:        cfgPath,
					cfg:            &cfg,
					unlockVerifier: &unlockVerifier,
					cfgFingerprint: &cfgFingerprint,
					log:            log,
					outW:           watchOutW,
					errW:           watchErrW,
					session:        runSession,
					comboLabel:     comboLabel,
				})
			}
		}
	})

	// Blocks until SIGTERM (`dndmode --kill`) cancels ctx. A session that is
	// up at that moment is torn down by the same cancellation: its ctx is a
	// CHILD of this one, so the shield never outlives the process.
	runErr := cocoa.RunApp(ctx)

	// Wait for a session in flight to finish unwinding BEFORE returning, and
	// wait on every path out — including the error one.
	//
	// Without this the process exits while the session goroutine is still
	// inside its LIFO Cleanup, and the difference is not academic. The shield,
	// the tap and the IOPM assertion die with the process because the OS owns
	// them; runtime.json, Focus and the audio mute do NOT. A SIGTERM landing
	// mid-session would leave a stale runtime.json for the next launch to
	// mistake for a live peer, Do Not Disturb still on, and the user's audio
	// still muted — none of which the one-shot path can produce, because there
	// the same teardown runs inline before run() returns.
	//
	// The wait is unbounded on purpose. Every step in that chain is a local
	// release with no network and no user input, cancellation has already been
	// delivered through the session's child ctx, and a timeout here would
	// reintroduce exactly the half-cleaned exit it is meant to prevent.
	sessions.Wait()

	if runErr != nil {
		_, _ = fmt.Fprintf(watchErrW, "dndmode: run loop exited unexpectedly: %v\n", runErr)
		return exitPlatformErr
	}
	return exitOK
}

// dispatchMainSync runs fn on the OS main thread and waits for it to finish.
//
// cocoa.DispatchMain is fire-and-forget when called off the main thread, which
// is not enough for anything whose RESULT is needed immediately — creating the
// overlay windows, for instance, where the next statement inspects the error
// and the window count. The channel turns it into a rendezvous.
//
// On the main thread DispatchMain runs fn inline, so `done` is already closed
// by the time it returns and the receive does not block. That is what lets the
// one-shot path use this without depending on a run loop that has not started
// yet: off-thread delivery needs the main queue to be serviced, but the inline
// path needs nothing at all.
func dispatchMainSync(fn func()) {
	done := make(chan struct{})
	cocoa.DispatchMain(func() {
		defer close(done)
		fn()
	})
	<-done
}

// watchSessionDeps carries what one watch activation needs. It is a struct
// rather than nine parameters because three of its fields are POINTERS into
// the shell's state, and that is the part worth making obvious: the session
// closure reads cfg, unlockVerifier and cfgFingerprint from the shell scope,
// so refreshing them here is what makes a re-read take effect at all.
type watchSessionDeps struct {
	loader         *config.Loader
	cfgPath        string
	cfg            *config.Config
	unlockVerifier *matcher.Verifier
	cfgFingerprint *[32]byte
	log            *slog.Logger
	outW           io.Writer
	errW           io.Writer
	session        func(context.Context, context.CancelFunc, *state.RestoreState, bool) int
	comboLabel     string
	// beep is injectable so tests can exercise the failure path without
	// making the machine chirp. Nil means cocoa.Beep — production never sets
	// it, which keeps the real path one line away from the doc comment on
	// fail() rather than behind a wiring indirection.
	beep func()
}

// runOneWatchSession raises one shield and returns when it comes down.
//
// It never propagates a failure as a process exit: a session that cannot
// start leaves watch mode waiting for the next press. That choice is what
// makes the noise below mandatory rather than decorative — the user pressed
// the combination and is about to walk away from a machine that did not lock.
func runOneWatchSession(parent context.Context, d watchSessionDeps) {
	// Re-read the config on EVERY activation. This is a correctness
	// requirement, not a convenience: `dndmode --set-password` run from another
	// terminal while watch mode waits would otherwise leave the in-memory
	// verifier pointing at the code the user just replaced — and the shield
	// would then answer only to a secret they have been told is gone. That is
	// the same fail-deadly the Step 13.3 fingerprint check exists to prevent,
	// arriving by a different route.
	//
	// It is also not "hot reload" in the sense config.Loader disclaims: there
	// is no watcher and no subscription, and Load still happens exactly once
	// per session. What changed is the number of sessions.
	//
	// Only the UNLOCK PATHS are refreshed: the secret and touch_id. Look and
	// behaviour (overlay style, mute, focus, timer) stay as resolved at startup,
	// because those were merged with command-line flags whose precedence cannot
	// be re-derived from the file alone — and getting them stale costs a wrong
	// colour, not a lockout. touch_id has no flag, so the file is its only
	// source; a stale "on" would keep a way past the shield that the user has
	// just turned off.
	if cfg, raw, _, err := d.loader.LoadWithSource(); err != nil {
		d.fail("config is no longer readable: %v", err)
		return
	} else if verifier, _, _, rerr := config.ResolveUnlockCode(&cfg); rerr != nil {
		d.fail("config no longer resolves to a usable unlock code: %v", rerr)
		return
	} else {
		d.cfg.UnlockCode = cfg.UnlockCode
		d.cfg.Hotkey = cfg.Hotkey
		d.cfg.UnlockSalt = cfg.UnlockSalt
		d.cfg.UnlockHash = cfg.UnlockHash
		d.cfg.TouchID = cfg.TouchID
		*d.unlockVerifier = verifier
		*d.cfgFingerprint = configFingerprintOf(raw)
	}

	// A child of the watch context and a FRESH RestoreState. Both are
	// per-session by necessity: cancelling this ctx must end the shield without
	// ending the process, and RestoreState.Cleanup is sync.Once-guarded, so
	// reusing the shell's would quietly decline to release anything the second
	// time round.
	sessCtx, sessCancel := context.WithCancel(parent)
	defer sessCancel()
	sessRS := state.NewRestoreState(d.log)

	code := d.session(sessCtx, sessCancel, sessRS, false /*ownsRunLoop*/)

	// The session's own LIFO unwind — the shell's deferred Cleanup covers only
	// the shell's stack, and would not run until process exit in any case.
	if err := sessRS.Cleanup(); err != nil {
		d.log.Error("session cleanup reported errors", slog.Any("err", err))
	}

	if code != exitOK {
		d.fail("session ended with exit code %d", code)
		return
	}
	if parent.Err() == nil {
		_, _ = fmt.Fprintln(d.outW, watchingBanner(d.comboLabel))
	}
}

// fail reports an activation that did not produce a shield, loudly and on two
// channels.
//
// The sound is the point. The printed line goes to a terminal that may be
// behind other windows, and the failure mode being guarded against is a user
// who pressed the combination, assumed the machine locked, and left. NSBeep is
// safe to use here for the same reason the message may name the combination:
// nothing about activation is secret. Nothing on the UNLOCK path may make a
// sound, and does not.
func (d watchSessionDeps) fail(format string, args ...any) {
	_, _ = fmt.Fprintf(d.errW, "dndmode: NOT LOCKED — "+format+"\n", args...)
	_, _ = fmt.Fprintf(d.errW, "dndmode: still watching. press %s to try again.\n", d.comboLabel)
	if d.beep != nil {
		d.beep()
		return
	}
	cocoa.Beep()
}

// runCaffeinateOnly is the overlay_style=none execution path: dndmode degrades
// to a thin /usr/bin/caffeinate(8) wrapper that holds a system-awake assertion
// for as long as it runs, and nothing else — no Focus/DND, no keyboard/trackpad
// block (hence no Accessibility prompt and no Shortcuts requirement), no overlay
// window, no event tap. Exit is via SIGINT/SIGTERM/SIGHUP only (there is no
// unlock code without an event tap to observe one).
//
// caffeinate is pushed onto the SAME RestoreState as the full mode, so teardown
// rides the existing LIFO Cleanup ("released releaser=caffeinate") and the
// stdout cleanup banner printed by run's deferred cleanup. The select also
// watches the child: if caffeinate dies unexpectedly (external kill, or its
// `-w` watch firing) we stop waiting and let Cleanup run rather than block
// forever holding nothing.
// outW/errW are the caller's debug-gated stdout/stderr writers (silent unless
// --debug or `debug: true`); the caffeinate-only path prints its active banner
// and any start error through them so none mode honors the same gate.
//
// cancel is the Step 3 ctx cancel (NOT the NotifyContext stop — this path must
// not unregister a signal handler either); timerDur (from --timer) arms the same
// auto-disable countdown as the full path — on expiry armTimer cancels ctx and
// the select below wakes on ctx.Done() for a clean exit 0. timerDur == 0 disarms.
func runCaffeinateOnly(ctx context.Context, cancel context.CancelFunc, allowDisplaySleep bool, timerDur time.Duration, rs *state.RestoreState, log *slog.Logger, outW, errW io.Writer) int {
	proc, err := caffeinate.Start(ctx, os.Getpid(), allowDisplaySleep, log)
	if err != nil {
		// A signal can cancel ctx in the small window before caffeinate.Start
		// forks the child; exec.CommandContext then returns context.Canceled
		// WITHOUT launching anything. That is a normal user-initiated shutdown,
		// not a missing-binary failure — exit 0 (mirrors how WaitForGrants /
		// RecoverFromCrash special-case context.Canceled in the full path).
		if errors.Is(err, context.Canceled) {
			return exitOK
		}
		_, _ = fmt.Fprintf(errW,
			"dndmode: start caffeinate failed: %v. Ensure /usr/bin/caffeinate exists and re-run.\n", err)
		return exitPlatformErr
	}
	rs.Push(proc) // released on Cleanup (LIFO); Name() == "caffeinate"

	// Arm the per-run auto-disable timer for none mode too (--timer works for any
	// overlay_style). Same mechanism as the full path: on expiry cancel() cancels
	// ctx, the select below wakes on ctx.Done(), Cleanup tears down caffeinate →
	// exit 0. Disarmed on return so an early SIGINT leaves no armed timer.
	stopTimer := armTimer(timerDur, cancel, log)
	defer stopTimer()

	_, _ = fmt.Fprintln(outW, "dndmode: active (caffeinate-only, no overlay). press Ctrl-C.")

	select {
	case <-ctx.Done():
		// Normal shutdown (SIGINT/SIGTERM/SIGHUP → signal.NotifyContext cancel).
		return exitOK
	case <-proc.Done():
		// caffeinate exited. Two sources are indistinguishable from the channel
		// alone: (a) our OWN ctx-cancel killed it (exec.CommandContext tears the
		// child down on cancel, closing Done at the same instant ctx.Done fires —
		// Go picks a ready select case at random), or (b) a GENUINE unexpected
		// death (external kill, or the -w watch firing) while we still hold the
		// awake-lock. ctx.Err() disambiguates: a live ctx means case (b).
		if ctx.Err() != nil {
			return exitOK // case (a): clean shutdown that won the select race
		}
		// case (b): the SOLE function of none mode (keeping the Mac awake) is
		// gone. Surface it in the log AND via a non-zero exit so a backgrounded
		// none-mode run does not masquerade as healthy — mirrors the full path's
		// watchdog-trip exit-code discipline. exitPlatformErr is reused as
		// the "abnormal awake-subsystem stop" code.
		log.Warn("caffeinate exited unexpectedly", slog.Any("err", proc.Err()))
		return exitPlatformErr
	}
}
