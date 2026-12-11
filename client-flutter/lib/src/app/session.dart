/// Live daemon session state for the UI: a dedicated subscribe connection
/// with 1 s-backoff reconnect, PLUS a slow 5 s `status` backstop poll. The
/// poll is not redundancy: a `urltest` auto-switch does not emit a State event, so
/// `active_node_live` is only observable by re-reading status (ROADMAP
/// wire-cleanup item).
library;

import 'dart:async';
import 'dart:collection';

import 'package:flutter/foundation.dart';

import '../ipc/client.dart';
import '../platform/update_launcher.dart';
import '../wire/wire.dart';

/// One line in the session feed: the daemon's unified log (daemon + both
/// cores) plus core errors.
class FeedLine {
  FeedLine(this.at, this.level, this.message, {this.seq, this.source = ''});

  /// Local time: the daemon's timestamp, or the receive time for a line from
  /// a daemon that sends none.
  final DateTime at;

  /// Canonical level — "error" | "warn" | "info" | "debug" (see
  /// [canonicalLogLevel]).
  final String level;
  final String message;

  /// The daemon's line counter; null for a line from an older daemon or one
  /// synthesized by this client.
  final int? seq;

  /// "daemon" | "sing-box" | "xray"; "" when unknown.
  final String source;
}

/// Folds the level spellings seen on the wire (current daemons send
/// error/warn/info/debug; older ones "warning", and the cores have
/// trace/fatal/panic) onto the four levels the Logs page filters by.
/// Anything unrecognized counts as info.
String canonicalLogLevel(String level) => switch (level.toLowerCase()) {
  'error' || 'err' || 'fatal' || 'panic' => 'error',
  'warn' || 'warning' => 'warn',
  'debug' || 'trace' => 'debug',
  _ => 'info',
};

/// Severity rank of a canonical level: error 0 … debug 3.
int logLevelRank(String level) => switch (canonicalLogLevel(level)) {
  'error' => 0,
  'warn' => 1,
  'info' => 2,
  _ => 3,
};

/// Matches ANSI CSI escape sequences (`ESC [ … final-byte`) — the SGR colour
/// codes sing-box paints onto a log line.
final _ansiEscape = RegExp(r'\x1B\[[0-?]*[ -/]*[@-~]');

/// The leading word of a message (a candidate level prefix).
final _leadingWord = RegExp(r'^([A-Za-z]+)');

/// sing-box's uptime bracket: `[<seconds>]` followed by blanks.
final _uptimeBracket = RegExp(r'^\[\d+\]\s*');

/// Normalizes a feed message for display. sing-box's platform formatter bakes
/// two noisy prefixes onto every line — the level and the daemon uptime in
/// seconds: `INFO[15905] [<connId> <age>] msg`. The level is rendered in its
/// own column and the uptime is meaningless here, so drop both; the
/// connection-id bracket (`[<id> <age>]`, a space inside) is kept. The level
/// word is dropped ONLY when it matches THIS line's level, so real prose like
/// "Error parsing …" on an info line survives.
///
/// sing-box ≥ v1.13 colourises the platform-writer line unconditionally (the
/// upstream wiring that honoured the daemon's DisableColors() was dropped), so
/// the message now arrives wrapped in ANSI SGR codes — `\x1B[37mINFO\x1B[0m…`.
/// We strip them FIRST: the daemon terminal keeps its own colours, and the feed
/// gets recoloured from our palette ([logs_page] tints the level column and the
/// connection id). Left in, the codes would defeat the prefix-strip regexes
/// below (which anchor on a letter / `[`) and render as raw escapes.
///
/// Only lines from a daemon that predates the unified log need this (it now
/// strips both prefixes itself); the session applies it to those alone.
@visibleForTesting
String normalizeFeedMessage(String level, String message) {
  var m = message.replaceAll(_ansiEscape, '');
  final lvl = _leadingWord.firstMatch(m);
  if (lvl != null) {
    final token = lvl.group(1)!.toLowerCase();
    final want = level.toLowerCase();
    if (token == want || want.startsWith(token)) {
      m = m.substring(lvl.end);
    }
  }
  // The uptime bracket is a single number; the connection-id bracket has a
  // space inside, so this won't touch it.
  m = m.replaceFirst(_uptimeBracket, '');
  return m.trimLeft();
}

