/// Unit tests for the daemon-down banner's log tail: newest-file selection,
/// the line cap, ANSI stripping, the journalctl no-access hint and
/// unreadable directories. journalctl is a fake runner; the log files are
/// synthetic, in temp dirs.
library;

import 'dart:async';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/platform/daemon_log_tail.dart';
import 'package:iron_link_flutter/src/platform/open_url.dart';

ProcessResult _r(int code, String out, [String err = '']) =>
    ProcessResult(1, code, out, err);

/// Answers journalctl with [result] (or throws / hangs) and records argv.
class _Journal {
  _Journal(this.result, {this.missing = false, this.hang = false});

  final ProcessResult? result;
  final bool missing;
  final bool hang;
  final calls = <String>[];

  Future<ProcessResult> call(
    String exe,
    List<String> args, {
    Map<String, String>? environment,
    bool runInShell = false,
  }) {
    calls.add('$exe ${args.join(' ')}');
    if (missing) throw ProcessException(exe, args, 'not found', 2);
    if (hang) return Completer<ProcessResult>().future;
    return Future.value(result);
  }
}

String _line(int i) =>
    '2026-01-02T03:04:05.000Z INFO  daemon   line $i to 198.51.100.7 example.com';

/// No access to the system journal, as journalctl prints it.
const _hint =
    'Hint: You are currently not seeing messages from other users and the system.\n'
    "      Users in groups 'adm', 'systemd-journal', 'wheel' can see all messages.\n"
    '      Pass -q to turn off this notice.\n';

late Directory _tmp;

String _write(String name, String content, {String? dir}) {
  final path = '${dir ?? _tmp.path}${Platform.pathSeparator}$name';
  File(path).writeAsStringSync(content);
  return path;
}

bool get _isRoot =>
    !Platform.isWindows &&
    (Process.runSync('id', ['-u']).stdout as String).trim() == '0';

