// Command iron-link-daemon is the privileged Go service that embeds sing-box +
// xray and serves the Flutter client over a peer-authenticated local IPC.
//
// It runs three ways: in the FOREGROUND (interactive / Unix, until SIGINT or
// SIGTERM); as a WINDOWS SERVICE (launched by the SCM — see service_windows.go);
// or as a one-shot install/uninstall/start/stop subcommand (Windows only).
// Build with `-tags "with_gvisor,with_utls,with_clash_api,with_quic"` (TUN
// stack + native REALITY + QUIC outbounds).
package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"ironlink/daemon/internal/engine"
	"ironlink/daemon/internal/ipc"
	"ironlink/daemon/internal/logs"
	"ironlink/daemon/internal/store"
)

// version is the build-time stamp, set with
// `-ldflags "-X main.version=vX.Y.Z"` by CI and the packaging scripts. A plain
// `go build` leaves "dev" — Go's automatic VCS stamping is no substitute here
// (the repo root has no go.mod, so the module version reads "(devel)").
var version = "dev"

// updateSeqFloor is the update manifest seq that was published when this
// build was made, set with `-ldflags "-X main.updateSeqFloor=N"` by the tag
// build. The update check refuses any manifest below it even before a seq has
// been persisted (update.Config.SeqFloor). Unstamped builds keep "0": no
// build floor.
var updateSeqFloor = "0"

func main() {
	// The version flag must short-circuit BEFORE the Windows service dispatch:
	// maybeRunWindows treats ANY argument as a service subcommand and errors on
	// unknown ones, so this check runs first on all OSes.
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "--version", "-version", "version":
			fmt.Println(versionString())
			return
		}
	}

	// On Windows this runs the SCM service loop or an install/uninstall/start/
	// stop subcommand; elsewhere (and for an interactive Windows run) it returns
	// handled=false and we fall through to the foreground path below.
	if handled, err := maybeRunWindows(); handled || err != nil {
		if err != nil {
			fmt.Fprintln(os.Stderr, "iron-link-daemon:", err)
			os.Exit(1)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	tee := stderrTee()
	if err := run(ctx, tee); err != nil {
		if tee == nil { // a terminal/journal already got the logged line
			fmt.Fprintln(os.Stderr, "iron-link-daemon:", err)
		}
		os.Exit(1)
	}
}

// versionString renders the one-line `--version` output: the stamped version,
// plus the VCS revision when the build was unstamped (a dev build still
// identifies the commit it came from, when the toolchain recorded one).
func versionString() string {
	v := version
	if v == "dev" {
		if info, ok := debug.ReadBuildInfo(); ok {
			for _, s := range info.Settings {
				if s.Key == "vcs.revision" && s.Value != "" {
					rev := s.Value
					if len(rev) > 12 {
						rev = rev[:12]
					}
					v = "dev (" + rev + ")"
					break
				}
			}
		}
	}
	return "iron-link-daemon " + v
}

// run is the daemon core: open the logger and the store, listen on the
// control endpoint, and serve until ctx is cancelled (a signal interactively,
// or the SCM Stop as a service), then shut the session down. Every status
// line goes through the daemon logger (files + history + live events); tee,
// when non-nil, echoes them (a terminal or the journal — never a redirected
// service stderr). A fatal error is logged before it is returned.
func run(ctx context.Context, tee io.Writer) error {
	lg, logNote := openDaemonLogger(tee)
	defer lg.Close()
	engine.SetLogger(lg)
	defer engine.SetLogger(nil)
	fail := func(what string, err error) error {
		lg.Errorf("%s: %v", what, err)
		return err
	}
	logDir := lg.Dir()
	if logDir == "" {
		logDir = "(memory only)"
	}
	// The lifecycle lines are forced past the gate: a log must always say
	// which build ran, where, and when it stopped. The build line comes
	// before anything that can fail, so a failed start still names the build.
	lg.Forcef(logs.LevelInfo, "%s starting (%s, build tags %s, log dir %s)",
		versionString(), platform(), buildTags(), logDir)
	if logNote != "" {
		// A log-location fallback is a lifecycle fact: recorded at any level.
		lg.Forcef(logs.LevelWarn, "%s", logNote)
	}

	st, err := store.Open()
	if err != nil {
		return fail("open store", err)
	}
	if s, err := st.LoadSettings(); err == nil {
		if lvl, err := logs.ParseLevel(s.LogLevel); err == nil {
			lg.SetLevel(lvl)
		}
	}
	addr := ipc.DefaultAddr()
	l, err := ipc.Listen(addr)
	if err != nil {
		return fail("listen at "+addr, err)
	}
	defer l.Close()

	m := newManager(st)
	m.setLogger(lg)
	m.applyUpdateURLOverride(os.Getenv)
	hub := ipc.NewHub(m.Snapshot)
	m.hub = hub
	srv := ipc.NewServer(ipc.HandlerFunc(m.Handle), hub)
	// A request frame that could not be read: a client bug or a stray
	// connection, worth a debug line (never logged from the hub — no loop).
	srv.ErrorLog = func(err error) { lg.Debugf("ipc: unreadable request: %v", err) }

	// Logged before Serve starts: no set_settings can run yet, so the level
	// shown is the one in effect and the line precedes any change line.
	lg.Forcef(logs.LevelInfo, "listening at %s (config dir %s, log level %s)",
		addr, st.Dir(), lg.Level())
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(l) }()

	// Restore the previous session (best-effort, async — activation can take
	// seconds and must not block the control plane).
	go m.restoreLastSession()
	// The background update check (jittered daily, fail-soft, gated by the
	// auto_update / transport settings at every tick).
	go m.updateLoop(ctx)
	// The background subscription refresh (a sweep per minute over the
	// active profile; each subscription on its own interval, fail-soft).
	go m.subscriptionLoop(ctx)

	select {
	case <-ctx.Done():
		// Graceful shutdown: deferred l.Close() unblocks Serve; a running
		// session must not outlive the daemon (it holds the TUN/auto_route)
		// but the last-session record SURVIVES so the next start restores it.
		lg.Forcef(logs.LevelInfo, "iron-link-daemon stopping (shutdown requested)")
		m.shutdown()
		return nil
	case err := <-errc:
		return fail("serve", err)
	}
}
