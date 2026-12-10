// The cores' log output, routed into the daemon's one log stream
// (internal/logs). Neither core writes to the console any more:
//
//   - sing-box: every box is built with a PlatformLogWriter (sinkWriter) and
//     its own log level compiled to "panic" (see SingBoxLogLevel) — the
//     platform writer receives EVERY level regardless (sing-box
//     log/observable.go output()), the console gets nothing. The daemon's
//     level gate filters here, before any formatting. The process-wide std
//     logger (deprecation notes) is re-pointed at the same writer.
//   - xray: its log handler is PROCESS-GLOBAL (common/log.RegisterHandler) and
//     every core.New registers its own app/log instance over it — so an
//     ephemeral probe or validation instance used to take the main session's
//     logging over and, on Close, silence it. Every core.New therefore runs
//     under xrayNewMu and re-registers the one daemon-wide handler right
//     after (registerXrayHandler). Compiled configs set loglevel "none", so
//     the instance handler writes nothing in the short window in between.

package engine

import (
	"context"
	"io"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	boxlog "github.com/sagernet/sing-box/log"
	xlog "github.com/xtls/xray-core/common/log"
	xserial "github.com/xtls/xray-core/common/serial"

	"ironlink/daemon/internal/logs"
)

// SingBoxLogLevel is the "log.level" every compiled sing-box config carries:
// the console output is silenced (only panic/fatal would print — and those
// end the process anyway), while the platform writer still gets every line.
const SingBoxLogLevel = "panic"

// XrayLogLevel is the "log.loglevel" every compiled xray config carries:
// "none" disables the instance's own console handler (errors AND access);
// the daemon-wide handler registered after core.New receives everything.
const XrayLogLevel = "none"

// coreLogger is the daemon logger the process-wide hooks (the xray handler,
// sing-box's std logger) forward to; nil drops their lines.
var coreLogger atomic.Pointer[logs.Logger]

// SetLogger installs lg as the target of the process-wide core log hooks: the
// xray handler (registered now and after every xray instance construction)
// and sing-box's std logger. A session's own sing-box lines go to the logger
// passed in StartOptions.
func SetLogger(lg *logs.Logger) {
	coreLogger.Store(lg)
	xrayNewMu.Lock()
	registerXrayHandler()
	xrayNewMu.Unlock()
	if lg != nil {
		boxlog.SetStdLogger(newPlatformLogger(lg))
	}
}

// registerXrayHandler (re)installs the daemon-wide xray log handler. Callers
// hold xrayNewMu, right after core.New (which registers its own instance's
// handler — successful or not).
func registerXrayHandler() {
	xlog.RegisterHandler(xrayLogHandler{})
}

// xrayLogHandler forwards xray's log messages: general messages by severity,
// access and DNS records at debug.
type xrayLogHandler struct{}

func (xrayLogHandler) Handle(msg xlog.Message) {
	lg := coreLogger.Load()
	if lg == nil {
		return
	}
	var lvl logs.Level
	var text func() string
	switch m := msg.(type) {
	case *xlog.GeneralMessage:
		lvl = xraySeverityLevel(m.Severity)
		text = func() string { return xserial.ToString(m.Content) }
	default: // *xlog.AccessMessage, *xlog.DNSLog, anything newer
		lvl = logs.LevelDebug
		text = msg.String
	}
	if !lg.Enabled(lvl) {
		return // gate before formatting: debug lines are frequent
	}
	lg.Log(lvl, logs.SourceXray, text())
}

func xraySeverityLevel(s xlog.Severity) logs.Level {
	switch s {
	case xlog.Severity_Error:
		return logs.LevelError
	case xlog.Severity_Warning:
		return logs.LevelWarn
	case xlog.Severity_Debug:
		return logs.LevelDebug
	default: // Info, Unknown
		return logs.LevelInfo
	}
}

// singBoxLevel maps sing-box's levels onto the daemon's.
func singBoxLevel(l boxlog.Level) logs.Level {
	switch l {
	case boxlog.LevelPanic, boxlog.LevelFatal, boxlog.LevelError:
		return logs.LevelError
	case boxlog.LevelWarn:
		return logs.LevelWarn
	case boxlog.LevelInfo:
		return logs.LevelInfo
	default: // Debug, Trace
		return logs.LevelDebug
	}
}

// sinkWriter is the sing-box PlatformWriter feeding the daemon logger.
type sinkWriter struct {
	lg *logs.Logger
}

// DisableColors is part of the PlatformWriter interface; sing-box 1.13+ no
// longer consults it (the platform formatter always colors), so the colors
// are stripped in WriteMessage.
func (w sinkWriter) DisableColors() bool { return true }

func (w sinkWriter) WriteMessage(level boxlog.Level, message string) {
	lvl := singBoxLevel(level)
	if !w.lg.Enabled(lvl) || isProcessSearchLine(message) {
		return
	}
	w.lg.Log(lvl, logs.SourceSingBox, cleanSingBoxLine(message))
}

// boxPrefixRE is the platform formatter's leading "LEVEL[NNNN] " (the level
// label and the seconds since the box started) — the daemon line carries its
// own level and timestamp. The "[connId age]" bracket after it is kept.
var boxPrefixRE = regexp.MustCompile(`^[A-Z]+\[\d+\] `)

func cleanSingBoxLine(message string) string {
	message = logs.StripANSI(message)
	return boxPrefixRE.ReplaceAllString(message, "")
}

// processSearchMarkers are the per-connection lines sing-box's router emits at
// INFO level once find_process is on (route/route.go) — one per routed
// connection. Per-app traffic accounting needs find_process always-on, but
// these would flood the log, so they are dropped. The formatted message
// carries a level + connection-id prefix, hence a substring (not prefix)
// match on the stable router wording.
var processSearchMarkers = []string{
	"found process path: ",
	"found package name: ",
	"found user: ",
	"found user id: ",
	"failed to search process: ",
}

func isProcessSearchLine(message string) bool {
	for _, m := range processSearchMarkers {
		if strings.Contains(message, m) {
			return true
		}
	}
	return false
}

// newPlatformLogger is a sing-box ContextLogger that writes nothing to the
// console and hands every line to the daemon logger — the std logger
// replacement (deprecation notes and the few package-level log calls).
func newPlatformLogger(lg *logs.Logger) boxlog.ContextLogger {
	f := boxlog.NewDefaultFactory(context.Background(), boxlog.Formatter{BaseTime: time.Now()},
		io.Discard, "", sinkWriter{lg: lg}, false)
	f.SetLevel(boxlog.LevelPanic)
	_ = f.Start()
	return f.Logger()
}