/// The daemon's settings-change line for the log level:
/// `settings changed: log_level "info" -> "debug"` (other fields may follow).
final _logLevelChange = RegExp(
  r'^settings changed:.*\blog_level "[a-z]*" -> "([a-z]+)"',
);

/// The daemon's start line, which states the level it starts recording at
/// (read from the store, without a change line):
/// `listening at <addr> (config dir <dir>, log level info)`.
final _logLevelAtStart = RegExp(
  r'^listening at .*\(config dir .*, log level ([a-z]+)\)$',
);

/// One second of traffic (deltas, as the daemon emits them).
class TrafficPoint {
  TrafficPoint(this.up, this.down);

  final int up;
  final int down;
}

/// Observable daemon state. Everything the UI shows is read back from the
/// daemon (events + status polls) — never held as a parallel model.
class DaemonSession extends ChangeNotifier {
  DaemonSession(this.client, {this.launchInstaller = launchUpdateInstaller});

  final DaemonClient client;

  /// The Windows one-click apply's installer launch; injected in tests.
  final Future<void> Function(String setupPath) launchInstaller;

  static const _reconnectDelay = Duration(seconds: 1);
  static const _pollInterval = Duration(seconds: 5);
  static const _trafficWindow = 180; // seconds of chart history

  /// Lines requested from `log_history` on every (re)connect.
  static const historyLimit = 3000;

  /// The feed's bound; older lines fall off the front.
  static const feedCap = 5000;

  /// The minimum spacing of feed notifications: a debug-level flood repaints
  /// the Logs page at most this often instead of once per line.
  static const feedNotifyInterval = Duration(milliseconds: 100);

  /// The safety net for [updating]: cleared even when the new daemon never
  /// shows a different version (e.g. the user cancelled the UAC consent,
  /// which the client cannot observe).
  static const _updatingTimeout = Duration(minutes: 3);

  bool _disposed = false;
  StreamSubscription<Event>? _events;
  Timer? _retry;
  Timer? _poll;
  Timer? _updatingTimer;

  /// `daemonVersion` at the moment the installer was launched — [updating]
  /// ends when a status poll reports a different one.
  String? _updatingFrom;

  /// Monotonic id for in-flight `status` polls. The client opens one
  /// connection per request with no read timeout, so a slow poll issued
  /// BEFORE a live switch can land AFTER the switch's [refreshStatus] and
  /// overwrite `active_node_live` with the pre-switch node — the play icon
  /// snaps back to the old node until the next poll. Only the LATEST-issued
  /// poll may apply its result; older responses that arrive late are dropped.
  int _statusGen = 0;

  /// Bumped on every `update_progress` event. An update verb's reply is a
  /// snapshot taken on the request connection; the download goroutine's
  /// terminal `failed`/`downloaded` event travels on the subscribe
  /// connection and can land BEFORE that reply (a fast mirror refusal). The
  /// reply must then not regress the download state — see [_storeUpdateReply].
  int _updateGen = 0;

  /// Whether the subscribe connection is up.
  bool connected = false;

  /// Why the last subscribe attempt ended, for the daemon-down banner: the
  /// connect failure behind a [DaemonUnreachable] (a SocketException whose
  /// `osError.errorCode` is the errno, a Windows PipeError, a
  /// TimeoutException), any other stream error as is, or a note when the
  /// daemon closed the stream. Null before the first attempt ends, and again
  /// once connected.
  Object? unreachableCause;

  /// The latest session snapshot (state event or status poll).
  List<CoreEntry> entries = const [];
  PersistedEntry? active;

  /// The live selector readback: pushed on every state event (an urltest
  /// auto-switch included) and refreshed by the backstop status poll.
  String? activeNodeLive;

  /// Routing targets the running session sent through the active node because
  /// their node or group is gone or undialable (state event / status poll).
  List<String> routingWarnings = const [];

  /// The live node's id — what "is this row live" matches on (names may
  /// collide); null from a daemon predating the field.
  String? activeNodeLiveId;

  /// The daemon's build version, read back from the status poll (null until
  /// the first poll answers, or when the daemon predates the field).
  String? daemonVersion;

