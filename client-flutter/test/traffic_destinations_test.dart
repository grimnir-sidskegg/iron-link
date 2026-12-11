/// Widget tests for the per-app destinations view on the Traffic screen: the
/// rows (host, route badge, bytes, open / failed counts, last-seen age), the
/// sort, the daemon-side time window (`since`), the empty and unattributed
/// states, and expanding an app row on the Traffic page.
library;

import 'package:flutter_test/flutter_test.dart';
// ignore: deprecated_member_use
import 'package:material_ui/material_ui.dart';
import 'package:iron_link_flutter/src/app/session.dart';
import 'package:iron_link_flutter/src/ipc/client.dart';
import 'package:iron_link_flutter/src/ui/traffic_destinations.dart';
import 'package:iron_link_flutter/src/ui/traffic_page.dart';
import 'package:iron_link_flutter/src/wire/wire.dart';

final _now = DateTime.utc(2026, 12, 11, 10, 0, 0);
int _ago(Duration d) => _now.subtract(d).millisecondsSinceEpoch;

class _Client extends DaemonClient {
  _Client(this.rows) : super(endpoint: '/dev/null');

  List<DestinationTraffic> rows;
  final calls = <({String? app, int? since})>[];

  @override
  Future<List<DestinationTraffic>> trafficDestinations({
    String? app,
    int? since,
  }) async {
    calls.add((app: app, since: since));
    return [
      for (final r in rows)
        if ((app == null || r.app == app) &&
            (since == null || r.lastSeen >= since))
          r,
    ];
  }

  @override
  Future<List<AppTraffic>> trafficApps() async => const [
    AppTraffic(path: '/opt/example/browser', up: 5000, down: 90000),
    AppTraffic(path: '', up: 10, down: 20),
  ];
}

const _browser = '/opt/example/browser';

final _rows = [
  DestinationTraffic(
    app: _browser,
    host: 'www.example.com',
    kind: 'domain',
    ip: '203.0.113.10',
    ports: const [443],
    up: 4096,
    down: 2 * 1024 * 1024,
    route: 'proxy',
    connections: 4,
    active: 2,
    lastSeen: _ago(const Duration(seconds: 20)),
  ),
  DestinationTraffic(
    app: _browser,
    host: '198.51.100.7',
    ports: const [443],
    up: 900,
    route: 'blocked',
    connections: 3,
    failed: 3,
    lastSeen: _ago(const Duration(hours: 2)),
  ),
  DestinationTraffic(
    app: _browser,
    host: 'example.org',
    kind: 'domain',
    up: 100,
    down: 200,
    route: 'direct',
    connections: 1,
    lastSeen: _ago(const Duration(minutes: 30)),
  ),
];

Future<void> _pumpPanel(
  WidgetTester tester,
  _Client client, {
  String app = _browser,
}) async {
  tester.view.physicalSize = const Size(900, 1400);
  tester.view.devicePixelRatio = 1.0;
  addTearDown(tester.view.reset);
  await tester.pumpWidget(
    MaterialApp(
      home: Scaffold(
        body: SingleChildScrollView(
          child: AppDestinations(client: client, app: app, clock: () => _now),
        ),
      ),
    ),
  );
  await tester.pump();
}

/// The hosts in on-screen order.
List<String> _hostOrder(WidgetTester tester) {
  final keys = tester
      .widgetList<Padding>(
        find.byWidgetPredicate(
          (w) =>
              w is Padding &&
              w.key is ValueKey<String> &&
              (w.key as ValueKey<String>).value.startsWith('destination-'),
        ),
      )
      .map((w) => (w.key as ValueKey<String>).value.substring(12))
      .toList();
  return keys;
}

