/// Widget tests for the Doctor page: the node ladder from the doctor reply,
/// the node picker re-running the doctor for the picked node, an older
/// daemon's reply without a ladder, and the report export (copy / save,
/// hide addresses).
library;

import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/app/session.dart';
import 'package:iron_link_flutter/src/ipc/client.dart';
import 'package:iron_link_flutter/src/ui/doctor_page.dart';
import 'package:iron_link_flutter/src/ui/node_ladder.dart';
import 'package:iron_link_flutter/src/wire/wire.dart';
import 'package:material_ui/material_ui.dart';

class _FakeClient extends DaemonClient {
  _FakeClient({this.withLadder = true}) : super(endpoint: '/dev/null');

  final bool withLadder;
  final List<String?> doctorRuns = [];

  @override
  Future<List<NodeInfo>> listNodes({String? profile}) async => const [
    NodeInfo(id: 'n1', name: 'Tokyo', active: true),
    NodeInfo(id: 'n2', name: 'Osaka'),
    NodeInfo(id: 'g1', name: 'Auto', kind: 'group'),
  ];

  @override
  Future<DoctorReportResponse> doctorReport({String? node}) async {
    doctorRuns.add(node);
    final name = node == 'n2' ? 'Osaka' : 'Tokyo';
    final addr = node == 'n2' ? '203.0.113.20' : '198.51.100.7';
    return DoctorReportResponse(
      checks: const [
        DoctorCheck(
          id: 'clock',
          title: 'Clock',
          status: 'ok',
          summary: 'In sync with www.example.com',
        ),
      ],
      diagnosis: withLadder
          ? DiagnosisInfo(
              node: name,
              ok: false,
              failedStage: 'tcp',
              verdict: '$name is unreachable',
              stages: [
                StageInfo(
                  stage: 'tcp',
                  ok: false,
                  status: 'fail',
                  durationMs: 5000,
                  error: 'dial tcp $addr:443: i/o timeout',
                ),
              ],
            )
          : null,
    );
  }

  @override
  Future<Settings> getSettings() async => Settings(
    ipVersion: 'both',
    dns: DnsSettings(
      servers: [DnsServer(type: 'udp', address: '192.0.2.1')],
    ),
  );
}

class _Out {
  String? copied;
  final Map<String, String> files = {};
  String? pickedName;
}

Future<_Out> _pump(
  WidgetTester tester,
  DaemonClient client, {
  String? initialNode,
  String? savePath = '/tmp/report.txt',
}) async {
  tester.view.physicalSize = const Size(1200, 1600);
  tester.view.devicePixelRatio = 1.0;
  addTearDown(tester.view.reset);
  final session = DaemonSession(client)..daemonVersion = 'v9.9.9';
  addTearDown(session.dispose);
  final out = _Out();
  await tester.pumpWidget(
    MaterialApp(
      home: DoctorPage(
        client: client,
        session: session,
        initialNode: initialNode,
        copyText: (t) async => out.copied = t,
        pickSavePath: (name) async {
          out.pickedName = name;
          return savePath;
        },
        writeFile: (path, text) async => out.files[path] = text,
      ),
    ),
  );
  await tester.pumpAndSettle();
  return out;
}

void main() {
  testWidgets('shows the active node ladder on top, then the checks', (
    tester,
  ) async {
    final client = _FakeClient();
    await _pump(tester, client);
    expect(client.doctorRuns, [null]);
    expect(find.byType(NodeLadder), findsOneWidget);
    expect(find.text('Tokyo is unreachable'), findsOneWidget);
    expect(find.text('Clock'), findsOneWidget);
    expect(find.text('Active node (Tokyo)'), findsOneWidget);
    final ladderY = tester.getTopLeft(find.byType(NodeLadder)).dy;
    final clockY = tester.getTopLeft(find.text('Clock')).dy;
    expect(ladderY < clockY, isTrue);
  });

  testWidgets('picking a node re-runs the doctor for it', (tester) async {
    final client = _FakeClient();
    await _pump(tester, client);

    await tester.tap(find.byKey(const ValueKey('doctor-node-picker')));
    await tester.pumpAndSettle();
    // Groups have no endpoint of their own — not offered.
    expect(find.text('Auto'), findsNothing);
    await tester.tap(find.text('Osaka').last);
    await tester.pumpAndSettle();

    expect(client.doctorRuns, [null, 'n2']);
    expect(find.text('Osaka is unreachable'), findsOneWidget);
  });

  testWidgets('opens on the node handed over by Diagnose', (tester) async {
    final client = _FakeClient();
    await _pump(tester, client, initialNode: 'n2');
    expect(client.doctorRuns, ['n2']);
    expect(find.text('Osaka is unreachable'), findsOneWidget);
  });

  testWidgets('an older daemon reply without a ladder still works', (
    tester,
  ) async {
    final client = _FakeClient(withLadder: false);
    await _pump(tester, client);
    expect(find.byType(NodeLadder), findsNothing);
    expect(find.textContaining('No node diagnosis'), findsOneWidget);
    expect(find.text('Clock'), findsOneWidget);
  });

  testWidgets('Copy report carries every ladder run and the checks', (
    tester,
  ) async {
    final client = _FakeClient();
    final out = await _pump(tester, client);
    await tester.tap(find.byKey(const ValueKey('doctor-node-picker')));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Osaka').last);
    await tester.pumpAndSettle();

    await tester.tap(find.text('Copy report'));
    await tester.pumpAndSettle();
    final text = out.copied!;
    expect(text, contains('Daemon:    v9.9.9'));
    expect(text, contains('== Node: Tokyo =='));
    expect(text, contains('== Node: Osaka =='));
    expect(text, contains('198.51.100.7:443'));
    expect(text, contains('[OK]   Clock'));
    expect(text, contains('DNS servers:    udp 192.0.2.1'));
    expect(text, contains('TUN:            no session'));
  });

  testWidgets('Hide addresses masks the export', (tester) async {
    final client = _FakeClient();
    final out = await _pump(tester, client);
    await tester.tap(find.byKey(const ValueKey('hide-addresses')));
    await tester.pump();
    await tester.tap(find.text('Copy report'));
    await tester.pumpAndSettle();
    expect(out.copied, isNot(contains('198.51.100.7')));
    expect(out.copied, isNot(contains('www.example.com')));
    expect(out.copied, contains('Addresses: hidden'));
  });

  testWidgets('Save report writes text, or JSON for a .json name', (
    tester,
  ) async {
    final client = _FakeClient();
    var out = await _pump(tester, client);
    await tester.tap(find.text('Save report'));
    await tester.pumpAndSettle();
    expect(out.pickedName, startsWith('iron-link-doctor-'));
    expect(out.files['/tmp/report.txt'], contains('== Node: Tokyo =='));
    expect(find.text('Report saved to /tmp/report.txt'), findsOneWidget);

    await tester.pumpWidget(const SizedBox());
    out = await _pump(tester, _FakeClient(), savePath: '/tmp/report.json');
    await tester.tap(find.text('Save report'));
    await tester.pumpAndSettle();
    expect(out.files['/tmp/report.json'], startsWith('{'));
    expect(out.files['/tmp/report.json'], contains('"ladders"'));
  });

  testWidgets('a cancelled save writes nothing', (tester) async {
    final out = await _pump(tester, _FakeClient(), savePath: null);
    await tester.tap(find.text('Save report'));
    await tester.pumpAndSettle();
    expect(out.files, isEmpty);
  });
}
