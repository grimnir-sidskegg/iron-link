/// The last lines of the daemon's log for the daemon-down banner, read only
/// where the unprivileged client may read them without elevation.
///
/// Where the daemon logs:
///
/// * Linux service: the journal (`journalctl -u iron-link`; readable for the
///   systemd-journal / adm / wheel groups, distro-dependent) and
///   /var/log/iron-link (root, 0750 — not readable).
/// * macOS service: /Library/Logs/iron-link (root:wheel 0750 — not
///   readable), daemon-*.log plus launchd's stderr.log.
/// * Windows service: %ProgramData%\iron-link\logs (SYSTEM + Administrators
///   only — not readable from an unelevated client).
/// * A non-root dev run: the per-user dir (~/.local/state/iron-link/logs,
///   ~/Library/Logs/iron-link, %LocalAppData%\iron-link\logs) — readable.
///
/// The logs hold the user's browsing history, so this never asks for a
/// password and never touches their permissions: an unreadable log is a
/// [LogTail] without lines and with a [LogTail.reason].
library;

import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'open_url.dart';
import 'process_spawner.dart';

/// What [readDaemonLogTail] found. [lines] is empty when nothing could be
/// read; [reason] then says why.
class LogTail {
  const LogTail(this.lines, {this.source = '', this.reason});

  const LogTail.none(String this.reason) : lines = const [], source = '';

  /// Oldest first, ANSI-stripped, at most the requested count.
  final List<String> lines;

  /// Where the lines came from: a file path or the command.
  final String source;

  final String? reason;

  bool get hasLines => lines.isNotEmpty;
}

/// The banner shows this many lines.
const defaultLogTailLines = 30;

/// A journalctl run answers in well under a second; a wedged journal must not
/// hold the banner.
const _journalTimeout = Duration(seconds: 3);

/// Enough bytes from a file's end for [defaultLogTailLines] long lines,
/// without reading a whole (up to megabytes) log file.
const _tailBytes = 64 * 1024;

/// The journalctl argv; `-o cat` because the daemon's own lines carry their
/// timestamp already. No `-q`: it would also silence the no-access hint.
List<String> journalctlArgs(int lines) => [
  '-u',
  'iron-link.service',
  '-n',
  '$lines',
  '--no-pager',
  '-o',
  'cat',
];

