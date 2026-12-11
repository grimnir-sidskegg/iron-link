import 'dart:io';

import 'package:file_selector/file_selector.dart';
import 'package:material_ui/material_ui.dart';

import '../app/session.dart';
import '../ipc/client.dart';
import 'app.dart';
import 'theme/app_colors.dart';
import 'theme/app_typography.dart';
import 'widgets/iron_widgets.dart';

/// Asks the user where to save a file; null when cancelled.
typedef SavePathPicker = Future<String?> Function(String suggestedName);

/// Writes [text] to [path].
typedef TextFileWriter = Future<void> Function(String path, String text);

Future<String?> _pickWithDialog(String suggestedName) async {
  final location = await getSaveLocation(
    suggestedName: suggestedName,
    acceptedTypeGroups: const [
      XTypeGroup(label: 'Log / text', extensions: ['log', 'txt']),
    ],
  );
  return location?.path;
}

Future<void> _writeFile(String path, String text) =>
    File(path).writeAsString(text);

/// The daemon's complete on-disk log as fetched by [fetchFullDaemonLog]:
/// `listed` files announced, `files` saved, `skipped` rotated away mid-read.
typedef FullDaemonLog = ({String text, int listed, int files, int skipped});

/// Reads every rotated log file the daemon keeps, oldest → newest, chunk by
/// chunk (`log_files`, then `log_read` from offset 0 until `eof`), and
/// concatenates them. A file that vanishes mid-read (rotated away — the
/// daemon answers `error`) is skipped and counted in `skipped`. [onProgress]
/// gets the bytes read so far and the total the file list announced.
///
/// Throws whatever `log_files` throws — a [DaemonError] from a daemon without
/// the verb — and a [DaemonUnreachable] / [ProtocolError] at any point.
Future<FullDaemonLog> fetchFullDaemonLog(
  DaemonClient client, {
  void Function(int read, int total)? onProgress,
}) async {
  final files = await client.logFiles();
  final total = files.fold<int>(0, (sum, f) => sum + f.size);
  final out = StringBuffer();
  var read = 0;
  var saved = 0;
  var skipped = 0;
  for (final f in files) {
    final part = StringBuffer();
    var offset = 0;
    try {
      while (true) {
        final chunk = await client.logRead(f.name, offset: offset);
        part.write(chunk.data);
        if (chunk.nextOffset > offset) read += chunk.nextOffset - offset;
        onProgress?.call(read, total);
        // A reply that does not advance would loop forever: stop there.
        if (chunk.eof || chunk.nextOffset <= offset) break;
        offset = chunk.nextOffset;
      }
    } on DaemonError {
      skipped++;
      continue;
    }
    out.write(part);
    if (part.isNotEmpty && !part.toString().endsWith('\n')) out.writeln();
    saved++;
  }
  return (
    text: out.toString(),
    listed: files.length,
    files: saved,
    skipped: skipped,
  );
}

/// `YYYY-MM-DDTHH:MM:SS.mmm±HH:MM` — ISO 8601 with milliseconds and the
/// local zone offset, for the feed fallback export.
String isoWithOffset(DateTime d) {
  String p(int n, [int w = 2]) => n.toString().padLeft(w, '0');
  final off = d.timeZoneOffset;
  final sign = off.isNegative ? '-' : '+';
  final mins = off.inMinutes.abs();
  return '${p(d.year, 4)}-${p(d.month)}-${p(d.day)}T${p(d.hour)}:'
      '${p(d.minute)}:${p(d.second)}.${p(d.millisecond, 3)}'
      '$sign${p(mins ~/ 60)}:${p(mins % 60)}';
}

/// The feed as text, one `<ISO time>  <LEVEL>  <source>  <message>` line
/// each — the export of last resort against a daemon that cannot serve its
/// log files.
String feedAsText(Iterable<FeedLine> lines) {
  final buffer = StringBuffer();
  for (final l in lines) {
    final source = l.source.isEmpty ? '-' : l.source;
    buffer.writeln(
      '${isoWithOffset(l.at)}  '
      '${l.level.toUpperCase().padRight(5)}  ${source.padRight(8)}  '
      '${l.message}',
    );
  }
  return buffer.toString();
}