void main() {
  setUp(() => _tmp = Directory.systemTemp.createTempSync('iron-log-tail-'));
  tearDown(() {
    if (!Platform.isWindows) {
      Process.runSync('chmod', ['-R', 'u+rwx', _tmp.path]);
    }
    _tmp.deleteSync(recursive: true);
  });

  group('stripAnsi', () {
    test('drops colour codes, keeps text', () {
      expect(
        stripAnsi(
          '\x1B[36mINFO\x1B[0m[0001] [\x1B[38;5;156m123\x1B[0m 0ms] router: ok',
        ),
        'INFO[0001] [123 0ms] router: ok',
      );
      expect(stripAnsi('plain line'), 'plain line');
    });
  });

  group('newestLogName', () {
    test('orders by start time then rotation suffix, not string order', () {
      expect(
        newestLogName([
          'daemon-20260101T000000Z.log',
          'daemon-20260102T000000Z.log',
          'daemon-20260102T000000Z-2.log',
          'daemon-20260102T000000Z-10.log',
          'daemon-20260102T000000Z-1.log',
          'stderr.log',
          'daemon-20991231T000000Z.log.bak',
          'daemon-20991231T000000Z-01.log',
        ]),
        'daemon-20260102T000000Z-10.log',
      );
      // `…Z.log` is older than `…Z-1.log` though it sorts after it.
      expect(
        newestLogName([
          'daemon-20260102T000000Z-1.log',
          'daemon-20260102T000000Z.log',
        ]),
        'daemon-20260102T000000Z-1.log',
      );
      expect(newestLogName(['stderr.log', 'notes.txt']), isNull);
    });
  });

  group('readLogDirTail', () {
    test('the newest file, last 30 lines, ANSI stripped', () async {
      _write(
        'daemon-20260101T000000Z.log',
        '${[for (var i = 0; i < 50; i++) 'old $i'].join('\n')}\n',
      );
      final newest = _write(
        'daemon-20260102T000000Z.log',
        '${[for (var i = 0; i < 80; i++) _line(i)].join('\n')}\n'
            '\x1B[31mERROR\x1B[0m colored last line\n',
      );
      final t = await readLogDirTail(_tmp.path);
      expect(t.hasLines, isTrue);
      expect(t.source, newest);
      expect(t.lines, hasLength(defaultLogTailLines));
      expect(t.lines.last, 'ERROR colored last line');
      expect(t.lines.first, _line(51));
      expect(t.lines.any((l) => l.startsWith('old')), isFalse);
      expect(t.lines.any((l) => l.contains('\x1B')), isFalse);
    });

    test('reads only the end of a large file', () async {
      final big = StringBuffer();
      for (var i = 0; i < 20000; i++) {
        big.writeln(_line(i));
      }
      _write('daemon-20260102T000000Z.log', big.toString());
      final t = await readLogDirTail(_tmp.path, maxLines: 5);
      expect(t.lines, [for (var i = 19995; i < 20000; i++) _line(i)]);
    });

    test('no daemon log → a reason', () async {
      _write('notes.txt', 'x\n');
      final t = await readLogDirTail(_tmp.path);
      expect(t.hasLines, isFalse);
      expect(t.reason, contains('no daemon log'));
    });

    test('macOS stderr.log is appended after a separator', () async {
      _write(
        'daemon-20260102T000000Z.log',
        '${[for (var i = 0; i < 40; i++) _line(i)].join('\n')}\n',
      );
      _write('stderr.log', 'panic: synthetic\ngoroutine 1 [running]:\n');
      final t = await readLogDirTail(_tmp.path, stderrLog: true);
      expect(t.lines, hasLength(defaultLogTailLines));
      expect(t.lines.sublist(t.lines.length - 3), [
        '==> stderr.log <==',
        'panic: synthetic',
        'goroutine 1 [running]:',
      ]);
      expect(t.lines.first, _line(13));
    });

    test(
      'an unreadable dir → no lines and a reason',
      () async {
        final dir = Directory('${_tmp.path}/logs')..createSync();
        _write('daemon-20260102T000000Z.log', '${_line(1)}\n', dir: dir.path);
        Process.runSync('chmod', ['000', dir.path]);
        final t = await readLogDirTail(dir.path);
        expect(t.hasLines, isFalse);
        expect(t.lines, isEmpty);
        expect(t.reason, contains('not readable by this user'));
      },
      skip: Platform.isWindows || _isRoot
          ? 'needs POSIX modes, non-root'
          : false,
    );

    test(
      'an unreadable file → no lines and a reason',
      () async {
        final f = _write('daemon-20260102T000000Z.log', '${_line(1)}\n');
        Process.runSync('chmod', ['000', f]);
        final t = await readLogDirTail(_tmp.path);
        expect(t.hasLines, isFalse);
        expect(t.reason, contains('not readable by this user'));
      },
      skip: Platform.isWindows || _isRoot
          ? 'needs POSIX modes, non-root'
          : false,
    );
  });

  group('readJournalTail', () {
    test('runs journalctl for the unit and strips ANSI', () async {
      final j = _Journal(_r(0, '\x1B[36mINFO\x1B[0m one\n${_line(2)}\n'));
      final t = await readJournalTail(run: j.call);
      expect(j.calls, [
        'journalctl -u iron-link.service -n 30 --no-pager -o cat',
      ]);
      expect(t.lines, ['INFO one', _line(2)]);
      expect(t.source, 'journalctl -u iron-link');
    });

    test('the no-access hint → no lines and a reason', () async {
      final t = await readJournalTail(
        run: _Journal(_r(0, '-- No entries --\n', _hint)).call,
      );
      expect(t.hasLines, isFalse);
      expect(t.reason, contains('cannot read the system journal'));
    });

    test('insufficient permissions → no lines', () async {
      final t = await readJournalTail(
        run: _Journal(
          _r(
            1,
            '',
            'No journal files were opened due to insufficient permissions.\n',
          ),
        ).call,
      );
      expect(t.hasLines, isFalse);
      expect(t.reason, contains('cannot read the system journal'));
    });

    test('no entries / missing journalctl → no lines', () async {
      expect(
        (await readJournalTail(run: _Journal(_r(0, '-- No entries --\n')).call))
            .hasLines,
        isFalse,
      );
      expect(
        (await readJournalTail(run: _Journal(null, missing: true).call)).reason,
        contains('not available'),
      );
    });

    // A widget test only for its fake clock: the timeout elapses under
    // pump() instead of in real time.
    testWidgets('a wedged journalctl times out', (tester) async {
      final t = readJournalTail(run: _Journal(null, hang: true).call);
      await tester.pump(const Duration(seconds: 4));
      expect((await t).reason, contains('in time'));
    });
  });

  group('readDaemonLogTail', () {
    test('Linux: journal lines win', () async {
      final t = await readDaemonLogTail(
        host: HostOs.linux,
        run: _Journal(_r(0, '${_line(1)}\n')).call,
        environment: {'HOME': _tmp.path},
      );
      expect(t.lines, [_line(1)]);
    });

    test(
      'Linux: no journal access, no system dir → the per-user dir',
      () async {
        final user = Directory('${_tmp.path}/user')..createSync();
        _write('daemon-20260102T000000Z.log', '${_line(7)}\n', dir: user.path);
        final t = await readDaemonLogTail(
          host: HostOs.linux,
          run: _Journal(_r(0, '-- No entries --\n', _hint)).call,
          dirs: (system: '${_tmp.path}/missing', user: user.path),
        );
        expect(t.lines, [_line(7)]);
        expect(t.source, endsWith('daemon-20260102T000000Z.log'));
      },
    );

    test(
      'a system dir that exists but is unreadable → no lines; the per-user '
      'leftovers are not shown',
      () async {
        final sys = Directory('${_tmp.path}/sys')..createSync();
        _write('daemon-20260102T000000Z.log', '${_line(1)}\n', dir: sys.path);
        Process.runSync('chmod', ['000', sys.path]);
        final user = Directory('${_tmp.path}/user')..createSync();
        _write('daemon-20250101T000000Z.log', '${_line(2)}\n', dir: user.path);
        for (final host in [HostOs.linux, HostOs.macos]) {
          final t = await readDaemonLogTail(
            host: host,
            run: _Journal(_r(0, '-- No entries --\n', _hint)).call,
            dirs: (system: sys.path, user: user.path),
          );
          expect(t.hasLines, isFalse, reason: '$host');
          expect(t.reason, contains('not readable by this user'));
        }
      },
      skip: Platform.isWindows || _isRoot
          ? 'needs POSIX modes, non-root'
          : false,
    );

    test('macOS: no journalctl call', () async {
      final j = _Journal(_r(0, '${_line(1)}\n'));
      final t = await readDaemonLogTail(
        host: HostOs.macos,
        run: j.call,
        dirs: (system: '${_tmp.path}/missing', user: '${_tmp.path}/none'),
      );
      expect(j.calls, isEmpty);
      expect(t.hasLines, isFalse);
    });

    test('Windows: paths from the environment', () {
      final d = daemonLogDirs(HostOs.windows, {
        'ProgramData': r'C:\ProgramData',
        'LOCALAPPDATA': r'C:\Users\u\AppData\Local',
      });
      expect(d.system, r'C:\ProgramData\iron-link\logs');
      expect(d.user, r'C:\Users\u\AppData\Local\iron-link\logs');
    });

    test('macOS and Linux paths', () {
      final mac = daemonLogDirs(HostOs.macos, {'HOME': '/Users/u'});
      expect(mac.system, '/Library/Logs/iron-link');
      expect(mac.user, '/Users/u/Library/Logs/iron-link');
      final linux = daemonLogDirs(HostOs.linux, {'HOME': '/home/u'});
      expect(linux.system, '/var/log/iron-link');
      expect(linux.user, '/home/u/.local/state/iron-link/logs');
    });

    test('other: nothing to read', () async {
      final t = await readDaemonLogTail(host: HostOs.other, environment: {});
      expect(t.hasLines, isFalse);
    });
  });
}
