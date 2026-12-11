/// Widget tests for the Updates screen and its nav entry: the policy switches
/// persist through a read-modify-write of the settings document, "Check now"
/// runs a forced check, and the nav dot follows the offered update. The
/// `DaemonSession` is passive (no start(): no sockets, no timers) over a fake
/// client with canned replies.
library;

import 'dart:io';

import 'package:material_ui/material_ui.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/app/session.dart';
import 'package:iron_link_flutter/src/ipc/client.dart';
import 'package:iron_link_flutter/src/ui/app.dart';
import 'package:iron_link_flutter/src/ui/profile_menu.dart';
import 'package:iron_link_flutter/src/ui/theme/app_theme.dart';
import 'package:iron_link_flutter/src/ui/updates_page.dart';
import 'package:iron_link_flutter/src/ui/widgets/iron_widgets.dart';
import 'package:iron_link_flutter/src/wire/wire.dart';

const _offer = UpdateStatus(
  checkedAt: '2026-08-27T12:00:00Z',
  currentVersion: 'v1.2.3',
  available: true,
  latestVersion: 'v1.2.4',
  notesUrl: 'https://example.com/iron-link/notes/v1.2.4',
  transport: 'tunnel',
);

const _noOffer = UpdateStatus(
  checkedAt: '2026-08-27T12:00:00Z',
  currentVersion: 'v1.2.3',
  available: false,
  transport: 'tunnel',
);

class _FakeClient extends DaemonClient {
  _FakeClient() : super(endpoint: '/dev/null');

  /// The daemon's current document; get_settings serves a copy of it.
  Map<String, Object?> stored = Settings().toJson();
  final List<Settings> saved = [];
  final List<bool> checks = []; // the force flag of each check_update
  bool failSave = false;

  @override
  Future<Settings> getSettings() async => Settings.fromJson({...stored});

  @override
  Future<SettingsResponse> setSettings(Settings settings) async {
    if (failSave) throw const DaemonError('daemon said no');
    saved.add(settings);
    stored = settings.toJson();
    return SettingsResponse(settings: settings);
  }

  @override
  Future<UpdateStatus> checkUpdate({bool force = false}) async {
    checks.add(force);
    return _noOffer;
  }

  @override
  Future<ProfilesResponse> listProfiles() async =>
      ProfilesResponse(profiles: [profile], activeProfile: profile);

  /// The active profile's name, shown in the nav's profile pill.
  String profile = 'default';
}

/// The pinned wall clock: one day after the fixtures' checked_at.
final _now = DateTime.utc(2026, 8, 28, 12);

Future<(_FakeClient, DaemonSession)> _pumpPage(
  WidgetTester tester, {
  UpdateStatus? status = _noOffer,
  bool autoUpdate = true,
  DateTime? now,
}) async {
  final client = _FakeClient()
    ..stored = (Settings()..autoUpdate = autoUpdate).toJson();
  final session = DaemonSession(client)
    ..connected = true
    ..updateStatus = status;
  addTearDown(session.dispose);
  await tester.pumpWidget(
    MaterialApp(
      home: UpdatesPage(
        client: client,
        session: session,
        clock: () => now ?? _now,
      ),
    ),
  );
  await tester.pumpAndSettle();
  return (client, session);
}

/// The switch on the setting row titled [title].
Finder _switchOf(String title) => find.descendant(
  of: find.ancestor(
    of: find.text(title),
    matching: find.byType(IronSettingRow),
  ),
  matching: find.byType(IronSwitch),
);

Future<void> _pumpNav(
  WidgetTester tester,
  _FakeClient client,
  DaemonSession session, {
  required bool updateOffered,
  ThemeData? theme,
}) async {
  await tester.pumpWidget(
    MaterialApp(
      theme: theme,
      home: Scaffold(
        body: Column(
          crossAxisAlignment: CrossAxisAlignment.stretch,
          children: [
            NavBar(
              current: 0,
              connected: true,
              running: false,
              updateOffered: updateOffered,
              onSelect: (_) {},
              profile: ProfilePill(client: client, session: session),
            ),
          ],
        ),
      ),
    ),
  );
  await tester.pumpAndSettle();
}

