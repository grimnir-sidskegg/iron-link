/// Widget tests for "Add routing rule" from the Traffic screen: the stock
/// routing gets a NEW config (selected, "Switch routing" confirm while
/// running), a user config gets the rule merged / appended ("Apply routing"
/// confirm), and the already-routed / shadowed cases block Apply until the
/// user explicitly places the rule above the shadowing one.
library;

import 'dart:convert';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:material_ui/material_ui.dart';
import 'package:iron_link_flutter/src/app/session.dart';
import 'package:iron_link_flutter/src/ipc/client.dart';
import 'package:iron_link_flutter/src/ui/quick_rule_dialog.dart';
import 'package:iron_link_flutter/src/wire/wire.dart';

Map<String, Object?> _fixture(String relative) =>
    jsonDecode(File('../contract/fixtures/$relative').readAsStringSync())
        as Map<String, Object?>;

class _Client extends DaemonClient {
  _Client(this.routing, this.docs, {this.running = false})
    : super(endpoint: '/dev/null');

  final List<RoutingInfo> routing;
  final Map<String, Map<String, Object?>> docs;
  final bool running;
  final upserted = <Map<String, Object?>>[];
  final selected = <String>[];
  final activated = <bool>[];

  @override
  Future<List<RoutingInfo>> listRouting() async => routing;

  @override
  Future<RoutingSchema> routingSchema() async => (Response.fromJson(
    _fixture('responses/routing_schema.json'),
  ) as RoutingSchemaResponse).routingSchema;

  @override
  Future<List<NodeInfo>> listNodes({String? profile}) async => const [];

  @override
  Future<Map<String, Object?>> getRouting(String routing) async =>
      docs[routing]!;

  @override
  Future<void> upsertRouting(Map<String, Object?> config) async =>
      upserted.add(config);

  @override
  Future<void> selectRouting(String routing) async => selected.add(routing);

  @override
  Future<ActivatedResponse> activate({
    String? profile,
    String? node,
    String? routing,
    bool tun = false,
  }) async {
    activated.add(tun);
    return const ActivatedResponse();
  }

  @override
  Future<Response> status() async => running
      ? const RunningResponse(
          entries: [CoreEntry(role: 'proxy', state: 'running')],
        )
      : const IdleResponse();
}

const _stock = RoutingInfo(id: 'd1', name: 'default', active: true);
final _stockDoc = <String, Object?>{
  'id': 'd1',
  'name': 'default',
  'rule_sets': <Object?>[],
  'rules': <Object?>[],
  'default_target': 'DefaultProxy',
};

const _basic = RoutingInfo(id: 'b1', name: 'basic', rules: 2, active: true);
Map<String, Object?> _basicDoc() => {
  'id': 'b1',
  'name': 'basic',
  'rule_sets': <Object?>[],
  'rules': <Object?>[
    {
      'domain_suffix': ['google.com'],
      'target': 'DefaultProxy',
    },
    {
      'process_name': ['steam'],
      'target': 'DefaultProxy',
    },
  ],
  'default_target': 'Direct',
};

Future<_Client> _open(
  WidgetTester tester,
  _Client client,
  QuickSubject subject, {
  bool running = false,
}) async {
  final session = DaemonSession(client);
  if (running) {
    session.entries = const [CoreEntry(role: 'proxy', state: 'running')];
    session.active = const PersistedEntry(routing: 'basic', tun: true);
  }
  addTearDown(session.dispose);
  await tester.pumpWidget(
    MaterialApp(
      home: Scaffold(
        body: Builder(
          builder: (context) => TextButton(
            onPressed: () => addQuickRule(
              context,
              client: client,
              session: session,
              subject: subject,
            ),
            child: const Text('open'),
          ),
        ),
      ),
    ),
  );
  await tester.tap(find.text('open'));
  await tester.pumpAndSettle();
  return client;
}

String _summary(WidgetTester tester) =>
    tester.widget<Text>(find.byKey(const ValueKey('quick-summary'))).data!;

bool _applyEnabled(WidgetTester tester) =>
    tester
        .widget<FilledButton>(find.byKey(const ValueKey('quick-apply')))
        .onPressed !=
    null;