  /// The daemon's update verdict, refreshed from `check_update` once the
  /// daemon is confirmed up and on every `update_available` nudge; the
  /// `update_progress` events patch its download counters live. Null until
  /// the first reply — or forever against an old daemon without the verb
  /// (its "unimplemented verb" error is swallowed as "no update support").
  UpdateStatus? updateStatus;

  /// The update the UI should offer: available and from a fresh manifest
  /// (a soft-expired one is informational only). Null otherwise.
  UpdateStatus? get offeredUpdate {
    final st = updateStatus;
    return st != null && st.available && !st.stale ? st : null;
  }

  /// Whether [offeredUpdate] carries a downloaded (or re-verified) installer
  /// — the state in which Install is offered (on Windows).
  bool get installStaged {
    final st = offeredUpdate;
    return st != null &&
        st.artifact?.kind == 'installer' &&
        (st.downloadState == 'downloaded' || st.downloadState == 'verified');
  }

  /// The `latest_version` whose banner the user dismissed — in memory only,
  /// so the banner returns on the next launch.
  String? dismissedUpdateVersion;

  /// An Install asked for from outside the widget tree (the tray entry).
  /// The shell consumes it with [takeInstallRequest] and runs the same
  /// consent dialog + [applyUpdate] flow as the banner's button, so the
  /// tray path never skips the warning about the tunnel drop.
  bool installRequested = false;

  /// The last explicit update action's failure ("Update check failed: …",
  /// "Download failed: …", "Install failed: …"); null once one succeeds.
  String? lastUpdateCheckError;

  /// An explicit update action is in flight — the buttons' double-fire guard.
  bool updateBusy = false;

  /// The installer has been launched: the daemon is about to go away and
  /// come back newer. The UI swaps the daemon-down banner for an "Updating…"
  /// state; cleared when a status poll reports a different `daemon_version`,
  /// or by [_updatingTimeout].
  bool updating = false;

  bool get isRunning => entries.any((e) => e.isRunning);

  /// Rolling traffic history (last [_trafficWindow] seconds) + session totals.
  final Queue<TrafficPoint> traffic = Queue();
  int totalUp = 0;
  int totalDown = 0;
  TrafficPoint get rate => traffic.isEmpty ? TrafficPoint(0, 0) : traffic.last;

  /// The Logs page feed, oldest → newest, bounded by [feedCap]: prefilled
  /// from `log_history` on every (re)connect, then extended by live `log`
  /// events, de-duplicated by the daemon's line counter. Feed changes do NOT
  /// notify this object's listeners — see [feedChanges].
  final Queue<FeedLine> feed = Queue();

  /// Lines appended to [feed] since the session started (never decreases,
  /// unaffected by the cap) — the Logs page counts lines that arrived while
  /// its view was paused by it.
  int feedTotal = 0;

  /// Lines the daemon logged that never reached the feed: gaps in the line
  /// counter of the live stream (the daemon's hub drops lines for a slow
  /// subscriber) and lines older than the history a reconnect fetched.
  int droppedLines = 0;

  final ValueNotifier<int> _feedRev = ValueNotifier(0);
  Timer? _feedTimer;

  /// Notifies when [feed] / [droppedLines] changed — coalesced to at most one
  /// notification per [feedNotifyInterval].
  ValueListenable<int> get feedChanges => _feedRev;

  final ValueNotifier<String?> _recordingLevel = ValueNotifier(null);

  /// The daemon's `settings.log_level` — what it RECORDS (its log files and
  /// this feed); the Logs page's level selector only narrows the display.
  /// Read via `get_settings` on every (re)connect, updated by [noteSettings]
  /// (the Settings page's load and save) and by the daemon's own "settings
  /// changed: log_level …" line (a change from another client), live or in
  /// a history reply. Canonical spelling; null while unknown — before the
  /// first answer, from a daemon that does not answer, and while
  /// disconnected.
  ValueListenable<String?> get recordingLevel => _recordingLevel;

