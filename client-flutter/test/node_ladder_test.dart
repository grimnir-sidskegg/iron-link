/// Widget tests for the shared [NodeLadder]: verdict headline, per-stage
/// status rendering (ok / warn / fail / skipped with its reason), metrics
/// formatting, the attempts fold-out, and the older-daemon fallback.
library;

import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/app/diag_report.dart';
import 'package:iron_link_flutter/src/ui/node_ladder.dart';
import 'package:iron_link_flutter/src/wire/wire.dart';
import 'package:material_ui/material_ui.dart';

Widget _host(DiagnosisInfo d) => MaterialApp(
  home: Scaffold(
    body: SingleChildScrollView(child: NodeLadder(diagnosis: d)),
  ),
);

const _ladder = DiagnosisInfo(
  node: 'tokyo',
  ok: true,
  verdict: 'Works, but the network filters this node SNI',
  core: 'Xray',
  stages: [
    StageInfo(stage: 'config', ok: true, status: 'ok'),
    StageInfo(
      stage: 'tcp',
      ok: true,
      status: 'ok',
      durationMs: 31,
      metrics: {'successes': 5, 'tries': 5},
      attempts: [
        StageAttempt(
          target: '[2001:db8::1]:443',
          family: 'ipv6',
          status: 'ok',
          durationMs: 31,
        ),
        StageAttempt(
          target: '198.51.100.7:443',
          family: 'ipv4',
          status: 'fail',
          durationMs: 5000,
          error: 'dial tcp 198.51.100.7:443: i/o timeout',
          errorKind: 'timeout',
        ),
        StageAttempt(
          target: '203.0.113.9:443',
          family: 'ipv4',
          status: 'skipped',
          note: 'IPv4 disabled in settings',
        ),
      ],
    ),
    StageInfo(
      stage: 'tls',
      ok: true,
      status: 'warn',
      durationMs: 120,
      detail: 'sni=www.example.com fails, no SNI passes',
      hint: 'the network filters this node SNI www.example.com',
    ),
    StageInfo(stage: 'proxy', ok: true, status: 'ok', durationMs: 640),
    StageInfo(
      stage: 'bulk',
      ok: false,
      status: 'fail',
      durationMs: 9000,
      error: 'transfer stalled',
      hint: 'the 16 KB freeze: handshake works, real traffic is cut',
      metrics: {
        'bytes': 16384,
        'target_bytes': 524288,
        'bytes_per_sec': 2048,
        'stalled_at': 16384,
      },
    ),
  ],
);

void main() {
  testWidgets('verdict, statuses, metrics and hints render', (tester) async {
    await tester.pumpWidget(_host(_ladder));

    expect(
      find.text('Works, but the network filters this node SNI'),
      findsOneWidget,
    );
    expect(find.text('tokyo · core Xray'), findsOneWidget);
    expect(find.text('TCP connect'), findsOneWidget);
    expect(find.text('31 ms'), findsOneWidget);
    expect(find.text('5/5 connects'), findsOneWidget);
    // warn stage: amber triangle + detail + hint
    expect(find.byIcon(Icons.warning_amber_rounded), findsWidgets);
    expect(
      find.text('sni=www.example.com fails, no SNI passes'),
      findsOneWidget,
    );
    expect(
      find.text('the network filters this node SNI www.example.com'),
      findsOneWidget,
    );
    // fail stage: error + bulk metrics incl. the stall point
    expect(find.byIcon(Icons.error), findsOneWidget);
    expect(find.text('transfer stalled'), findsOneWidget);
    expect(
      find.text('16.0 KiB of 512.0 KiB · 2.0 KiB/s · stalled at 16.0 KiB'),
      findsOneWidget,
    );
  });

  testWidgets('attempts fold out on tap', (tester) async {
    await tester.pumpWidget(_host(_ladder));
    expect(find.text('3 attempts'), findsOneWidget);
    expect(find.text('198.51.100.7:443'), findsNothing);

    await tester.tap(find.text('3 attempts'));
    await tester.pump();

    expect(find.text('[2001:db8::1]:443'), findsOneWidget);
    expect(find.text('198.51.100.7:443'), findsOneWidget);
    expect(find.text('timeout'), findsOneWidget);
    expect(find.text('dial tcp 198.51.100.7:443: i/o timeout'), findsOneWidget);
    expect(find.text('IPv4 disabled in settings'), findsOneWidget);
    expect(find.text('ipv6'), findsOneWidget);

    await tester.tap(find.text('3 attempts'));
    await tester.pump();
    expect(find.text('198.51.100.7:443'), findsNothing);
  });

  testWidgets('a skipped stage is greyed with its reason, no duration', (
    tester,
  ) async {
    await tester.pumpWidget(
      _host(
        const DiagnosisInfo(
          node: 'tokyo',
          ok: false,
          failedStage: 'tcp',
          stages: [
            StageInfo(stage: 'tcp', ok: false, status: 'fail', durationMs: 50),
            StageInfo(
              stage: 'tls',
              ok: false,
              status: 'skipped',
              detail: 'skipped: tcp failed',
            ),
          ],
        ),
      ),
    );
    expect(find.text('Failed at TCP connect'), findsOneWidget);
    expect(find.text('SKIPPED'), findsOneWidget);
    expect(find.text('skipped: tcp failed'), findsOneWidget);
    expect(find.byIcon(Icons.remove_circle_outline), findsOneWidget);
    final tlsRow = find.ancestor(
      of: find.text('TLS / SNI'),
      matching: find.byType(Opacity),
    );
    expect(tlsRow, findsOneWidget);
    expect(tester.widget<Opacity>(tlsRow).opacity, lessThan(1));
    expect(find.text('0 ms'), findsNothing);
  });

  testWidgets('an older daemon diagnosis renders from ok/error', (
    tester,
  ) async {
    await tester.pumpWidget(
      _host(
        const DiagnosisInfo(
          node: 'tokyo',
          ok: false,
          failedStage: 'proxy',
          stages: [
            StageInfo(stage: 'tcp', ok: true, durationMs: 12),
            StageInfo(
              stage: 'proxy',
              ok: false,
              durationMs: 5000,
              error: 'timeout',
            ),
          ],
        ),
      ),
    );
    expect(find.text('Failed at Proxy'), findsOneWidget);
    expect(find.byIcon(Icons.check_circle), findsOneWidget);
    expect(find.text('5000 ms'), findsOneWidget);
    expect(find.text('timeout'), findsOneWidget);
  });

  test('stage metrics format', () {
    expect(
      formatStageMetrics(
        const StageInfo(
          stage: 'tcp',
          ok: true,
          metrics: {'successes': 3, 'tries': 5},
        ),
      ),
      '3/5 connects',
    );
    expect(
      formatStageMetrics(
        const StageInfo(
          stage: 'bulk',
          ok: true,
          metrics: {'bytes': 1048576, 'bytes_per_sec': 1048576},
        ),
      ),
      '1.0 MiB received · 1.0 MiB/s',
    );
    expect(formatStageMetrics(const StageInfo(stage: 'x', ok: true)), isNull);
  });
}