/// The daemon's log directories on [host]: the system one (the service's)
/// and the per-user fallback a non-root run writes to. Mirrors
/// daemon-go/cmd/iron-link-daemon/logdir_*.go.
({String? system, String? user}) daemonLogDirs(
  HostOs host,
  Map<String, String> env,
) {
  String? under(String? base, List<String> parts, String sep) =>
      base == null || base.isEmpty ? null : [base, ...parts].join(sep);
  final home = env['HOME'];
  return switch (host) {
    HostOs.linux => (
      system: '/var/log/iron-link',
      user: (env['XDG_STATE_HOME'] ?? '').isNotEmpty
          ? '${env['XDG_STATE_HOME']}/iron-link/logs'
          : under(home, ['.local', 'state', 'iron-link', 'logs'], '/'),
    ),
    HostOs.macos => (
      system: '/Library/Logs/iron-link',
      user: under(home, ['Library', 'Logs', 'iron-link'], '/'),
    ),
    HostOs.windows => (
      system: under(env['ProgramData'], ['iron-link', 'logs'], r'\'),
      user: under(env['LOCALAPPDATA'], ['iron-link', 'logs'], r'\'),
    ),
    HostOs.other => (system: null, user: null),
  };
}

/// Reads the last [maxLines] lines of the daemon log on [host] without
/// elevation, or says why it cannot.
///
/// Linux asks the journal first (the service logs there through its
/// stderr). Then the log files: the system dir when readable; the per-user
/// dir only when no system dir exists — once a service has run, the
/// per-user files are leftovers of an old dev run and would mislead.
/// [dirs] replaces [daemonLogDirs] (tests).
Future<LogTail> readDaemonLogTail({
  HostOs? host,
  ProcessRunner run = Process.run,
  Map<String, String>? environment,
  ({String? system, String? user})? dirs,
  int maxLines = defaultLogTailLines,
}) async {
  final h = host ?? HostOs.current;
  final env = environment ?? Platform.environment;
  final reasons = <String>[];
  if (h == HostOs.linux) {
    final j = await readJournalTail(run: run, maxLines: maxLines);
    if (j.hasLines) return j;
    reasons.add(j.reason ?? 'the journal has no iron-link lines');
  }
  final d = dirs ?? daemonLogDirs(h, env);
  if (d.system == null && d.user == null) {
    return const LogTail.none('no daemon log location on this platform');
  }
  final sys = d.system;
  if (sys != null && await Directory(sys).exists()) {
    final t = await readLogDirTail(
      sys,
      maxLines: maxLines,
      stderrLog: h == HostOs.macos,
    );
    if (t.hasLines) return t;
    reasons.add(t.reason!);
    return LogTail.none(reasons.join('; '));
  }
  final user = d.user;
  if (user != null) {
    final t = await readLogDirTail(user, maxLines: maxLines);
    if (t.hasLines) return t;
    reasons.add(t.reason!);
  }
  return LogTail.none(reasons.join('; '));
}

/// `journalctl -u iron-link` as the calling user. Without journal access it
/// exits 0 with "-- No entries --" and a hint on stderr (or, on some
/// setups, "No journal files were opened due to insufficient permissions");
/// both are a reason, never lines.
Future<LogTail> readJournalTail({
  ProcessRunner run = Process.run,
  int maxLines = defaultLogTailLines,
}) async {
  const source = 'journalctl -u iron-link';
  final ProcessResult r;
  try {
    r = await run(
      'journalctl',
      journalctlArgs(maxLines),
    ).timeout(_journalTimeout);
  } on ProcessException {
    return const LogTail.none('journalctl is not available');
  } on TimeoutException {
    return const LogTail.none('journalctl did not answer in time');
  }
  final err = '${r.stderr}';
  final low = err.toLowerCase();
  if (low.contains('not seeing messages from other users') ||
      low.contains('insufficient permissions') ||
      low.contains('permission denied')) {
    return const LogTail.none('this user cannot read the system journal');
  }
  if (r.exitCode != 0) {
    return LogTail.none('journalctl exited ${r.exitCode}');
  }
  final lines = _clean(LineSplitter.split('${r.stdout}'))
      .where((l) => !l.startsWith('-- '))
      .toList();
  if (lines.isEmpty) {
    return const LogTail.none('the journal has no iron-link lines');
  }
  return LogTail(_last(lines, maxLines), source: source);
}

/// The canonical rotating file name (logs/files.go):
/// `daemon-<UTC start>[-<n>].log`. Plain string order is wrong for it (`…Z-1.log` sorts before
/// `…Z.log`, `-10` before `-2`), so files are ordered by (start, n).
final _logName = RegExp(r'^daemon-(\d{8}T\d{6}Z)(?:-([1-9]\d{0,5}))?\.log$');

/// The newest daemon-*.log among [names], or null when there is none.
String? newestLogName(Iterable<String> names) {
  String? best;
  (String, int)? bestKey;
  for (final n in names) {
    final m = _logName.firstMatch(n);
    if (m == null) continue;
    final key = (m[1]!, int.parse(m[2] ?? '0'));
    if (bestKey == null ||
        key.$1.compareTo(bestKey.$1) > 0 ||
        (key.$1 == bestKey.$1 && key.$2 > bestKey.$2)) {
      best = n;
      bestKey = key;
    }
  }
  return best;
}

/// The last [maxLines] lines of the newest daemon log in [dir]. With
/// [stderrLog] (macOS) a non-empty stderr.log beside it — the launchd
/// capture of what bypassed the logger, Go runtime panics — takes up to a
/// third of the lines after a separator. An unreadable dir or file is a
/// reason, not an error.
Future<LogTail> readLogDirTail(
  String dir, {
  int maxLines = defaultLogTailLines,
  bool stderrLog = false,
}) async {
  final sep = Platform.pathSeparator;
  final List<String> names;
  try {
    names = await Directory(dir)
        .list(followLinks: false)
        .map((e) => e.path.substring(e.path.lastIndexOf(sep) + 1))
        .toList();
  } on FileSystemException catch (e) {
    return LogTail.none(
      _denied(e) ? '$dir is not readable by this user' : 'cannot list $dir',
    );
  }
  final newest = newestLogName(names);
  final hasStderr = stderrLog && names.contains('stderr.log');
  if (newest == null && !hasStderr) {
    return LogTail.none('no daemon log in $dir');
  }
  try {
    var main = newest == null
        ? <String>[]
        : await _tailFile('$dir$sep$newest', maxLines);
    final extra = hasStderr
        ? await _tailFile('$dir${sep}stderr.log', (maxLines / 3).ceil())
        : <String>[];
    if (extra.isNotEmpty) {
      main = _last(main, maxLines - extra.length - 1);
      main = [...main, '==> stderr.log <==', ...extra];
    }
    if (main.isEmpty) return LogTail.none('the daemon log in $dir is empty');
    return LogTail(
      main,
      source: newest == null ? '$dir${sep}stderr.log' : '$dir$sep$newest',
    );
  } on FileSystemException catch (e) {
    return LogTail.none(
      _denied(e)
          ? 'the daemon log in $dir is not readable by this user'
          : 'cannot read the daemon log in $dir',
    );
  }
}

/// EACCES / EPERM on POSIX, ERROR_ACCESS_DENIED on Windows.
bool _denied(FileSystemException e) =>
    e is PathAccessException || const {1, 5, 13}.contains(e.osError?.errorCode);

/// The last [n] lines of [path], reading at most [_tailBytes] from its end.
Future<List<String>> _tailFile(String path, int n) async {
  final f = await File(path).open();
  try {
    final len = await f.length();
    final start = len > _tailBytes ? len - _tailBytes : 0;
    await f.setPosition(start);
    final bytes = await f.read(len - start);
    var lines = LineSplitter.split(utf8.decode(bytes, allowMalformed: true))
        .toList();
    // The first line is cut mid-way when the read began inside the file.
    if (start > 0 && lines.isNotEmpty) lines = lines.sublist(1);
    return _last(_clean(lines).toList(), n);
  } finally {
    await f.close();
  }
}

/// CSI sequences (colours: `ESC[36m`, `ESC[38;5;156m`) and OSC sequences.
final _ansi = RegExp(
  r'\x1B(?:\[[0-?]*[ -/]*[@-~]|\][^\x07\x1B]*(?:\x07|\x1B\\)|[@-Z\\-_])',
);

/// Strips ANSI escape codes (sing-box colours its lines).
String stripAnsi(String s) => s.replaceAll(_ansi, '');

Iterable<String> _clean(Iterable<String> lines) =>
    lines.map((l) => stripAnsi(l).trimRight()).where((l) => l.isNotEmpty);

List<String> _last(List<String> lines, int n) => n <= 0
    ? const []
    : (lines.length <= n ? lines : lines.sublist(lines.length - n));