  /// Bumped by every update that is NEWER than any `get_settings` already in
  /// flight: a live level-change or start line (including one that arrived
  /// live but was already in the history reply), a save reply, a disconnect.
  /// Each request runs on its own connection, so a fetched reply can land
  /// after such an update and must then be dropped (see [noteSettings]).
  /// Fetched replies and the history replay do not bump it. They are served
  /// on separate connections at different moments, so neither reliably
  /// outranks the other; any change that happened between the two also
  /// arrives as a live line (buffered while the history is pending, then
  /// applied in order), and that live line is what settles the level. With
  /// the start line resetting the level, a replay of earlier processes ends
  /// at the current process's level, as the fetch does.
  int _levelGen = 0;

  /// [_levelGen] when the in-flight history request was issued: a replay
  /// is applied only if no newer update (live, save) landed meanwhile.
  int _historyLevelGen = 0;

  /// The current update generation, to pass as `fetchedAt` to [noteSettings]
  /// for a `get_settings` issued now.
  int get recordingLevelGen => _levelGen;

  /// Records a settings document the daemon returned. A save reply is
  /// current by definition; for a `get_settings` reply pass [fetchedAt] (the
  /// [recordingLevelGen] read when the request was issued) — it is dropped
  /// when a newer update landed meanwhile.
  void noteSettings(Settings settings, {int? fetchedAt}) {
    if (fetchedAt != null && fetchedAt != _levelGen) return;
    _setRecordingLevel(settings.logLevel, newer: fetchedAt == null);
  }

  /// Sets the level; [newer] marks an update that outranks fetches in flight.
  void _setRecordingLevel(String? level, {required bool newer}) {
    if (_disposed) return;
    if (newer) _levelGen++;
    _recordingLevel.value = level == null ? null : canonicalLogLevel(level);
  }

  Future<void> _refreshRecordingLevel() async {
    final gen = _levelGen;
    try {
      noteSettings(await client.getSettings(), fetchedAt: gen);
    } on Object {
      // Unknown until the next connect or save; the Logs page copes.
    }
  }

  /// Follows the daemon's own record of its log level — a change (always
  /// logged, whoever made it) or a start (the level a restarted process took
  /// from the store) — for each line as it enters the feed, in order.
  /// [replay] marks a history line (see [_levelGen]).
  void _noteLevelChange(String source, String message, {bool replay = false}) {
    if (source != 'daemon') return;
    final m =
        _logLevelChange.firstMatch(message) ??
        _logLevelAtStart.firstMatch(message);
    if (m == null) return;
    if (replay) {
      if (_levelGen == _historyLevelGen) {
        _setRecordingLevel(m.group(1), newer: false);
      }
    } else {
      _setRecordingLevel(m.group(1), newer: true);
    }
  }

  /// The newest line counter (and its timestamp) the feed holds; null before
  /// the first line from a daemon that sends counters.
  int? _lastSeq;
  String _lastTs = '';

  /// A `log_history` request is in flight: live lines wait in [_pendingLive]
  /// (with their receive time) so the merge by counter stays ordered.
  bool _historyPending = false;
  int _historyGen = 0;
  final Queue<(LogEvent, DateTime)> _pendingLive = Queue();

  /// [feedTotal] when the in-flight history request was issued: lines
  /// appended since (core errors — counted lines wait in [_pendingLive])
  /// survive a history reset.
  int _historyMark = 0;

  /// The last history request failed: whether the daemon behind this
  /// connection is the one [_lastSeq] came from is unknown, so the next live
  /// counter is taken as the new baseline (a counter at or below ours means a
  /// restarted daemon, not a duplicate — nothing of this connection has been
  /// shown yet).
  bool _rebaseSeq = false;

  /// Bumped on `subscription_updated` and on every (re)connect so list pages
  /// know to reload.
  int storeRev = 0;

  /// Client-side hint that the store changed behind the daemon's back —
  /// e.g. the active profile was switched from the rail menu, which has no
  /// daemon event but invalidates `list_nodes`.
  void noteStoreChanged() {
    storeRev++;
    notifyListeners();
  }

  /// Starts the subscribe loop and the status backstop poll.
  void start() {
    _connectEvents();
    _poll = Timer.periodic(_pollInterval, (_) => _pollStatus());
    _pollStatus();
  }