void main() {
  testWidgets('stock routing: a new config is created and switched to', (
    tester,
  ) async {
    final client = await _open(
      tester,
      _Client([_stock], {'d1': _stockDoc}, running: true),
      const QuickAppSubject('/usr/bin/steam'),
      running: true,
    );

    expect(find.text('Process name  steam'), findsOneWidget);
    expect(_summary(tester), contains('new routing "my-rules"'));
    await tester.tap(find.byKey(const ValueKey('quick-target-Direct')));
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(const ValueKey('quick-apply')));
    await tester.pumpAndSettle();

    expect(client.upserted.single, {
      'name': 'my-rules',
      'rule_sets': <Object?>[],
      'rules': [
        {
          'process_name': ['steam'],
          'target': 'Direct',
        },
      ],
      'default_target': 'DefaultProxy',
    });
    expect(client.selected, ['my-rules']);
    expect(find.text('Switch routing'), findsOneWidget);
    await tester.tap(find.text('Confirm'));
    await tester.pumpAndSettle();
    expect(client.activated, [true]);
    expect(find.textContaining('and applied'), findsOneWidget);
  });

  testWidgets('user routing: appended at the end, apply confirm', (
    tester,
  ) async {
    final client = await _open(
      tester,
      _Client([_basic], {'b1': _basicDoc()}, running: true),
      const QuickDestSubject(
        '/usr/bin/firefox',
        host: 'cdn.example.org',
        isDomain: true,
      ),
      running: true,
    );

    // The registrable level is preselected; Proxy would merge into rule #1.
    expect(_summary(tester), contains('Added to rule #1'));
    await tester.tap(find.byKey(const ValueKey('quick-target-Block')));
    await tester.pumpAndSettle();
    expect(_summary(tester), contains('New rule #3 at the end of "basic"'));
    await tester.tap(find.byKey(const ValueKey('quick-apply')));
    await tester.pumpAndSettle();

    final rules = client.upserted.single['rules'] as List;
    expect(rules.last, {
      'domain_suffix': ['example.org'],
      'target': 'Block',
    });
    expect(client.upserted.single['id'], 'b1');
    expect(client.selected, isEmpty);
    expect(find.text('Apply routing'), findsOneWidget);
    await tester.tap(find.text('Cancel'));
    await tester.pumpAndSettle();
    expect(client.activated, isEmpty);
    expect(find.textContaining('applies on the next connect'), findsOneWidget);
  });

  testWidgets('user routing: merged into the matching rule', (tester) async {
    final client = await _open(
      tester,
      _Client([_basic], {'b1': _basicDoc()}),
      const QuickAppSubject('/usr/games/factorio'),
    );

    expect(_summary(tester), contains('Added to rule #2'));
    await tester.tap(find.byKey(const ValueKey('quick-apply')));
    await tester.pumpAndSettle();
    final rules = client.upserted.single['rules'] as List;
    expect(rules[1], {
      'process_name': ['steam', 'factorio'],
      'target': 'DefaultProxy',
    });
    expect(rules, hasLength(2));
    // Idle: no confirm, just saved.
    expect(find.text('Apply routing'), findsNothing);
    expect(find.textContaining('applies on the next connect'), findsOneWidget);
  });

  testWidgets('already routed and default-routed block Apply', (tester) async {
    await _open(
      tester,
      _Client([_basic], {'b1': _basicDoc()}),
      const QuickDestSubject(
        '/usr/bin/firefox',
        host: 'mail.google.com',
        isDomain: true,
      ),
    );
    expect(_summary(tester), contains('rule #1 of "basic" already sends'));
    expect(_applyEnabled(tester), isFalse);

    await tester.tap(find.byKey(const ValueKey('quick-target-Direct')));
    await tester.pumpAndSettle();
    // Rule #1 now shadows it (Proxy ≠ Direct).
    expect(_summary(tester), contains('would never fire'));
    expect(_applyEnabled(tester), isFalse);
  });

  testWidgets('shadowed: placing above is an explicit choice', (tester) async {
    final client = await _open(
      tester,
      _Client([_basic], {'b1': _basicDoc()}),
      const QuickDestSubject(
        '/usr/bin/firefox',
        host: 'mail.google.com',
        isDomain: true,
      ),
    );
    await tester.tap(find.byKey(const ValueKey('quick-target-Block')));
    await tester.pumpAndSettle();
    expect(_applyEnabled(tester), isFalse);

    await tester.ensureVisible(find.byKey(const ValueKey('quick-place-above')));
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(const ValueKey('quick-place-above')));
    await tester.pumpAndSettle();
    expect(_applyEnabled(tester), isTrue);
    await tester.tap(find.byKey(const ValueKey('quick-apply')));
    await tester.pumpAndSettle();
    final rules = client.upserted.single['rules'] as List;
    expect(rules.first, {
      'domain_suffix': ['google.com'],
      'target': 'Block',
    });
    expect(rules, hasLength(3));
  });

  testWidgets('IP destination uses a host CIDR', (tester) async {
    final client = await _open(
      tester,
      _Client([_basic], {'b1': _basicDoc()}),
      const QuickDestSubject(
        '/usr/bin/firefox',
        host: '203.0.113.9',
        isDomain: false,
      ),
    );
    expect(find.text('IP  203.0.113.9/32'), findsOneWidget);
    await tester.tap(find.byKey(const ValueKey('quick-target-Block')));
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(const ValueKey('quick-apply')));
    await tester.pumpAndSettle();
    expect((client.upserted.single['rules'] as List).last, {
      'ip_cidr': ['203.0.113.9/32'],
      'target': 'Block',
    });
  });

  test('suggested target is the opposite of the current route', () {
    const all = ['DefaultProxy', 'Direct', 'Block', 'Node'];
    expect(suggestedTarget('proxy', all), 'Direct');
    expect(suggestedTarget('direct', all), 'DefaultProxy');
    expect(suggestedTarget('blocked', all), 'DefaultProxy');
    expect(suggestedTarget('', all), 'DefaultProxy');
    expect(suggestedTarget('dpi', all), 'DefaultProxy');
    expect(
      suggestedTarget('proxy', const ['DefaultProxy', 'Block']),
      'DefaultProxy',
    );
  });

  testWidgets('proxied traffic preselects Direct', (tester) async {
    final client = await _open(
      tester,
      _Client([_basic], {'b1': _basicDoc()}),
      const QuickDestSubject(
        '/usr/bin/firefox',
        host: 'cdn.example.org',
        isDomain: true,
        route: 'proxy',
      ),
    );
    final chip = tester.widget<ChoiceChip>(
      find.byKey(const ValueKey('quick-target-Direct')),
    );
    expect(chip.selected, isTrue);
    // Direct is basic's default target, so the dialog says so.
    expect(_summary(tester), contains('by default'));
    await tester.tap(find.text('Cancel'));
    await tester.pumpAndSettle();
    expect(client.upserted, isEmpty);
  });

  testWidgets('direct traffic preselects Proxy', (tester) async {
    await _open(
      tester,
      _Client([_basic], {'b1': _basicDoc()}),
      const QuickAppSubject('/usr/bin/curl', route: 'direct'),
    );
    final chip = tester.widget<ChoiceChip>(
      find.byKey(const ValueKey('quick-target-DefaultProxy')),
    );
    expect(chip.selected, isTrue);
  });

  testWidgets('a destination rule can be limited to its app', (tester) async {
    final client = await _open(
      tester,
      _Client([_basic], {'b1': _basicDoc()}),
      const QuickDestSubject(
        '/usr/lib/firefox/firefox',
        host: 'cdn.example.org',
        isDomain: true,
      ),
    );
    expect(find.text('All apps'), findsOneWidget);
    await tester.tap(find.text('Only firefox'));
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(const ValueKey('quick-target-Block')));
    await tester.pumpAndSettle();
    await tester.tap(find.byKey(const ValueKey('quick-apply')));
    await tester.pumpAndSettle();
    expect((client.upserted.single['rules'] as List).last, {
      'process_name': ['firefox'],
      'domain_suffix': ['example.org'],
      'target': 'Block',
    });
  });

  testWidgets('an app rule ahead is explained, scoping resolves it', (
    tester,
  ) async {
    // basic's rule #2 sends all of steam to Proxy.
    await _open(
      tester,
      _Client([_basic], {'b1': _basicDoc()}),
      const QuickDestSubject(
        '/usr/bin/steam',
        host: 'cdn.example.org',
        isDomain: true,
      ),
    );
    await tester.tap(find.byKey(const ValueKey('quick-target-Block')));
    await tester.pumpAndSettle();
    expect(find.textContaining('choose "Only steam"'), findsOneWidget);
    expect(_applyEnabled(tester), isTrue);

    await tester.tap(find.text('Only steam'));
    await tester.pumpAndSettle();
    // Scoped, the whole-app rule #2 catches it first: explicit placement.
    expect(_summary(tester), contains('rule #2'));
    expect(_summary(tester), contains('would never fire'));
    expect(_applyEnabled(tester), isFalse);
  });
}