void main() {
  test('wire: the unattributed key is sent as an empty string, absent '
      'filters are omitted, and missing reply fields default', () {
    expect(const TrafficDestinationsRequest(app: '').toJson(), {
      'command': 'traffic_destinations',
      'app': '',
    });
    expect(const TrafficDestinationsRequest(since: 5).toJson(), {
      'command': 'traffic_destinations',
      'since': 5,
    });
    final d = DestinationTraffic.fromJson({'host': '203.0.113.9'});
    expect(d.kind, 'ip');
    expect(d.isDomain, isFalse);
    expect(d.ports, isEmpty);
    expect(d.byRoute, isEmpty);
    expect(d.lastSeen, 0);
    final r = Response.fromJson({'status': 'destinations'});
    expect((r as DestinationsResponse).destinations, isEmpty);
  });

  testWidgets('lists destinations most recent first with route, bytes, '
      'open and failed counts', (tester) async {
    final client = _Client(_rows);
    await _pumpPanel(tester, client);

    // The whole session by default, for this app only.
    expect(client.calls.first, (app: _browser, since: null));
    expect(_hostOrder(tester), [
      'www.example.com',
      'example.org',
      '198.51.100.7',
    ]);

    expect(find.text('proxy'), findsOneWidget);
    expect(find.text('blocked'), findsOneWidget);
    expect(find.text('direct'), findsOneWidget);
    expect(find.text('↑ 4.0 KiB · ↓ 2.0 MiB'), findsOneWidget);
    expect(
      find.textContaining('4 connections (2 open)', findRichText: true),
      findsOneWidget,
    );
    expect(find.textContaining('20 s ago', findRichText: true), findsOneWidget);
    expect(
      find.textContaining('3 with no data received', findRichText: true),
      findsOneWidget,
    );
    expect(find.textContaining('2 h ago', findRichText: true), findsOneWidget);
    expect(find.byTooltip('Open connection'), findsOneWidget);
    expect(find.byTooltip('No open connection'), findsNWidgets(2));
    expect(find.byTooltip('www.example.com (203.0.113.10)'), findsOneWidget);

    // Sort by bytes.
    await tester.tap(find.text('Bytes'));
    await tester.pump();
    expect(_hostOrder(tester), [
      'www.example.com',
      '198.51.100.7',
      'example.org',
    ]);

    await tester.pumpWidget(const SizedBox()); // stop the poll timer
  });

  testWidgets('the time window is applied daemon-side via since', (
    tester,
  ) async {
    final client = _Client(_rows);
    await _pumpPanel(tester, client);

    await tester.tap(find.text('1 hour'));
    await tester.pump();
    expect(client.calls.last, (
      app: _browser,
      since: _ago(const Duration(hours: 1)),
    ));
    expect(_hostOrder(tester), ['www.example.com', 'example.org']);

    await tester.tap(find.text('5 min'));
    await tester.pump();
    expect(client.calls.last.since, _ago(const Duration(minutes: 5)));
    expect(_hostOrder(tester), ['www.example.com']);

    // Nothing in the window: the empty state names it.
    client.rows = const [];
    await tester.pump(const Duration(milliseconds: 1600)); // next poll
    expect(find.text('No connections in the last 5 minutes.'), findsOneWidget);

    await tester.pumpWidget(const SizedBox());
  });

  testWidgets('polls while mounted and stops when removed', (tester) async {
    final client = _Client(_rows);
    await _pumpPanel(tester, client);
    final first = client.calls.length;
    await tester.pump(const Duration(milliseconds: 1500));
    await tester.pump(const Duration(milliseconds: 1500));
    expect(client.calls.length, first + 2);

    await tester.pumpWidget(const SizedBox());
    final after = client.calls.length;
    await tester.pump(const Duration(seconds: 5));
    expect(client.calls.length, after);
  });

  testWidgets('the unattributed bucket is queried with an empty app key', (
    tester,
  ) async {
    final client = _Client(const []);
    await _pumpPanel(tester, client, app: '');
    expect(client.calls.first.app, '');
    expect(
      find.text(
        'Connections whose owning application could not be identified.',
      ),
      findsOneWidget,
    );
    expect(find.text('No connections yet this session.'), findsOneWidget);
    await tester.pumpWidget(const SizedBox());
  });

  testWidgets('tapping an app row on the Traffic page expands its '
      'destinations', (tester) async {
    final client = _Client(_rows);
    final session = DaemonSession(client); // passive, pre-seeded running
    session.entries = const [CoreEntry(role: 'proxy', state: 'running')];
    addTearDown(session.dispose);
    tester.view.physicalSize = const Size(1000, 1800);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: TrafficPage(client: client, session: session),
        ),
      ),
    );
    await tester.pump();
    await tester.pump();

    expect(find.text('browser'), findsOneWidget);
    expect(find.text('Unattributed'), findsOneWidget);
    expect(find.byType(AppDestinations), findsNothing);
    expect(client.calls, isEmpty); // nothing polled until expanded

    await tester.tap(find.text('browser'));
    await tester.pump();
    await tester.pump();
    expect(find.byType(AppDestinations), findsOneWidget);
    expect(client.calls.first.app, _browser);
    expect(find.text('www.example.com'), findsOneWidget);

    // Collapsing unmounts the panel (its poll stops).
    await tester.tap(find.text('browser'));
    await tester.pump();
    expect(find.byType(AppDestinations), findsNothing);

    await tester.pumpWidget(const SizedBox());
  });
}