  void _connectEvents() {
    if (_disposed) return;
    _events = client.subscribe().listen(
      (event) {
        if (!connected) {
          connected = true;
          unreachableCause = null;
          // Lists fetched while the daemon was away failed or went stale:
          // every storeRev listener refetches.
          storeRev++;
          // The daemon is confirmed up (this also fires after a reconnect —
          // e.g. an update restart): read its update verdict, non-fatally.
          _refreshUpdateStatus();
          // Prefill the feed with what the daemon logged before (or while
          // this client was away).
          _beginHistory();
          _refreshRecordingLevel();
          notifyListeners();
        }
        if (_onEvent(event)) notifyListeners();
      },
      onError: _scheduleReconnect,
      onDone: () => _scheduleReconnect('the daemon closed the event stream'),
      cancelOnError: true,
    );
  }

  void _scheduleReconnect(Object error) {
    if (_disposed) return;
    _events?.cancel();
    _events = null;
    // The first failure is news to the daemon-down banner (it explains the
    // failure from it); the repeats on the 1 s cadence are not.
    final changed = connected || unreachableCause == null;
    connected = false;
    unreachableCause = error is DaemonUnreachable ? error.cause : error;
    // The session lives in the daemon process: with the daemon gone there is
    // no tunnel, so drop the last status instead of showing it as current.
    entries = const [];
    active = null;
    activeNodeLive = activeNodeLiveId = null;
    routingWarnings = const [];
    // The recording level is re-read on reconnect; until then it is unknown
    // (and a reply still in flight from the old connection is void).
    _setRecordingLevel(null, newer: true);
    if (changed) notifyListeners();
    _retry?.cancel();
    _retry = Timer(_reconnectDelay, _connectEvents);
  }

  /// Applies one event; true when the session's own listeners must hear
  /// about it (log lines only touch the feed, which notifies separately).
  bool _onEvent(Event event) {
    switch (event) {
      case StateEvent():
        entries = event.entries;
        active = event.active;
        routingWarnings = event.routingWarnings;
        // A state event is at least as fresh as any poll already in flight, so
        // invalidate that poll's late reply (bump the generation exactly as a
        // switch's refreshStatus does) — otherwise a pre-auto-switch poll
        // landing after this event would clobber the live node back to the old
        // one until the next backstop poll.
        _statusGen++;
        // The daemon pushes the live node on a running transition (an urltest
        // auto-switch included), so the badge follows without the 5s poll. Only
        // overwrite when the event actually carries it: an idle event clears it,
        // and a daemon predating the push omits it on a running event — which
        // must not wipe the value the status poll provided.
        if (!event.isRunning) {
          activeNodeLive = activeNodeLiveId = null;
        } else if (event.activeNodeLive != null) {
          activeNodeLive = event.activeNodeLive;
          activeNodeLiveId = event.activeNodeLiveId;
        }
      case TrafficEvent():
        traffic.addLast(TrafficPoint(event.up, event.down));
        while (traffic.length > _trafficWindow) {
          traffic.removeFirst();
        }
        totalUp += event.up;
        totalDown += event.down;
      case LogEvent():
        _applyLive(event, DateTime.now());
        return false;
      case CoreErrorEvent():
        _appendFeed(
          FeedLine(
            DateTime.now(),
            'error',
            '[${event.role ?? 'core'}/${event.stage}] ${event.message}',
          ),
        );
      case SubscriptionUpdatedEvent():
        // The daemon logs the refresh itself; only the lists need a reload.
        storeRev++;
      case UpdateAvailableEvent():
        // The event is only a nudge (the hub has no replay) — the cached
        // check_update reply is the truth, so re-read it.
        _refreshUpdateStatus();
      case UpdateProgressEvent():
        _updateGen++;
        final st = updateStatus;
        if (st != null) {
          updateStatus = st.withProgress(
            state: event.state,
            received: event.received,
            total: event.total,
          );
        }
      case UnknownEvent():
        break; // forward compatibility: skip, don't fail
    }
    return true;
  }

  // ---- log feed ------------------------------------------------------------

  /// Starts a `log_history` fetch for this connection; live lines are
  /// buffered until it lands (or fails).
  void _beginHistory() {
    final gen = ++_historyGen;
    // A request superseding one still in flight keeps the earlier mark:
    // lines appended since THAT request went out must survive a reset too.
    if (!_historyPending) _historyMark = feedTotal;
    _historyLevelGen = _levelGen;
    _historyPending = true;
    _pendingLive.clear();
    _loadHistory(gen);
  }

