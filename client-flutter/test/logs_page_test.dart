/// Widget tests for the Logs page: the level selector and text filter narrow
/// the view, Pause freezes it and counts what arrived meanwhile, the
/// dropped-lines counter shows up on a counter gap, and Download fetches the
/// daemon's complete log files (skipping one rotated away mid-download), or
/// falls back to the shown lines against a daemon without the verbs.
library;

import 'dart:async';

// ignore: deprecated_member_use
import 'package:material_ui/material_ui.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/gestures.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/app/session.dart';
import 'package:iron_link_flutter/src/ipc/client.dart';
import 'package:iron_link_flutter/src/ui/logs_page.dart';
import 'package:iron_link_flutter/src/wire/wire.dart';

class _LogClient extends DaemonClient {
  _LogClient() : super(endpoint: '/dev/null');

  final events = StreamController<Event>();
  List<LogLine> history = const [];

  /// `log_files` reply; null = an older daemon without the verb.
  List<LogFileInfo>? files;

  /// Per file: the chunks served in order; a missing file answers `error`.
  Map<String, List<LogChunk>> chunks = {};

  /// Held open by a test to observe the in-flight state.
  Completer<void>? gate;
  final List<String> calls = [];

  @override
  Stream<Event> subscribe() => events.stream;

  @override
  Future<Response> status() async => const IdleResponse();

  @override
  Future<UpdateStatus> checkUpdate({bool force = false}) async =>
      throw const DaemonError('unimplemented verb');

  @override
  Future<List<LogLine>> logHistory({int? limit}) async => history;

  /// The daemon's `settings.log_level` (what it records).
  String recording = 'debug';

  @override
  Future<Settings> getSettings() async => Settings(logLevel: recording);

  @override
  Future<List<LogFileInfo>> logFiles() async {
    calls.add('log_files');
    final f = files;
    if (f == null) throw const DaemonError('unimplemented verb');
    return f;
  }

  @override
  Future<LogChunk> logRead(String file, {int offset = 0}) async {
    calls.add('log_read $file@$offset');
    await gate?.future;
    final list = chunks[file];
    if (list == null) throw DaemonError('no such log file: $file');
    return list.firstWhere((c) => c.offset == offset);
  }
}

LogLine _line(int seq, String level, String source, String message) => LogLine(
  seq: seq,
  ts: '2026-12-10T10:15:0$seq.123Z',
  level: level,
  source: source,
  message: message,
);

final _history = [
  _line(1, 'error', 'sing-box', 'dial tcp 198.51.100.7:443: i/o timeout'),
  _line(2, 'warn', 'xray', 'failed to find an available destination'),
  _line(3, 'info', 'daemon', 'activate: profile "Home"'),
  _line(4, 'debug', 'sing-box', 'dns: exchanged example.com'),
];

/// Finds a log row by (part of) its message.
Finder _row(String text) => find.byWidgetPredicate(
  (w) =>
      w is SelectableText &&
      (w.textSpan?.toPlainText().contains(text) ?? false),
);

class _Harness {
  _Harness(this.client, this.session, this.saved, this.settingsOpened);

  final _LogClient client;
  final DaemonSession session;
  final Map<String, String> saved;
  final List<void> settingsOpened;
}

Future<_Harness> _pump(WidgetTester tester, {_LogClient? client}) async {
  tester.view.physicalSize = const Size(1400, 900);
  tester.view.devicePixelRatio = 1;
  addTearDown(tester.view.reset);
  final c = client ?? (_LogClient()..history = _history);
  final session = DaemonSession(c)..start();
  final saved = <String, String>{};
  final settingsOpened = <void>[];
  await tester.pumpWidget(
    MaterialApp(
      home: Scaffold(
        body: LogsPage(
          session: session,
          pickSavePath: (name) async => '/out/$name',
          writeFile: (path, text) async => saved[path] = text,
          onOpenSettings: () => settingsOpened.add(null),
        ),
      ),
    ),
  );
  c.events.add(const StateEvent());
  await tester.pump(); // connect → log_history
  await tester.pump(DaemonSession.feedNotifyInterval * 2);
  return _Harness(c, session, saved, settingsOpened);
}

