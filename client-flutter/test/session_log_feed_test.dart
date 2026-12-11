/// The Logs feed: prefilled from `log_history` on every (re)connect, merged
/// with live `log` events by the daemon's line counter (no duplicates, no
/// losses when live lines beat the history reply), gaps counted as dropped
/// lines, a restarted daemon resetting the feed, and older daemons (no verb,
/// no counters) still feeding it.
library;

import 'dart:async';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/app/session.dart';
import 'package:iron_link_flutter/src/ipc/client.dart';
import 'package:iron_link_flutter/src/wire/wire.dart';

/// A daemon whose subscribe streams and `log_history` replies the test
/// drives by hand.
class _LogClient extends DaemonClient {
  _LogClient() : super(endpoint: '/dev/null');

  StreamController<Event>? events;
  final List<Completer<List<LogLine>>> history = [];
  final List<int?> historyLimits = [];

  @override
  Stream<Event> subscribe() {
    events = StreamController<Event>();
    return events!.stream;
  }

  @override
  Future<Response> status() async => const IdleResponse();

  @override
  Future<UpdateStatus> checkUpdate({bool force = false}) async =>
      throw const DaemonError('unimplemented verb');

  String recording = 'info';

  /// When set, `get_settings` replies wait here for the test to answer.
  List<Completer<Settings>>? heldSettings;

  @override
  Future<Settings> getSettings() async {
    final held = heldSettings;
    if (held == null) return Settings(logLevel: recording);
    final c = Completer<Settings>();
    held.add(c);
    return c.future;
  }

  @override
  Future<List<LogLine>> logHistory({int? limit}) {
    historyLimits.add(limit);
    final c = Completer<List<LogLine>>();
    history.add(c);
    return c.future;
  }
}

LogLine _line(int seq, {String message = '', String level = 'info'}) => LogLine(
  seq: seq,
  ts: '2026-12-10T10:15:${(seq % 60).toString().padLeft(2, '0')}.250Z',
  level: level,
  source: 'daemon',
  message: message.isEmpty ? 'line $seq' : message,
);

LogEvent _live(int seq, {String? ts}) => LogEvent(
  seq: seq,
  ts: ts ?? '2026-12-10T10:15:${(seq % 60).toString().padLeft(2, '0')}.250Z',
  level: 'debug',
  source: 'sing-box',
  message: 'line $seq',
);

List<int?> _seqs(DaemonSession s) => [for (final l in s.feed) l.seq];

/// Starts a session and connects it (the state snapshot is the first frame).
Future<(_LogClient, DaemonSession)> _connected() async {
  final client = _LogClient();
  final session = DaemonSession(client)..start();
  addTearDown(session.dispose);
  client.events!.add(const StateEvent());
  await pumpEventQueue();
  return (client, session);
}