  Future<void> _loadHistory(int gen) async {
    List<LogLine>? lines;
    try {
      lines = await client.logHistory(limit: historyLimit);
    } on Object {
      // An older daemon without the verb ("unimplemented verb"), the daemon
      // went away, or the connection broke mid-reply: live lines only.
    }
    if (_disposed || gen != _historyGen) return;
    try {
      if (lines != null) {
        _rebaseSeq = false;
        _applyHistory(lines);
      } else {
        _rebaseSeq = _lastSeq != null;
      }
    } finally {
      // Whatever happened, the buffered live lines must flow again.
      _historyPending = false;
      final buffered = List.of(_pendingLive);
      _pendingLive.clear();
      for (final (event, at) in buffered) {
        _applyLive(event, at);
      }
      _markFeedDirty();
    }
  }

  /// Merges a `log_history` reply into the feed. Against the same daemon
  /// process only the lines newer than the feed's newest are appended; a
  /// first fill, or a daemon whose counter went back (it restarted), replaces
  /// the feed with the history — keeping the uncounted lines (core errors)
  /// that arrived while the request was in flight. A replacement is not "new
  /// lines" for a paused view: [feedTotal] counts only what is appended after
  /// the lines already shown.
  void _applyHistory(List<LogLine> lines) {
    if (lines.isEmpty) {
      // Nothing logged yet (a fresh daemon): continuity is unknown, so the
      // next live line starts the count afresh.
      _lastSeq = null;
      return;
    }
    final known = _lastSeq;
    var restarted = known == null || lines.last.seq < known;
    if (!restarted) {
      // Same counter range: the line at our newest counter must be the very
      // line we hold, or this is a restarted daemon that already logged more.
      for (final l in lines) {
        if (l.seq == known) {
          restarted = l.ts != _lastTs;
          break;
        }
      }
    }
    if (restarted) {
      final since = (feedTotal - _historyMark).clamp(0, feed.length);
      final kept = feed.toList().sublist(feed.length - since);
      feed.clear();
      droppedLines = 0;
      for (final l in lines) {
        _noteLevelChange(l.source, l.message, replay: true);
        _appendFeed(
          _lineOf(l.seq, l.ts, l.level, l.source, l.message, null),
          counted: false,
        );
      }
      for (final l in kept) {
        _appendFeed(l, counted: false);
      }
    } else {
      final fresh = lines.where((l) => l.seq > known!).toList();
      if (fresh.isNotEmpty && fresh.first.seq > known! + 1) {
        // Logged while this client was away and already out of the history.
        droppedLines += fresh.first.seq - known - 1;
      }
      for (final l in fresh) {
        _noteLevelChange(l.source, l.message, replay: true);
        _appendFeed(_lineOf(l.seq, l.ts, l.level, l.source, l.message, null));
      }
    }
    _lastSeq = lines.last.seq;
    _lastTs = lines.last.ts;
  }

  /// Applies one live `log` event received at [receivedAt].
  void _applyLive(LogEvent e, DateTime receivedAt) {
    if (_historyPending) {
      _pendingLive.addLast((e, receivedAt));
      if (_pendingLive.length > feedCap) _pendingLive.removeFirst();
      return;
    }
    final seq = e.seq;
    if (seq != null) {
      final known = _lastSeq;
      if (_rebaseSeq) {
        // No history to compare with: a counter at or below ours is a
        // restarted daemon's (its lines start a new count); a higher one
        // continues ours, and the gap is what went unseen meanwhile.
        _rebaseSeq = false;
        if (known != null && seq > known + 1) {
          droppedLines += seq - known - 1;
        }
      } else if (known != null) {
        if (seq <= known) {
          if (known - seq > historyLimit) {
            // The counter jumped far back without a reconnect: a restarted
            // daemon. Re-read its history; this line is merged after it.
            _beginHistory();
            _pendingLive.addLast((e, receivedAt));
            return;
          }
          // Already in the feed (history overlap). The line still arrived
          // live, after any fetch in flight was served: a level change in it
          // outranks that fetch, whether or not the replay applied it.
          _noteLevelChange(e.source, e.message);
          return;
        }
        if (seq > known + 1) droppedLines += seq - known - 1;
      }
      _lastSeq = seq;
      _lastTs = e.ts;
    }
    _noteLevelChange(e.source, e.message);
    _appendFeed(_lineOf(seq, e.ts, e.level, e.source, e.message, receivedAt));
  }