/// The daemon's unified log (daemon + both cores) at the level set in
/// Settings: prefilled from the daemon's history, then live. The view is
/// bounded ([DaemonSession.feedCap]); Download fetches the complete log files
/// from the daemon instead. A level selector and a text filter narrow the
/// view; Pause freezes it (scrolling up pauses too) and Follow resumes at
/// the newest line.
class LogsPage extends StatefulWidget {
  const LogsPage({
    super.key,
    required this.session,
    this.pickSavePath = _pickWithDialog,
    this.writeFile = _writeFile,
    this.onOpenSettings,
  });

  final DaemonSession session;

  /// The save dialog; injected in tests.
  final SavePathPicker pickSavePath;

  /// The file write; injected in tests.
  final TextFileWriter writeFile;

  /// Opens the Settings page (where the recording level is set); null hides
  /// the shortcut.
  final VoidCallback? onOpenSettings;

  @override
  State<LogsPage> createState() => _LogsPageState();
}

class _LogsPageState extends State<LogsPage> {
  final _searchController = TextEditingController();
  final _scroll = ScrollController();
  String _query = '';

  /// The most verbose level the user chose to show (rank, see
  /// [logLevelRank]); 3 = everything the daemon records. What is shown is
  /// this capped at the recording level ([_shownRank]), so the choice comes
  /// back by itself when the recording level is raised again.
  int _maxRank = 3;

  static const _levels = ['error', 'warn', 'info', 'debug'];

  /// The recording level's rank; debug (3) while unknown.
  int get _recordingRank {
    final level = widget.session.recordingLevel.value;
    return level == null ? 3 : logLevelRank(level);
  }

  /// The display filter in effect: the choice, capped at what is recorded.
  int get _shownRank => _maxRank < _recordingRank ? _maxRank : _recordingRank;

  /// The frozen view while paused; null when following.
  List<FeedLine>? _frozen;

  /// [DaemonSession.feedTotal] at the moment of pausing.
  int _frozenTotal = 0;

  bool _downloading = false;
  int _read = 0;
  int _total = 0;

  bool get _paused => _frozen != null;

  /// The pause came from scrolling away (not the Pause button): only such a
  /// pause ends by scrolling back to the newest line.
  bool _pausedByScroll = false;

  /// How far (px) from the newest line a scroll pauses the view.
  static const _pauseThreshold = 24.0;

  @override
  void initState() {
    super.initState();
    _scroll.addListener(_onScroll);
  }

  @override
  void dispose() {
    _searchController.dispose();
    _scroll.dispose();
    super.dispose();
  }

  /// Scrolling away from the newest line (wheel, drag, keyboard alike — the
  /// list is reversed, so offset 0 is the newest) freezes the view so it
  /// stays put while lines keep arriving; scrolling back to it follows again.
  /// A Pause pressed explicitly stays until Follow (bouncing scroll physics
  /// overscroll past the newest line on a mere nudge).
  void _onScroll() {
    final pixels = _scroll.position.pixels;
    if (!_paused && pixels > _pauseThreshold) {
      _pause(byScroll: true);
    } else if (_paused && _pausedByScroll && pixels <= 0) {
      _follow();
    }
  }

  void _pause({bool byScroll = false}) {
    if (_paused) return;
    setState(() {
      _pausedByScroll = byScroll;
      _frozen = List.of(widget.session.feed);
      _frozenTotal = widget.session.feedTotal;
    });
  }

  void _follow() {
    setState(() => _frozen = null);
    if (_scroll.hasClients && _scroll.position.pixels != 0) _scroll.jumpTo(0);
  }

