/// Settings → Diagnostics: the control-SNI list editor (add / validate /
/// remove) and the bulk test URL round-trip through set_settings; a daemon
/// that predates the block gets it only once something is set.
library;

import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/app/session.dart';
import 'package:iron_link_flutter/src/app/theme_controller.dart';
import 'package:iron_link_flutter/src/ipc/client.dart';
import 'package:iron_link_flutter/src/ui/settings_page.dart';
import 'package:iron_link_flutter/src/wire/wire.dart';
import 'package:material_ui/material_ui.dart';

class _FakeClient extends DaemonClient {
  _FakeClient(this.doc) : super(endpoint: '/dev/null');

  Map<String, Object?> doc;
  final List<Map<String, Object?>> sent = [];

  @override
  Future<Settings> getSettings() async => Settings.fromJson(doc);

  @override
  Future<SettingsResponse> setSettings(Settings settings) async {
    final json = settings.toJson();
    sent.add(json);
    doc = json;
    return SettingsResponse(settings: Settings.fromJson(json));
  }
}

Future<void> _pump(WidgetTester tester, DaemonClient client) async {
  tester.view.physicalSize = const Size(1200, 5000);
  tester.view.devicePixelRatio = 1.0;
  addTearDown(tester.view.reset);
  final session = DaemonSession(client);
  addTearDown(session.dispose);
  await tester.pumpWidget(
    MaterialApp(
      home: SettingsPage(
        client: client,
        session: session,
        themeController: ThemeController.defaults(),
      ),
    ),
  );
  await tester.pumpAndSettle();
}

Finder _bulkField() => find.descendant(
  of: find
      .ancestor(of: find.text('Bulk test URL'), matching: find.byType(Row))
      .first,
  matching: find.byType(TextField),
);

Future<void> _save(WidgetTester tester) async {
  await tester.tap(find.byType(FloatingActionButton));
  await tester.pumpAndSettle();
}

void main() {
  testWidgets('control SNIs and bulk URL round-trip through set_settings', (
    tester,
  ) async {
    final client = _FakeClient(
      Settings().toJson()
        ..['diagnostics'] = {
          'control_snis': ['www.example.com'],
          'bulk_url': '',
        },
    );
    await _pump(tester, client);
    expect(find.widgetWithText(InputChip, 'www.example.com'), findsOneWidget);

    final add = find.byKey(const ValueKey('add-control-sni'));
    // Validation: not a hostname, then a duplicate.
    await tester.enterText(add, 'not a host');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pump();
    expect(find.textContaining('Not a hostname'), findsOneWidget);
    await tester.enterText(add, 'WWW.example.com');
    await tester.testTextInput.receiveAction(TextInputAction.done);
    await tester.pump();
    expect(find.text('Already in the list'), findsOneWidget);
    // A good one lands as a chip, lowercased.
    await tester.enterText(add, 'CDN.Example.NET');
    await tester.tap(find.byTooltip('Add control SNI'));
    await tester.pump();
    expect(find.widgetWithText(InputChip, 'cdn.example.net'), findsOneWidget);
    expect(find.text('Already in the list'), findsNothing);
    // Remove the first.
    await tester.tap(
      find
          .descendant(
            of: find.widgetWithText(InputChip, 'www.example.com'),
            matching: find.byType(Icon),
          )
          .last,
    );
    await tester.pump();
    expect(find.widgetWithText(InputChip, 'www.example.com'), findsNothing);

    await tester.enterText(_bulkField(), ' https://example.com/blob ');
    await _save(tester);

    final sent = client.sent.single['diagnostics'] as Map<String, Object?>;
    expect(sent['control_snis'], ['cdn.example.net']);
    expect(sent['bulk_url'], 'https://example.com/blob');

    // Reload from the stored document: the editor shows what was saved.
    await tester.pumpWidget(const SizedBox());
    await _pump(tester, client);
    expect(find.widgetWithText(InputChip, 'cdn.example.net'), findsOneWidget);
    expect(
      tester.widget<TextField>(_bulkField()).controller!.text,
      'https://example.com/blob',
    );
  });

  testWidgets('an older daemon gets no diagnostics key until one is set', (
    tester,
  ) async {
    final client = _FakeClient(Settings().toJson()); // no diagnostics block
    await _pump(tester, client);
    await _save(tester);
    expect(client.sent.single.containsKey('diagnostics'), isFalse);

    await tester.enterText(
      find.byKey(const ValueKey('add-control-sni')),
      'www.example.org',
    );
    await tester.tap(find.byTooltip('Add control SNI'));
    await tester.pump();
    await _save(tester);
    expect(client.sent.last['diagnostics'], {
      'control_snis': ['www.example.org'],
      'bulk_url': '',
    });
  });
}