  FeedLine _lineOf(
    int? seq,
    String ts,
    String level,
    String source,
    String message,
    DateTime? receivedAt,
  ) {
    final stamp = ts.isEmpty ? null : DateTime.tryParse(ts);
    return FeedLine(
      stamp?.toLocal() ?? receivedAt ?? DateTime.now(),
      canonicalLogLevel(level),
      // A current daemon sends the bare message; only a legacy line (no
      // counter) still carries the core's level / uptime prefixes.
      seq == null ? normalizeFeedMessage(level, message) : message,
      seq: seq,
      source: source,
    );
  }

  /// Appends [line]; [counted] = false keeps it out of [feedTotal] (a
  /// history replacement, not lines that arrived).
  void _appendFeed(FeedLine line, {bool counted = true}) {
    feed.addLast(line);
    if (counted) feedTotal++;
    while (feed.length > feedCap) {
      feed.removeFirst();
    }
    _markFeedDirty();
  }

  /// Schedules one coalesced [feedChanges] notification.
  void _markFeedDirty() {
    if (_feedTimer != null || _disposed) return;
    _feedTimer = Timer(feedNotifyInterval, () {
      _feedTimer = null;
      if (!_disposed) _feedRev.value++;
    });
  }

  /// Empties the Logs page view (and its dropped-lines counter). Local only:
  /// the daemon's log files are untouched, and lines already cleared are not
  /// brought back by a reconnect to the same daemon.
  void clearFeed() {
    feed.clear();
    droppedLines = 0;
    _feedTimer?.cancel();
    _feedTimer = null;
    _feedRev.value++;
  }

  /// Reads the daemon's update verdict, non-fatally: an old daemon answers
  /// the verb with an error ("no update support") and a transient failure
  /// changes nothing — [updateStatus] just keeps its last value (null on
  /// first run).
  Future<void> _refreshUpdateStatus() async {
    final gen = _updateGen;
    try {
      final st = await client.checkUpdate();
      if (_disposed) return;
      _storeUpdateReply(st, gen);
      notifyListeners();
    } on ClientException {
      // No update support (or the daemon went away mid-request).
    }
  }

  /// Stores an update verb's reply issued at [gen]. When `update_progress`
  /// events arrived while the request was in flight they are fresher than
  /// the reply's download snapshot (the event stream always ends on the
  /// terminal state; the reply is a moment in between), so the reply's
  /// progress triplet yields to what the events already applied.
  void _storeUpdateReply(UpdateStatus st, int gen) {
    final cur = updateStatus;
    if (gen == _updateGen || cur == null) {
      updateStatus = st;
      return;
    }
    updateStatus = st.withProgress(
      state: cur.downloadState,
      received: cur.downloadReceived,
      total: cur.downloadTotal,
    );
  }

  // ---- explicit update actions (Settings "Check now", the banner buttons) --

  /// "Check now": a forced synchronous check; the reply replaces
  /// [updateStatus].
  Future<void> checkForUpdates() =>
      _updateAction('Update check', () => client.checkUpdate(force: true));

  /// "Download": the daemon starts the installer download; progress then
  /// arrives as `update_progress` events.
  Future<void> startUpdateDownload() =>
      _updateAction('Download', client.downloadUpdate);

  /// "Install": the daemon re-verifies the download and hands back the
  /// installer path, which THIS client launches (Windows). The installer will
  /// kill the client itself, so nothing here quits pre-emptively; [updating]
  /// is raised just before the launch and dropped again if the launch fails.
  /// One installer at a time: while [updating] (the launched setup may still
  /// sit at its UAC prompt) a second Install is ignored rather than spawning
  /// a second setup.
  Future<void> applyUpdate() async {
    if (updating) return;
    await _updateAction('Install', () async {
      final st = await client.applyUpdate();
      updateStatus = st;
      final path = st.setupPath;
      if (st.downloadState != 'verified' || path == null || path.isEmpty) {
        throw const UpdateLaunchError(
          'the daemon did not hand back a verified installer',
        );
      }
      _beginUpdating(st);
      try {
        await launchInstaller(path);
      } on Object {
        _endUpdating(); // no installer is coming — drop the state, then report
        rethrow;
      }
      return st;
    });
  }