/// Stops the session's timers before the test ends.
Future<void> _done(WidgetTester tester, _Harness h) async {
  await tester.pumpWidget(const SizedBox());
  h.session.dispose();
}

Future<void> _live(
  WidgetTester tester,
  _Harness h,
  List<LogEvent> events,
) async {
  for (final e in events) {
    h.client.events.add(e);
  }
  await tester.pump();
  await tester.pump(DaemonSession.feedNotifyInterval * 2);
}

/// Opens the level menu by a click and picks [level].
Future<void> _pick(WidgetTester tester, String level) async {
  await tester.tap(find.byKey(const ValueKey('logs-level-menu')));
  await tester.pumpAndSettle();
  await tester.tap(find.text(level).last);
  await tester.pumpAndSettle();
}

/// The menu entry for [level] (the menu must be open).
PopupMenuItem<int> _entry(WidgetTester tester, String level) =>
    tester.widget<PopupMenuItem<int>>(
      find.ancestor(
        of: find.text(level).last,
        matching: find.byType(PopupMenuItem<int>),
      ),
    );

void main() {
  testWidgets('history prefills the view with time, level and source', (
    tester,
  ) async {
    final h = await _pump(tester);
    for (final l in _history) {
      expect(_row(l.message), findsOneWidget);
    }
    final at = DateTime.utc(2026, 12, 10, 10, 15, 1, 123).toLocal();
    String p(int n) => n.toString().padLeft(2, '0');
    expect(find.text('${p(at.hour)}:${p(at.minute)}:01.123'), findsOneWidget);
    expect(find.text('xray'), findsOneWidget);
    expect(find.text('daemon'), findsOneWidget);
    expect(find.textContaining('log level set in Settings'), findsOneWidget);
    await _done(tester, h);
  });

  testWidgets('the level selector and the filter narrow the view', (
    tester,
  ) async {
    final h = await _pump(tester);
    // One compact value, not a row of every level.
    expect(find.text('Show: debug'), findsOneWidget);
    expect(find.text('Show: warn'), findsNothing);
    expect(find.byType(PopupMenuItem<int>), findsNothing); // menu closed
    await _pick(tester, 'warn');
    expect(find.text('Show: warn'), findsOneWidget);
    expect(_row('i/o timeout'), findsOneWidget);
    expect(_row('available destination'), findsOneWidget);
    expect(_row('activate:'), findsNothing);
    expect(_row('dns: exchanged'), findsNothing);

    await _pick(tester, 'debug');
    await tester.enterText(find.byType(TextField), 'example.com');
    await tester.pump();
    expect(_row('dns: exchanged'), findsOneWidget);
    expect(_row('i/o timeout'), findsNothing);
    await _done(tester, h);
  });

  testWidgets('the recording level caps the menu and the shown value', (
    tester,
  ) async {
    final client = _LogClient()
      ..history = _history
      ..recording = 'info';
    final h = await _pump(tester, client: client);
    await tester.pumpAndSettle();
    expect(find.text('Recording: info'), findsOneWidget);
    // The choice is "everything", capped at what is recorded.
    expect(find.text('Show: info'), findsOneWidget);
    expect(_row('activate:'), findsOneWidget);
    await tester.tap(find.byKey(const ValueKey('logs-level-menu')));
    await tester.pumpAndSettle();
    expect(_entry(tester, 'error').enabled, isTrue);
    expect(_entry(tester, 'info').enabled, isTrue);
    expect(_entry(tester, 'debug').enabled, isFalse); // not recorded
    await tester.tapAt(Offset.zero); // dismiss
    await tester.pumpAndSettle();

    // Another client raises the level: the daemon logs the change.
    await _live(tester, h, [
      const LogEvent(
        seq: 5,
        ts: '2026-12-10T10:16:00.000Z',
        level: 'info',
        source: 'daemon',
        message:
            'settings changed: socks_port 10808 -> 1081, '
            'log_level "info" -> "debug"',
      ),
    ]);
    expect(find.text('Recording: debug'), findsOneWidget);
    expect(find.text('Show: debug'), findsOneWidget); // the choice returns

    // An in-app save lowers it again.
    h.session.noteSettings(Settings(logLevel: 'warn'));
    await tester.pump();
    expect(find.text('Recording: warn'), findsOneWidget);
    expect(find.text('Show: warn'), findsOneWidget);
    expect(_row('activate:'), findsNothing);
    await _done(tester, h);
  });

  testWidgets('the recording hint opens Settings', (tester) async {
    final h = await _pump(tester);
    await tester.pumpAndSettle();
    expect(find.text('Recording: debug'), findsOneWidget);
    await tester.tap(find.text('Recording: debug'));
    await tester.pump();
    expect(h.settingsOpened, hasLength(1));
    await _done(tester, h);
  });

  testWidgets('Pause freezes the view and counts new lines; Follow resumes', (
    tester,
  ) async {
    final h = await _pump(tester);
    await tester.tap(find.text('Pause'));
    await tester.pump();
    await _live(tester, h, [
      const LogEvent(
        seq: 5,
        ts: '2026-12-10T10:16:00.000Z',
        level: 'info',
        source: 'daemon',
        message: 'fresh five',
      ),
      const LogEvent(
        seq: 6,
        ts: '2026-12-10T10:16:01.000Z',
        level: 'info',
        source: 'daemon',
        message: 'fresh six',
      ),
    ]);
    expect(find.text('Follow (2 new)'), findsOneWidget);
    expect(_row('fresh five'), findsNothing);
    await tester.tap(find.text('Follow (2 new)'));
    await tester.pump();
    expect(find.text('Pause'), findsOneWidget);
    expect(_row('fresh five'), findsOneWidget);
    expect(_row('fresh six'), findsOneWidget);
    await _done(tester, h);
  });

  testWidgets('a counter gap shows the dropped-lines counter', (tester) async {
    final h = await _pump(tester);
    expect(find.textContaining('dropped'), findsNothing);
    await _live(tester, h, [
      const LogEvent(
        seq: 9,
        ts: '2026-12-10T10:16:00.000Z',
        level: 'info',
        source: 'xray',
        message: 'after a gap',
      ),
    ]);
    expect(find.text('4 dropped'), findsOneWidget); // 5, 6, 7, 8
    // Clear empties the view and the counter, locally.
    await tester.tap(find.text('Clear'));
    await tester.pump();
    expect(find.textContaining('dropped'), findsNothing);
    expect(find.text('No log lines yet.'), findsOneWidget);
    await _done(tester, h);
  });

  testWidgets('Download saves every log file, skipping a rotated one', (
    tester,
  ) async {
    final client = _LogClient()
      ..history = _history
      ..files = const [
        LogFileInfo(name: 'daemon-20261209T081200Z.log', size: 20),
        LogFileInfo(name: 'daemon-20261209T200000Z.log', size: 7),
        LogFileInfo(name: 'daemon-20261210T101500Z.log', size: 6),
      ]
      ..chunks = {
        'daemon-20261209T081200Z.log': const [
          LogChunk(offset: 0, nextOffset: 10, data: 'old one 1\n'),
          LogChunk(offset: 10, nextOffset: 20, eof: true, data: 'old one 2\n'),
        ],
        // the second file is missing: rotated away mid-download
        'daemon-20261210T101500Z.log': const [
          LogChunk(offset: 0, nextOffset: 6, eof: true, data: 'newest'),
        ],
      }
      ..gate = Completer<void>();
    final h = await _pump(tester, client: client);
    await tester.tap(find.text('Download'));
    await tester.pump();
    // In flight: the button reports progress and is disabled.
    expect(find.textContaining('Downloading'), findsOneWidget);
    client.gate!.complete();
    await tester.pumpAndSettle();
    expect(client.calls, [
      'log_files',
      'log_read daemon-20261209T081200Z.log@0',
      'log_read daemon-20261209T081200Z.log@10',
      'log_read daemon-20261209T200000Z.log@0',
      'log_read daemon-20261210T101500Z.log@0',
    ]);
    final path = h.saved.keys.single;
    expect(path, matches(RegExp(r'^/out/iron-link-logs-\d{8}T\d{6}Z\.log$')));
    expect(h.saved[path], 'old one 1\nold one 2\nnewest\n');
    expect(find.text('Download'), findsOneWidget); // back to idle
    expect(find.textContaining('rotated away'), findsOneWidget);
    await _done(tester, h);
  });

  testWidgets('an older daemon: Download saves the shown lines instead', (
    tester,
  ) async {
    final h = await _pump(tester); // files == null: no log_files verb
    await tester.tap(find.text('Download'));
    await tester.pumpAndSettle();
    expect(h.client.calls, ['log_files']);
    final text = h.saved.values.single;
    final rows = text.trimRight().split('\n');
    expect(rows, hasLength(4));
    // ISO 8601 local time with milliseconds and the zone offset.
    expect(
      rows.first,
      matches(
        RegExp(
          r'^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.123[+-]\d\d:\d\d  '
          r'ERROR  sing-box  dial tcp 198\.51\.100\.7:443: i/o timeout$',
        ),
      ),
    );
    expect(find.textContaining('cannot export its log files'), findsOneWidget);
    await _done(tester, h);
  });

  testWidgets('every file rotated away: the fallback says so', (tester) async {
    final client = _LogClient()
      ..history = _history
      ..files = const [LogFileInfo(name: 'daemon-gone.log', size: 9)];
    final h = await _pump(tester, client: client);
    await tester.tap(find.text('Download'));
    await tester.pumpAndSettle();
    expect(h.saved.values.single.trimRight().split('\n'), hasLength(4));
    expect(
      find.textContaining('rotated away during the download'),
      findsOneWidget,
    );
    expect(find.textContaining('cannot export'), findsNothing);
    await _done(tester, h);
  });

  testWidgets('wheel scrolling away pauses; scrolling back follows', (
    tester,
  ) async {
    final client = _LogClient()
      ..history = [
        for (var seq = 1; seq <= 300; seq++)
          LogLine(
            seq: seq,
            ts: '2026-12-10T10:15:00.000Z',
            level: 'info',
            source: 'daemon',
            message: 'line $seq',
          ),
      ];
    final h = await _pump(tester, client: client);
    expect(find.text('Pause'), findsOneWidget);
    final list = tester.getCenter(find.byType(ListView));
    final mouse = TestPointer(1, PointerDeviceKind.mouse);
    // Wheel up: towards older lines (away from the newest at the bottom).
    await tester.sendEventToBinding(mouse.hover(list));
    await tester.sendEventToBinding(mouse.scroll(const Offset(0, -400)));
    await tester.pump();
    expect(find.text('Follow'), findsOneWidget);
    // New lines while scrolled away are counted, the view stays put.
    await _live(tester, h, [
      const LogEvent(
        seq: 301,
        ts: '2026-12-10T10:16:00.000Z',
        level: 'info',
        source: 'daemon',
        message: 'line 301',
      ),
    ]);
    expect(find.text('Follow (1 new)'), findsOneWidget);
    // Wheel back down to the newest line: following again.
    await tester.sendEventToBinding(mouse.scroll(const Offset(0, 1000)));
    await tester.pump();
    expect(find.text('Pause'), findsOneWidget);
    expect(_row('line 301'), findsOneWidget);
    await _done(tester, h);
  });

  testWidgets('an explicit Pause survives a bounce past the newest line', (
    tester,
  ) async {
    debugDefaultTargetPlatformOverride = TargetPlatform.macOS;
    try {
      final client = _LogClient()
        ..history = [
          for (var seq = 1; seq <= 300; seq++)
            LogLine(
              seq: seq,
              ts: '2026-12-10T10:15:00.000Z',
              level: 'info',
              source: 'daemon',
              message: 'line $seq',
            ),
        ];
      final h = await _pump(tester, client: client);
      await tester.tap(find.text('Pause'));
      await tester.pump();
      // A nudge toward the newest line overscrolls (bouncing physics).
      await tester.drag(find.byType(ListView), const Offset(0, -40));
      await tester.pumpAndSettle();
      expect(find.text('Follow'), findsOneWidget);
      await tester.tap(find.text('Follow'));
      await tester.pump();
      expect(find.text('Pause'), findsOneWidget);
      await _done(tester, h);
    } finally {
      debugDefaultTargetPlatformOverride = null;
    }
  });

  test('isoWithOffset renders the zone offset', () {
    final d = DateTime(2026, 12, 10, 9, 5, 7, 4);
    final s = isoWithOffset(d);
    expect(s, startsWith('2026-12-10T09:05:07.004'));
    expect(s, matches(RegExp(r'[+-]\d\d:\d\d$')));
  });
}