void main() {
  test('a connect prefills the feed from log_history', () async {
    final (client, session) = await _connected();
    expect(client.history, hasLength(1));
    expect(client.historyLimits.single, DaemonSession.historyLimit);
    client.history.single.complete([_line(1), _line(2), _line(3)]);
    await pumpEventQueue();
    expect(_seqs(session), [1, 2, 3]);
    final first = session.feed.first;
    expect(first.source, 'daemon');
    // The daemon's timestamp, shown in local time.
    expect(first.at, DateTime.utc(2026, 12, 10, 10, 15, 1, 250).toLocal());
    expect(first.at.isUtc, isFalse);
  });

  test('live lines are de-duplicated against the history', () async {
    final (client, session) = await _connected();
    client.history.single.complete([_line(1), _line(2), _line(3)]);
    await pumpEventQueue();
    for (final seq in [2, 3, 4]) {
      client.events!.add(_live(seq));
    }
    await pumpEventQueue();
    expect(_seqs(session), [1, 2, 3, 4]);
    expect(session.droppedLines, 0);
  });

  test('live lines that beat the history reply are merged, not lost', () async {
    final (client, session) = await _connected();
    // 3 and 4 arrive before the reply; the reply (snapshotted later) has 3.
    client.events!.add(_live(3));
    client.events!.add(_live(4));
    await pumpEventQueue();
    expect(session.feed, isEmpty); // buffered while the history is in flight
    client.history.single.complete([_line(1), _line(2), _line(3)]);
    await pumpEventQueue();
    expect(_seqs(session), [1, 2, 3, 4]);
    expect(session.droppedLines, 0);
  });

  test('a gap in the live counter counts dropped lines', () async {
    final (client, session) = await _connected();
    client.history.single.complete([_line(1)]);
    await pumpEventQueue();
    client.events!.add(_live(2));
    client.events!.add(_live(6)); // 3, 4, 5 dropped by the hub
    client.events!.add(_live(7));
    client.events!.add(_live(10)); // 8, 9
    await pumpEventQueue();
    expect(_seqs(session), [1, 2, 6, 7, 10]);
    expect(session.droppedLines, 5);
  });

  test('a reconnect to the same daemon appends only the new lines', () async {
    final (client, session) = await _connected();
    client.history.single.complete([_line(1), _line(2)]);
    await pumpEventQueue();
    await client.events!.close(); // the stream breaks; the daemon keeps running
    await pumpEventQueue();
    await Future<void>.delayed(const Duration(milliseconds: 1100));
    client.events!.add(const StateEvent());
    await pumpEventQueue();
    expect(client.history, hasLength(2));
    client.history.last.complete([_line(1), _line(2), _line(3), _line(4)]);
    await pumpEventQueue();
    expect(_seqs(session), [1, 2, 3, 4]);
    expect(session.droppedLines, 0);
  });

  test('a restarted daemon (counter went back) resets the feed', () async {
    final (client, session) = await _connected();
    client.history.single.complete([_line(100), _line(101)]);
    await pumpEventQueue();
    await client.events!.close();
    await pumpEventQueue();
    await Future<void>.delayed(const Duration(milliseconds: 1100));
    client.events!.add(const StateEvent());
    await pumpEventQueue();
    client.history.last.complete([_line(1), _line(2)]);
    await pumpEventQueue();
    expect(_seqs(session), [1, 2]);
    client.events!.add(_live(3));
    await pumpEventQueue();
    expect(_seqs(session), [1, 2, 3]);
  });

  test(
    'a restarted daemon that already logged past our counter resets too',
    () async {
      final (client, session) = await _connected();
      client.history.single.complete([_line(1), _line(2)]);
      await pumpEventQueue();
      await client.events!.close();
      await pumpEventQueue();
      await Future<void>.delayed(const Duration(milliseconds: 1100));
      client.events!.add(const StateEvent());
      await pumpEventQueue();
      // Same counters, different timestamps: a new process.
      client.history.last.complete([
        for (final seq in [1, 2, 3])
          LogLine(
            seq: seq,
            ts: '2026-12-10T11:00:0$seq.000Z',
            level: 'info',
            source: 'daemon',
            message: 'new $seq',
          ),
      ]);
      await pumpEventQueue();
      expect(_seqs(session), [1, 2, 3]);
      expect(session.feed.first.message, 'new 1');
    },
  );

  test('a live counter far behind ours re-reads the history', () async {
    final (client, session) = await _connected();
    client.history.single.complete([_line(5000)]);
    await pumpEventQueue();
    client.events!.add(_live(1));
    await pumpEventQueue();
    expect(client.history, hasLength(2));
    client.history.last.complete([_line(1)]);
    await pumpEventQueue();
    expect(_seqs(session), [1]);
  });

  test('an older daemon: no history verb, legacy events still feed', () async {
    final (client, session) = await _connected();
    client.history.single.completeError(
      const DaemonError('unimplemented verb'),
    );
    client.events!.add(
      const LogEvent(level: 'warning', message: 'outbound timeout'),
    );
    await pumpEventQueue();
    final line = session.feed.single;
    expect(line.seq, isNull);
    expect(line.level, 'warn'); // folded onto the canonical spelling
    expect(line.source, isEmpty);
    expect(line.message, 'outbound timeout');
    // Receive time stands in for the missing daemon timestamp.
    expect(DateTime.now().difference(line.at).inSeconds.abs(), lessThan(5));
  });

  test('subscription_updated reloads lists but adds no feed line', () async {
    final (client, session) = await _connected();
    client.history.single.complete(const []);
    await pumpEventQueue();
    final rev = session.storeRev;
    client.events!.add(const SubscriptionUpdatedEvent(subId: 'main', added: 1));
    await pumpEventQueue();
    expect(session.storeRev, rev + 1);
    expect(session.feed, isEmpty);
  });

  test(
    'a log flood coalesces feed notifications and spares other listeners',
    () async {
      final (client, session) = await _connected();
      client.history.single.complete(const []);
      await pumpEventQueue();
      var sessionNotes = 0;
      var feedNotes = 0;
      session.addListener(() => sessionNotes++);
      session.feedChanges.addListener(() => feedNotes++);
      for (var seq = 1; seq <= 500; seq++) {
        client.events!.add(_live(seq));
      }
      await pumpEventQueue();
      expect(session.feed, hasLength(500));
      expect(sessionNotes, 0);
      await Future<void>.delayed(DaemonSession.feedNotifyInterval * 2);
      expect(feedNotes, 1);
      // Traffic still notifies the session promptly.
      client.events!.add(const TrafficEvent(up: 1, down: 2));
      await pumpEventQueue();
      expect(sessionNotes, 1);
    },
  );

  test('the feed is bounded and clearFeed is local', () async {
    final (client, session) = await _connected();
    client.history.single.complete([
      for (var seq = 1; seq <= DaemonSession.feedCap + 10; seq++) _line(seq),
    ]);
    await pumpEventQueue();
    expect(session.feed, hasLength(DaemonSession.feedCap));
    expect(session.feed.first.seq, 11);
    session.clearFeed();
    expect(session.feed, isEmpty);
    // Lines already cleared do not come back; new ones do.
    client.events!.add(_live(DaemonSession.feedCap + 10));
    client.events!.add(_live(DaemonSession.feedCap + 11));
    await pumpEventQueue();
    expect(_seqs(session), [DaemonSession.feedCap + 11]);
  });

  test('a non-client failure of the history request still releases the '
      'buffered lines', () async {
    final (client, session) = await _connected();
    client.events!.add(_live(1));
    await pumpEventQueue();
    client.history.single.completeError(
      const SocketException('connection reset by peer'),
    );
    await pumpEventQueue();
    expect(_seqs(session), [1]);
    client.events!.add(_live(2));
    await pumpEventQueue();
    expect(_seqs(session), [1, 2]); // not buffered any more
  });

  /// Connects, fills from history [first], breaks the stream and reconnects;
  /// the second history request is left pending.
  Future<(_LogClient, DaemonSession)> reconnected(List<LogLine> first) async {
    final (client, session) = await _connected();
    client.history.single.complete(first);
    await pumpEventQueue();
    await client.events!.close();
    await pumpEventQueue();
    await Future<void>.delayed(const Duration(milliseconds: 1100));
    client.events!.add(const StateEvent());
    await pumpEventQueue();
    expect(client.history, hasLength(2));
    return (client, session);
  }

  test('a restart reset keeps core errors that arrived meanwhile and does '
      'not count the refill as new lines', () async {
    final (client, session) = await reconnected([_line(100), _line(101)]);
    final total = session.feedTotal;
    client.events!.add(
      const CoreErrorEvent(
        role: CoreRole.proxy,
        stage: 'start',
        message: 'bind failed',
      ),
    );
    await pumpEventQueue();
    expect(session.feedTotal, total + 1);
    client.history.last.complete([_line(1), _line(2)]);
    await pumpEventQueue();
    expect(_seqs(session), [1, 2, null]);
    expect(session.feed.last.message, '[Proxy/start] bind failed');
    expect(session.feedTotal, total + 1); // the refill is not "new"
    client.events!.add(_live(3));
    await pumpEventQueue();
    expect(session.feedTotal, total + 2);
  });

  test(
    'a history request superseded mid-flight keeps the earlier mark',
    () async {
      final (client, session) = await reconnected([_line(100), _line(101)]);
      // The second request is still in flight; a core error arrives.
      client.events!.add(const CoreErrorEvent(stage: 'start', message: 'one'));
      await pumpEventQueue();
      // The stream breaks again: a third request supersedes the second.
      await client.events!.close();
      await pumpEventQueue();
      await Future<void>.delayed(const Duration(milliseconds: 1100));
      client.events!.add(const StateEvent());
      await pumpEventQueue();
      client.events!.add(const CoreErrorEvent(stage: 'start', message: 'two'));
      await pumpEventQueue();
      expect(client.history, hasLength(3));
      client.history[1].complete([_line(100), _line(101)]); // stale: ignored
      client.history[2].complete([_line(1)]); // a restarted daemon
      await pumpEventQueue();
      expect(_seqs(session), [1, null, null]);
      expect(session.feed.map((l) => l.message).skip(1), [
        '[core/start] one',
        '[core/start] two',
      ]);
    },
  );

  test(
    'a failed history against a restarted daemon still accepts its lines',
    () async {
      final (client, session) = await reconnected([_line(10), _line(11)]);
      client.history.last.completeError(const DaemonError('busy'));
      await pumpEventQueue();
      client.events!.add(_live(4)); // the new process's counter, below ours
      client.events!.add(_live(5));
      client.events!.add(_live(5)); // a real duplicate is still dropped
      await pumpEventQueue();
      expect(_seqs(session), [10, 11, 4, 5]);
      expect(session.droppedLines, 0);
    },
  );

  test('only legacy lines are prefix-normalized', () async {
    final (client, session) = await _connected();
    client.history.single.complete(const []);
    await pumpEventQueue();
    client.events!.add(
      const LogEvent(
        seq: 1,
        ts: '2026-12-10T10:15:00.000Z',
        level: 'debug',
        source: 'daemon',
        message: 'd [7] stays verbatim',
      ),
    );
    client.events!.add(
      const LogEvent(level: 'info', message: 'INFO[42] router: up'),
    );
    await pumpEventQueue();
    expect(session.feed.map((l) => l.message), [
      'd [7] stays verbatim',
      'router: up',
    ]);
  });

  test('the recording level is read on every (re)connect', () async {
    final (client, session) = await _connected();
    expect(session.recordingLevel.value, 'info');
    client.recording = 'debug'; // changed while this client was away
    await client.events!.close();
    await pumpEventQueue();
    await Future<void>.delayed(const Duration(milliseconds: 1100));
    client.events!.add(const StateEvent());
    await pumpEventQueue();
    expect(session.recordingLevel.value, 'debug');
  });

  const levelChange = 'settings changed: log_level "info" -> "debug"';

  /// Connects with `get_settings` replies held by the test.
  Future<(_LogClient, DaemonSession)> heldConnect() async {
    final client = _LogClient()..heldSettings = [];
    final session = DaemonSession(client)..start();
    addTearDown(session.dispose);
    client.events!.add(const StateEvent());
    await pumpEventQueue();
    return (client, session);
  }

  test('a level change seen live while the history is pending and again in '
      'the history reply is still followed', () async {
    final (client, session) = await heldConnect();
    client.heldSettings!.single.complete(Settings(logLevel: 'info'));
    await pumpEventQueue();
    expect(session.recordingLevel.value, 'info');
    client.events!.add(
      const LogEvent(
        seq: 2,
        ts: '2026-12-10T10:15:02.000Z',
        level: 'info',
        source: 'daemon',
        message: levelChange,
      ),
    );
    await pumpEventQueue();
    client.history.single.complete([
      const LogLine(
        seq: 1,
        ts: '2026-12-10T10:15:01.000Z',
        level: 'info',
        source: 'daemon',
        message: 'x',
      ),
      const LogLine(
        seq: 2,
        ts: '2026-12-10T10:15:02.000Z',
        level: 'info',
        source: 'daemon',
        message: levelChange,
      ),
    ]);
    await pumpEventQueue();
    expect(session.feed.last.message, levelChange);
    expect(session.recordingLevel.value, 'debug');
  });

  test('a late get_settings reply does not undo a newer live change', () async {
    final (client, session) = await heldConnect();
    client.history.single.complete(const []);
    await pumpEventQueue();
    client.events!.add(
      const LogEvent(
        seq: 1,
        ts: '2026-12-10T10:15:02.000Z',
        level: 'info',
        source: 'daemon',
        message: levelChange,
      ),
    );
    await pumpEventQueue();
    expect(session.recordingLevel.value, 'debug');
    client.heldSettings!.single.complete(Settings(logLevel: 'info')); // stale
    await pumpEventQueue();
    expect(session.recordingLevel.value, 'debug');
    // A fetch issued after the change does apply; a save always does.
    session.noteSettings(
      Settings(logLevel: 'warn'),
      fetchedAt: session.recordingLevelGen,
    );
    expect(session.recordingLevel.value, 'warn');
    session.noteSettings(Settings(logLevel: 'error'));
    expect(session.recordingLevel.value, 'error');
  });

  group('a history replay from earlier daemon processes', () {
    LogLine daemonLine(int seq, String message) => LogLine(
      seq: seq,
      ts: '2026-12-10T10:15:${seq.toString().padLeft(2, '0')}.000Z',
      level: 'info',
      source: 'daemon',
      message: message,
    );

    // An older process raised the level; the current one started at the
    // store's level, which only its start line states.
    final replay = [
      daemonLine(1, levelChange),
      daemonLine(2, 'iron-link-daemon stopping (shutdown requested)'),
      daemonLine(3, 'iron-link-daemon dev starting (linux/amd64)'),
      daemonLine(4, 'listening at /run/x.sock (config dir /y, log level info)'),
    ];

    test('ends at the start line after the fetch landed', () async {
      final (client, session) = await heldConnect();
      client.heldSettings!.single.complete(Settings(logLevel: 'info'));
      await pumpEventQueue();
      client.history.single.complete(replay);
      await pumpEventQueue();
      expect(session.recordingLevel.value, 'info');
    });

    test('does not void a fetch that lands after it', () async {
      final (client, session) = await heldConnect();
      client.history.single.complete(replay);
      await pumpEventQueue();
      client.heldSettings!.single.complete(Settings(logLevel: 'warn'));
      await pumpEventQueue();
      expect(session.recordingLevel.value, 'warn');
    });

    test('a reconnect honours the new fetch', () async {
      final (client, session) = await heldConnect();
      client.heldSettings!.single.complete(Settings(logLevel: 'warn'));
      client.history.single.complete([daemonLine(1, 'x')]);
      await pumpEventQueue();
      expect(session.recordingLevel.value, 'warn');
      await client.events!.close();
      await pumpEventQueue();
      expect(session.recordingLevel.value, isNull);
      await Future<void>.delayed(const Duration(milliseconds: 1100));
      client.events!.add(const StateEvent());
      await pumpEventQueue();
      expect(client.heldSettings, hasLength(2));
      client.heldSettings!.last.complete(Settings(logLevel: 'error'));
      await pumpEventQueue();
      expect(session.recordingLevel.value, 'error');
    });

    test('concurrent fetches do not void each other', () async {
      final (client, session) = await heldConnect();
      final gen = session.recordingLevelGen; // e.g. the Settings page load
      client.heldSettings!.single.complete(Settings(logLevel: 'warn'));
      await pumpEventQueue();
      session.noteSettings(Settings(logLevel: 'error'), fetchedAt: gen);
      expect(session.recordingLevel.value, 'error');
    });

    test('a live start line (a restart) resets the level', () async {
      final (client, session) = await heldConnect();
      client.history.single.complete(const []);
      client.heldSettings!.single.complete(Settings(logLevel: 'debug'));
      await pumpEventQueue();
      client.events!.add(
        LogEvent(
          seq: 1,
          ts: '2026-12-10T10:20:00.000Z',
          level: 'info',
          source: 'daemon',
          message: replay.last.message,
        ),
      );
      await pumpEventQueue();
      expect(session.recordingLevel.value, 'info');
    });
  });

  group('a level change both live and in the history reply', () {
    LogLine daemonLine(int seq, String message) => LogLine(
      seq: seq,
      ts: '2026-12-10T10:15:${seq.toString().padLeft(2, '0')}.000Z',
      level: 'info',
      source: 'daemon',
      message: message,
    );
    LogEvent liveLine(int seq, String message) => LogEvent(
      seq: seq,
      ts: '2026-12-10T10:15:${seq.toString().padLeft(2, '0')}.000Z',
      level: 'info',
      source: 'daemon',
      message: message,
    );

    test('outranks a fetch served before it that lands last', () async {
      final (client, session) = await heldConnect();
      client.events!.add(liveLine(3, levelChange));
      await pumpEventQueue();
      client.history.single.complete([
        daemonLine(1, 'a'),
        daemonLine(2, 'b'),
        daemonLine(3, levelChange),
      ]);
      await pumpEventQueue();
      expect(session.recordingLevel.value, 'debug');
      client.heldSettings!.single.complete(Settings(logLevel: 'info'));
      await pumpEventQueue();
      expect(session.recordingLevel.value, 'debug');
    });

    test(
      'a save during the pending history does not hide a later change',
      () async {
        final (client, session) = await heldConnect();
        client.heldSettings!.single.complete(Settings(logLevel: 'info'));
        await pumpEventQueue();
        session.noteSettings(Settings(logLevel: 'debug')); // save reply
        const toWarn = 'settings changed: log_level "debug" -> "warn"';
        client.events!.add(liveLine(3, levelChange));
        client.events!.add(liveLine(4, toWarn));
        await pumpEventQueue();
        client.history.single.complete([
          daemonLine(1, 'a'),
          daemonLine(2, 'b'),
          daemonLine(3, levelChange),
          daemonLine(4, toWarn),
        ]);
        await pumpEventQueue();
        expect(session.recordingLevel.value, 'warn');
      },
    );

    test('the start line also parses with Windows paths', () async {
      final (client, session) = await heldConnect();
      client.heldSettings!.single.complete(Settings(logLevel: 'info'));
      client.history.single.complete([
        daemonLine(
          1,
          r'listening at \\.\pipe\iron-link (config dir '
          r'C:\ProgramData\iron-link, log level debug)',
        ),
      ]);
      await pumpEventQueue();
      expect(session.recordingLevel.value, 'debug');
    });
  });

  test('the recording level is unknown while disconnected', () async {
    final (client, session) = await _connected();
    expect(session.recordingLevel.value, 'info');
    await client.events!.close();
    await pumpEventQueue();
    expect(session.recordingLevel.value, isNull);
  });

  group('canonicalLogLevel', () {
    test('folds wire spellings onto four levels', () {
      expect(canonicalLogLevel('warning'), 'warn');
      expect(canonicalLogLevel('WARN'), 'warn');
      expect(canonicalLogLevel('fatal'), 'error');
      expect(canonicalLogLevel('trace'), 'debug');
      expect(canonicalLogLevel(''), 'info');
      expect(logLevelRank('error') < logLevelRank('debug'), isTrue);
    });
  });
}