  /// Saves the daemon's COMPLETE log (every rotated file, oldest → newest)
  /// to a file the user picks. A daemon without the log-file verbs (or
  /// without any file) gets the in-memory feed saved instead.
  Future<void> _download() async {
    final path = await widget.pickSavePath(
      'iron-link-logs-${_utcStamp(DateTime.now().toUtc())}.log',
    );
    if (path == null || !mounted) return; // cancelled
    setState(() {
      _downloading = true;
      _read = _total = 0;
    });
    try {
      FullDaemonLog? full;
      try {
        full = await fetchFullDaemonLog(
          widget.session.client,
          onProgress: (read, total) {
            if (mounted) {
              setState(() {
                _read = read;
                _total = total;
              });
            }
          },
        );
      } on DaemonError {
        full = null; // an older daemon: no log files to fetch
      }
      if (full == null || full.files == 0) {
        final lines = List<FeedLine>.of(widget.session.feed);
        await widget.writeFile(path, feedAsText(lines));
        final why = full == null
            ? 'This daemon cannot export its log files'
            : full.listed == 0
            ? 'The daemon has no log files yet'
            : 'All ${full.listed} log file(s) were rotated away during '
                  'the download';
        if (mounted) {
          showSnack(
            context,
            '$why; saved the ${lines.length} lines shown here to $path',
          );
        }
        return;
      }
      await widget.writeFile(path, full.text);
      if (mounted) {
        final skipped = full.skipped == 0
            ? ''
            : ' (${full.skipped} rotated away during the download)';
        showSnack(context, 'Saved ${full.files} log file(s)$skipped to $path');
      }
    } on ClientException catch (e) {
      if (mounted) {
        showSnack(context, 'Download failed: ${e.message}', error: true);
      }
    } on FileSystemException catch (e) {
      if (mounted) {
        showSnack(context, 'Could not save: ${e.message}', error: true);
      }
    } finally {
      if (mounted) setState(() => _downloading = false);
    }
  }

  /// `YYYYMMDDTHHMMSSZ` — a filename-safe UTC stamp for the suggested name.
  String _utcStamp(DateTime d) {
    String p(int n) => n.toString().padLeft(2, '0');
    return '${d.year}${p(d.month)}${p(d.day)}T'
        '${p(d.hour)}${p(d.minute)}${p(d.second)}Z';
  }

  /// `HH:MM:SS.mmm` local time for a row.
  String _clock(DateTime d) {
    String p(int n, [int w = 2]) => n.toString().padLeft(w, '0');
    return '${p(d.hour)}:${p(d.minute)}:${p(d.second)}.${p(d.millisecond, 3)}';
  }

  Color _levelColor(BuildContext context, String level) {
    final c = context.appColors;
    return switch (level) {
      'error' => c.logError,
      'warn' => c.logWarn,
      'info' => c.logInfo,
      _ => c.logTrace,
    };
  }

  bool _matches(FeedLine line, String q) =>
      line.message.toLowerCase().contains(q) ||
      line.level.contains(q) ||
      line.source.contains(q);

  /// sing-box opens a line with `[<connId> <age>] …`. Colour the numeric
  /// connection id (from the theme's connection palette) so a connection's
  /// lines are visually grouped; everything else renders in [dim].
  List<TextSpan> _logSpans(BuildContext context, String message) {
    final m = RegExp(r'^\[(\d+) ').firstMatch(message);
    if (m == null) return [TextSpan(text: message)];
    final id = m.group(1)!;
    return [
      const TextSpan(text: '['),
      TextSpan(
        text: id,
        style: TextStyle(
          color: context.appColors.connectionTint(id),
          fontWeight: FontWeight.w600,
        ),
      ),
      TextSpan(text: message.substring(1 + id.length)),
    ];
  }