  /// Asks the shell to run the Install flow (consent dialog + [applyUpdate])
  /// on behalf of a caller with no widget context — the tray entry.
  void requestInstall() {
    installRequested = true;
    notifyListeners();
  }

  /// Claims a pending [requestInstall]; true exactly once per request.
  bool takeInstallRequest() {
    if (!installRequested) return false;
    installRequested = false;
    return true;
  }

  /// Runs one explicit update action under the busy guard: the reply
  /// replaces [updateStatus]; a failure lands in [lastUpdateCheckError] as
  /// `<what> failed: <message>`.
  Future<void> _updateAction(
    String what,
    Future<UpdateStatus> Function() action,
  ) async {
    if (updateBusy) return;
    updateBusy = true;
    lastUpdateCheckError = null;
    notifyListeners();
    final gen = _updateGen;
    try {
      final st = await action();
      if (_disposed) return;
      _storeUpdateReply(st, gen);
    } on ClientException catch (e) {
      lastUpdateCheckError = '$what failed: ${e.message}';
    } on UpdateLaunchError catch (e) {
      lastUpdateCheckError = '$what failed: ${e.message}';
    } finally {
      // Whatever happened, the buttons must come back.
      if (!_disposed) {
        updateBusy = false;
        notifyListeners();
      }
    }
  }

  /// Hides the banner for the version currently offered (until relaunch).
  void dismissUpdate() {
    dismissedUpdateVersion = updateStatus?.latestVersion;
    notifyListeners();
  }

  void _beginUpdating(UpdateStatus applied) {
    updating = true;
    // The status poll may not have answered yet (its first reply is dropped
    // when a state event lands first); the apply reply's current_version is
    // the same build's string, so it is a valid baseline too.
    _updatingFrom = daemonVersion ?? applied.currentVersion;
    _updatingTimer?.cancel();
    _updatingTimer = Timer(_updatingTimeout, () {
      if (_disposed || !updating) return;
      _endUpdating();
      notifyListeners();
    });
    notifyListeners();
  }

  void _endUpdating() {
    updating = false;
    _updatingFrom = null;
    _updatingTimer?.cancel();
    _updatingTimer = null;
  }

  Future<void> _pollStatus() async {
    if (_disposed) return;
    final gen = ++_statusGen;
    try {
      final reply = await client.status();
      // Drop a stale response: a newer poll (a periodic tick or an explicit
      // refreshStatus) was issued while this one was in flight, so its result
      // reflects daemon state at least as fresh as ours — never let this older
      // response clobber it.
      if (_disposed || gen != _statusGen) return;
      switch (reply) {
        case RunningResponse():
          entries = reply.entries;
          active = reply.active ?? active;
          activeNodeLive = reply.activeNodeLive;
          routingWarnings = reply.routingWarnings;
          activeNodeLiveId = reply.activeNodeLiveId;
          daemonVersion = reply.daemonVersion;
        case IdleResponse():
          entries = const [];
          active = null;
          activeNodeLive = activeNodeLiveId = null;
          routingWarnings = const [];
          daemonVersion = reply.daemonVersion;
        default:
          return;
      }
      // The restarted daemon answers with its new build: the update landed.
      // Without a known baseline (or a version in the reply) only the safety
      // timeout ends it — any answered poll must not drop the flag while the
      // installer is still at its UAC prompt.
      final from = _updatingFrom;
      final now = daemonVersion;
      if (updating &&
          from != null &&
          from.isNotEmpty &&
          now != null &&
          now != from) {
        _endUpdating();
      }
      notifyListeners();
    } on ClientException {
      // The subscribe loop owns connectivity reporting; a failed poll on
      // its own is not news.
    }
  }

  /// Forces a status re-read (after activate/stop/switch).
  Future<void> refreshStatus() => _pollStatus();

  @override
  void dispose() {
    _disposed = true;
    _events?.cancel();
    _retry?.cancel();
    _poll?.cancel();
    _updatingTimer?.cancel();
    _feedTimer?.cancel();
    _feedRev.dispose();
    _recordingLevel.dispose();
    super.dispose();
  }
}