void main() {
  group('UpdatesPage', () {
    testWidgets('shows versions, last check and the three policy switches', (
      tester,
    ) async {
      await _pumpPage(tester);
      expect(find.text('Updates'), findsOneWidget);
      expect(
        find.textContaining('Last successful check: yesterday ('),
        findsOneWidget,
      );
      expect(find.text('Check now'), findsOneWidget);
      expect(find.text('Check for updates automatically'), findsOneWidget);
      expect(find.text('Check through the tunnel'), findsOneWidget);
      expect(find.text('Check directly'), findsOneWidget);
    });

    testWidgets('the open-source licenses entry opens the license page', (
      tester,
    ) async {
      await _pumpPage(tester);
      final entry = find.text('Open-source licenses');
      await tester.scrollUntilVisible(entry, 200);
      expect(entry, findsOneWidget);

      await tester.tap(
        find.descendant(
          of: find.ancestor(of: entry, matching: find.byType(IronSettingRow)),
          matching: find.byType(IronButton),
        ),
      );
      await tester.pumpAndSettle();
      expect(find.byType(LicensePage), findsOneWidget);
      expect(find.text('iron-link'), findsWidgets);
    });

    testWidgets('a toggle saves only its flag over the current document', (
      tester,
    ) async {
      final (client, _) = await _pumpPage(tester);
      // Another editor changed a field after the page loaded; the toggle
      // must not write the page's stale copy back.
      client.stored = {...client.stored, 'log_level': 'debug'};

      await tester.tap(_switchOf('Check through the tunnel'));
      await tester.pumpAndSettle();

      final doc = client.saved.single;
      expect(doc.updateViaTunnel, isFalse);
      expect(doc.autoUpdate, isTrue);
      expect(doc.updateViaDirect, isTrue);
      expect(doc.logLevel, 'debug');

      await tester.tap(_switchOf('Check directly'));
      await tester.pumpAndSettle();
      expect(client.saved.last.updateViaDirect, isFalse);
      expect(client.saved.last.updateViaTunnel, isFalse);
      expect(
        find.text('Both transports are off — checks are disabled.'),
        findsOneWidget,
      );

      await tester.tap(_switchOf('Check for updates automatically'));
      await tester.pumpAndSettle();
      expect(client.saved.last.autoUpdate, isFalse);
      expect(client.saved, hasLength(3));
    });

    testWidgets('a failed save reports and shows the daemon state', (
      tester,
    ) async {
      final (client, _) = await _pumpPage(tester);
      client.failSave = true;
      await tester.tap(_switchOf('Check for updates automatically'));
      await tester.pumpAndSettle();
      expect(find.text('daemon said no'), findsOneWidget);
      expect(client.saved, isEmpty);
      final sw = tester.widget<IronSwitch>(
        _switchOf('Check for updates automatically'),
      );
      expect(sw.value, isTrue);
    });

    testWidgets('Check now runs a forced check', (tester) async {
      final (client, _) = await _pumpPage(tester);
      await tester.tap(find.text('Check now'));
      await tester.pumpAndSettle();
      expect(client.checks, [true]);
    });

    testWidgets('an offered update shows its version', (tester) async {
      final (_, session) = await _pumpPage(tester);
      session.updateStatus = _offer;
      session.notifyListeners();
      await tester.pumpAndSettle();
      expect(find.text('v1.2.4 available'), findsOneWidget);
    });
  });

  group('NavBar', () {
    setUpAll(() async {
      const families = ['SpaceGrotesk', 'PlusJakartaSans', 'JetBrainsMono'];
      for (final family in families) {
        final bytes = File('assets/fonts/$family.ttf').readAsBytesSync();
        await (FontLoader(
          family,
        )..addFont(Future.value(ByteData.sublistView(bytes)))).load();
      }
    });

    testWidgets('Updates sits between Doctor and Settings', (tester) async {
      final client = _FakeClient();
      final session = DaemonSession(client);
      addTearDown(session.dispose);
      await _pumpNav(tester, client, session, updateOffered: false);
      final doctor = tester.getCenter(find.text('Doctor')).dx;
      final updates = tester.getCenter(find.text('Updates')).dx;
      final settings = tester.getCenter(find.text('Settings')).dx;
      expect(doctor < updates && updates < settings, isTrue);
    });

    testWidgets('the Updates dot follows the offered update', (tester) async {
      final client = _FakeClient();
      final session = DaemonSession(client);
      addTearDown(session.dispose);
      await _pumpNav(tester, client, session, updateOffered: false);
      expect(find.byKey(const ValueKey('nav-badge')), findsNothing);

      await _pumpNav(tester, client, session, updateOffered: true);
      final badge = find.byKey(const ValueKey('nav-badge'));
      expect(badge, findsOneWidget);
      // It is the Updates item's dot, not another item's.
      final item = find
          .ancestor(of: badge, matching: find.byType(Column))
          .first;
      expect(
        find.descendant(of: item, matching: find.text('Updates')),
        findsOneWidget,
      );

      await _pumpNav(tester, client, session, updateOffered: false);
      expect(find.byKey(const ValueKey('nav-badge')), findsNothing);
    });

    // Measured with the bundled fonts and the app theme: the test font
    // renders every glyph as a full em square and overstates the width.
    testWidgets('fits the minimum window width', (tester) async {
      tester.view.physicalSize = const Size(600, 640); // main.dart minimum
      tester.view.devicePixelRatio = 1;
      addTearDown(tester.view.reset);
      // The pill caps the name's width, so a long one is the widest case.
      final client = _FakeClient()..profile = 'W' * 40;
      final session = DaemonSession(client);
      addTearDown(session.dispose);
      await _pumpNav(
        tester,
        client,
        session,
        updateOffered: true,
        theme: themeFamilies.first.dark,
      );
      expect(tester.takeException(), isNull);
    });
  });

  group('UpdatesPage check freshness', () {
    const staleText = 'The update feed is past its expiry date';
    const failingText = 'No successful check for';

    testWidgets('the age line keeps the absolute time as secondary text', (
      tester,
    ) async {
      await _pumpPage(tester, now: DateTime.utc(2026, 8, 27, 15));
      expect(
        find.textContaining('Last successful check: 3 hours ago ('),
        findsOneWidget,
      );
      expect(
        find.textContaining(RegExp(r'\(\d{4}-\d\d-\d\d \d\d:\d\d\)')),
        findsOneWidget,
      );
    });

    testWidgets('no completed check reads as none yet', (tester) async {
      await _pumpPage(
        tester,
        status: const UpdateStatus(
          currentVersion: 'v1.2.3',
          transport: 'tunnel',
        ),
      );
      expect(find.text('Last successful check: none yet'), findsOneWidget);
      expect(find.textContaining(failingText), findsNothing);
    });

    testWidgets('stale=true shows the feed warning and the notes link', (
      tester,
    ) async {
      await _pumpPage(
        tester,
        status: const UpdateStatus(
          checkedAt: '2026-08-27T12:00:00Z',
          currentVersion: 'v1.2.3',
          stale: true,
          latestVersion: 'v1.2.4',
          notesUrl: 'https://example.com/iron-link/notes/v1.2.4',
          transport: 'tunnel',
        ),
      );
      expect(find.textContaining(staleText), findsOneWidget);
      expect(find.text('Last release notes'), findsOneWidget);
      // A stale manifest is never offered.
      expect(find.text('v1.2.4 available'), findsNothing);
    });

    testWidgets('stale=false shows no feed warning', (tester) async {
      await _pumpPage(tester);
      expect(find.textContaining(staleText), findsNothing);
      expect(find.text('Last release notes'), findsNothing);
    });

    testWidgets('an old last success with auto-check on hints at failures', (
      tester,
    ) async {
      await _pumpPage(tester, now: DateTime.utc(2026, 9, 6, 12));
      expect(
        find.textContaining('Last successful check: 10 days ago'),
        findsOneWidget,
      );
      expect(
        find.textContaining('No successful check for 10 days'),
        findsOneWidget,
      );
    });

    testWidgets('no failing hint with auto-check off', (tester) async {
      await _pumpPage(
        tester,
        autoUpdate: false,
        now: DateTime.utc(2026, 9, 6, 12),
      );
      expect(find.textContaining(failingText), findsNothing);
    });

    testWidgets('no failing hint under the threshold', (tester) async {
      await _pumpPage(tester, now: DateTime.utc(2026, 9, 3, 11));
      expect(
        find.textContaining('Last successful check: 6 days ago'),
        findsOneWidget,
      );
      expect(find.textContaining(failingText), findsNothing);
    });

    testWidgets('no failing hint when the transports are disabled', (
      tester,
    ) async {
      await _pumpPage(
        tester,
        status: const UpdateStatus(
          checkedAt: '2026-08-27T12:00:00Z',
          currentVersion: 'v1.2.3',
          transport: 'disabled',
        ),
        now: DateTime.utc(2026, 9, 6, 12),
      );
      expect(find.textContaining(failingText), findsNothing);
      expect(
        find.text('Checks are disabled by the transport settings.'),
        findsOneWidget,
      );
    });

    testWidgets('a daemon without update support shows nothing new', (
      tester,
    ) async {
      await _pumpPage(tester, status: null, now: DateTime.utc(2026, 9, 6, 12));
      expect(
        find.text('This daemon does not support update checks.'),
        findsOneWidget,
      );
      expect(find.textContaining('Last successful check'), findsNothing);
      expect(find.textContaining(staleText), findsNothing);
      expect(find.textContaining(failingText), findsNothing);
      expect(find.text('Last release notes'), findsNothing);
    });
  });
}