  String get _downloadLabel {
    if (!_downloading) return 'Download';
    if (_total <= 0) return 'Downloading…';
    final pct = (_read * 100 ~/ _total).clamp(0, 100);
    return 'Downloading $pct%';
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: Listenable.merge([
        widget.session.feedChanges,
        widget.session.recordingLevel,
      ]),
      builder: (context, child) {
        final t = context.iron;
        final session = widget.session;
        final q = _query.toLowerCase();
        final source = _frozen ?? session.feed;
        final hasLines = session.feed.isNotEmpty;
        final lines = [
          for (final l in source)
            if (logLevelRank(l.level) <= _shownRank &&
                (q.isEmpty || _matches(l, q)))
              l,
        ];
        final newWhilePaused = _paused ? session.feedTotal - _frozenTotal : 0;
        return Column(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            // ---- Title + subtitle + header actions ----
            Padding(
              padding: const EdgeInsets.fromLTRB(24, 16, 24, 4),
              child: Row(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Expanded(
                    child: Column(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        Text('Logs', style: context.screenTitle),
                        const SizedBox(height: 2),
                        Text(
                          'Daemon and core output at the log level set in '
                          'Settings. Download saves the complete log.',
                          style: Theme.of(context).textTheme.bodyMedium
                              ?.copyWith(color: t.dim),
                        ),
                      ],
                    ),
                  ),
                  const SizedBox(width: 16),
                  IronButton(
                    label: _paused
                        ? (newWhilePaused > 0
                              ? 'Follow ($newWhilePaused new)'
                              : 'Follow')
                        : 'Pause',
                    icon: _paused
                        ? Icons.vertical_align_bottom_rounded
                        : Icons.pause_rounded,
                    accent: _paused,
                    onPressed: _paused ? _follow : () => _pause(),
                  ),
                  const SizedBox(width: 8),
                  IronButton(
                    label: _downloadLabel,
                    icon: Icons.download_rounded,
                    onPressed: _downloading ? null : _download,
                  ),
                  const SizedBox(width: 8),
                  Tooltip(
                    message:
                        'Clear this view. The daemon\'s log files are '
                        'kept and Download still saves them.',
                    child: IronButton(
                      label: 'Clear',
                      icon: Icons.clear_all,
                      onPressed: hasLines
                          ? () {
                              session.clearFeed();
                              if (_paused) _follow();
                            }
                          : null,
                    ),
                  ),
                ],
              ),
            ),
            // ---- Level selector + filter + counters ----
            Padding(
              padding: const EdgeInsets.fromLTRB(24, 8, 24, 10),
              child: Row(
                children: [
                  _levelMenu(context),
                  const SizedBox(width: 8),
                  _recordingHint(context),
                  const SizedBox(width: 10),
                  Expanded(child: _filterField(context)),
                  if (session.droppedLines > 0) ...[
                    const SizedBox(width: 10),
                    Tooltip(
                      message:
                          'Lines the daemon logged that this view never '
                          'received (it could not keep up, or they were '
                          'logged while disconnected). Download has them.',
                      child: IronTag(
                        '${session.droppedLines} dropped',
                        color: context.appColors.warning,
                        icon: Icons.warning_amber_rounded,
                      ),
                    ),
                  ],
                ],
              ),
            ),
            // ---- The console: deepest surface, mono lines ----
            Expanded(
              child: Padding(
                padding: const EdgeInsets.fromLTRB(24, 0, 24, 88),
                child: IronCard(
                  color: t.sidebar,
                  radius: 14,
                  padding: const EdgeInsets.symmetric(
                    horizontal: 12,
                    vertical: 8,
                  ),
                  child: lines.isEmpty
                      ? Center(
                          child: Text(
                            source.isEmpty
                                ? 'No log lines yet.'
                                : 'No lines match the filter.',
                            style: Theme.of(context).textTheme.bodyMedium
                                ?.copyWith(color: t.dim),
                          ),
                        )
                      : ListView.builder(
                          controller: _scroll,
                          reverse: true,
                          padding: const EdgeInsets.symmetric(vertical: 4),
                          itemCount: lines.length,
                          itemBuilder: (context, i) =>
                              _row(context, lines[lines.length - 1 - i]),
                        ),
                ),
              ),
            ),
          ],
        );
      },
    );
  }

  /// `Show: <level> ▾` — the display filter; a click opens the four levels,
  /// those more verbose than the recording level disabled (no such lines).
  Widget _levelMenu(BuildContext context) {
    final t = context.iron;
    final recording = _recordingRank;
    return PopupMenuButton<int>(
      key: const ValueKey('logs-level-menu'),
      tooltip: 'The most verbose level shown',
      initialValue: _shownRank,
      onSelected: (v) => setState(() => _maxRank = v),
      itemBuilder: (context) => [
        for (var rank = 0; rank < _levels.length; rank++)
          PopupMenuItem<int>(
            value: rank,
            enabled: rank <= recording,
            child: Text(_levels[rank]),
          ),
      ],
      child: Container(
        padding: const EdgeInsets.fromLTRB(12, 9, 8, 9),
        decoration: BoxDecoration(
          color: t.raised,
          borderRadius: BorderRadius.circular(11),
          border: Border.all(color: t.border),
        ),
        child: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            Text(
              'Show: ${_levels[_shownRank]}',
              style: TextStyle(
                fontSize: 13,
                fontWeight: FontWeight.w600,
                color: t.text,
              ),
            ),
            const SizedBox(width: 2),
            Icon(Icons.arrow_drop_down_rounded, size: 20, color: t.dim),
          ],
        ),
      ),
    );
  }

  /// `Recording: <level>` — the daemon's log level (Settings); a click opens
  /// Settings. Hidden while the level is unknown.
  Widget _recordingHint(BuildContext context) {
    final level = widget.session.recordingLevel.value;
    if (level == null) return const SizedBox.shrink();
    final t = context.iron;
    final open = widget.onOpenSettings;
    return Tooltip(
      message: 'The level the daemon records, set in Settings',
      child: InkWell(
        onTap: open,
        borderRadius: BorderRadius.circular(8),
        child: Padding(
          padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 6),
          child: Text(
            'Recording: $level',
            style: TextStyle(
              fontSize: 12.5,
              color: t.dim,
              decoration: open == null ? null : TextDecoration.underline,
              decorationColor: t.faint,
            ),
          ),
        ),
      ),
    );
  }

  Widget _row(BuildContext context, FeedLine line) {
    final t = context.iron;
    return Padding(
      padding: const EdgeInsets.symmetric(vertical: 1.5),
      child: Row(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Text(_clock(line.at), style: context.mono(12, color: t.faint)),
          const SizedBox(width: 10),
          SizedBox(
            width: 46,
            child: Text(
              line.level,
              style: context.mono(
                12,
                weight: FontWeight.w600,
                color: _levelColor(context, line.level),
              ),
            ),
          ),
          const SizedBox(width: 6),
          SizedBox(
            width: 64,
            child: Text(
              line.source,
              maxLines: 1,
              overflow: TextOverflow.clip,
              style: context.mono(11, color: t.faint),
            ),
          ),
          const SizedBox(width: 6),
          Expanded(
            child: SelectableText.rich(
              TextSpan(
                style: context.mono(12, color: t.dim),
                children: _logSpans(context, line.message),
              ),
            ),
          ),
        ],
      ),
    );
  }

  Widget _filterField(BuildContext context) {
    final t = context.iron;
    return SizedBox(
      height: 40,
      child: TextField(
        controller: _searchController,
        style: context.monoBodySmall,
        decoration: InputDecoration(
          isDense: true,
          filled: true,
          fillColor: t.raised,
          prefixIcon: Icon(Icons.search, size: 18, color: t.faint),
          hintText: 'Filter…',
          hintStyle: TextStyle(color: t.faint),
          enabledBorder: OutlineInputBorder(
            borderRadius: BorderRadius.circular(11),
            borderSide: BorderSide(color: t.border),
          ),
          focusedBorder: OutlineInputBorder(
            borderRadius: BorderRadius.circular(11),
            borderSide: BorderSide(color: t.accent),
          ),
          border: OutlineInputBorder(
            borderRadius: BorderRadius.circular(11),
            borderSide: BorderSide(color: t.border),
          ),
          suffixIcon: _query.isEmpty
              ? null
              : IconButton(
                  tooltip: 'Clear filter',
                  icon: Icon(Icons.close, size: 18, color: t.dim),
                  onPressed: () {
                    _searchController.clear();
                    setState(() => _query = '');
                  },
                ),
        ),
        onChanged: (v) => setState(() => _query = v),
      ),
    );
  }
}
