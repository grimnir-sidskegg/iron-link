/// The macOS tray backend's channel traffic: start-up order (icon, menu,
/// show, then close-to-tray), the menu snapshot, the icon payload (1x + 2x
/// straight RGBA at one point size), click dispatch from native back into the
/// shared actions, and the hide on dispose.
library;

import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/app/session.dart';
import 'package:iron_link_flutter/src/ipc/client.dart';
import 'package:iron_link_flutter/src/platform/tray/macos_tray.dart';
import 'package:iron_link_flutter/src/platform/tray/tray_menu_item.dart';
import 'package:iron_link_flutter/src/wire/wire.dart';

const _tray = MethodChannel('iron_link/tray');
const _wm = MethodChannel('window_manager');

/// One node, no daemon behind it; activations are recorded.
class _Client extends DaemonClient {
  _Client() : super(endpoint: '/dev/null');

  int activated = 0;

  @override
  Future<List<NodeInfo>> listNodes({String? profile}) async => const [
    NodeInfo(id: 'n1', name: 'Tokyo', active: true),
  ];

  @override
  Future<ActivatedResponse> activate({
    String? profile,
    String? node,
    String? routing,
    bool tun = false,
  }) async {
    activated++;
    return const ActivatedResponse();
  }

  @override
  Future<Response> status() async => const IdleResponse();
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  final messenger =
      TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;

  late List<MethodCall> trayCalls;
  late List<String> wmCalls;

  setUp(() {
    trayCalls = [];
    wmCalls = [];
    messenger.setMockMethodCallHandler(_tray, (call) async {
      trayCalls.add(call);
      return null;
    });
    messenger.setMockMethodCallHandler(_wm, (call) async {
      wmCalls.add(call.method);
      if (call.method.startsWith('is')) return false;
      return null;
    });
  });

  tearDown(() {
    messenger.setMockMethodCallHandler(_tray, null);
    messenger.setMockMethodCallHandler(_wm, null);
  });

  /// Delivers a native → Dart call on the tray channel.
  Future<void> fromNative(String method, Object? args) async {
    await messenger.handlePlatformMessage(
      _tray.name,
      const StandardMethodCodec().encodeMethodCall(MethodCall(method, args)),
      (_) {},
    );
  }

  Future<(MacosTray, _Client)> started() async {
    final client = _Client();
    final session = DaemonSession(client);
    addTearDown(session.dispose);
    final tray = MacosTray(client: client, session: session);
    await tray.init();
    await pumpEventQueue();
    return (tray, client);
  }

  List<Object?> lastMenu() =>
      (trayCalls.lastWhere((c) => c.method == 'setMenu').arguments
              as Map)['items']
          as List<Object?>;

  test('start-up: icon, menu, show, then close-to-tray', () async {
    await started();
    final order = trayCalls.map((c) => c.method).toList();
    expect(order.indexOf('setIcon'), lessThan(order.indexOf('show')));
    expect(order.indexOf('setMenu'), lessThan(order.indexOf('show')));
    expect(order, isNot(contains('hide')));
    expect(wmCalls, contains('setPreventClose'));
  });

  test(
    'the menu snapshot: ids, labels, enabled, separators, submenu',
    () async {
      await started();
      final items = lastMenu();
      expect(items, [
        {'id': 1, 'label': 'Connect', 'enabled': true},
        {'id': 2, 'label': 'Disconnect', 'enabled': false},
        {'type': 'separator'},
        {
          'id': 6,
          'label': 'Select Node',
          'enabled': true,
          'submenu': [
            {'id': 100, 'label': '●  Tokyo', 'enabled': true},
          ],
        },
        {'type': 'separator'},
        {'id': 4, 'label': 'Show iron-link', 'enabled': true},
        {'id': 5, 'label': 'Quit', 'enabled': true},
      ]);
    },
  );

  test('a toggle item carries its checked state', () {
    final items = serializeTrayMenu([
      TrayMenuItem(
        id: 1,
        label: 'On',
        toggleType: 'checkmark',
        toggleState: () => 1,
      ),
      TrayMenuItem(id: 2, label: 'Off', toggleType: 'radio'),
      TrayMenuItem(id: 3, label: 'Plain'),
    ]);
    expect(items, [
      {'id': 1, 'label': 'On', 'enabled': true, 'checked': true},
      {'id': 2, 'label': 'Off', 'enabled': true, 'checked': false},
      {'id': 3, 'label': 'Plain', 'enabled': true},
    ]);
  });

  test('the icon payload: 18 pt, 1x + 2x straight RGBA', () async {
    await started();
    final args =
        trayCalls.firstWhere((c) => c.method == 'setIcon').arguments as Map;
    expect(args['pointSize'], MacosTray.pointSize);
    final reps = (args['reps'] as List).cast<Map<Object?, Object?>>();
    expect(reps.map((r) => r['width']), [18, 36]);
    for (final r in reps) {
      final w = r['width']! as int;
      expect(r['height'], w);
      final px = r['pixels']! as Uint8List;
      expect(px.length, w * w * 4);
      // The bottom-right status dot is opaque grey (idle): R == G == B.
      final i = ((w * 0.74).floor() * w + (w * 0.74).floor()) * 4;
      expect(px[i + 3], 255);
      expect(px[i], px[i + 1]);
      expect(px[i + 1], px[i + 2]);
      // A corner outside the round emblem stays transparent.
      expect(px[3], 0);
    }
  });

  test(
    'a native click runs the item; disabled and unknown ids are ignored',
    () async {
      final (_, client) = await started();

      await fromNative('onMenuItem', {'id': 2}); // Disconnect, disabled: idle
      await fromNative('onMenuItem', {'id': 999});
      await pumpEventQueue();
      expect(client.activated, 0);

      await fromNative('onMenuItem', {'id': 1}); // Connect
      await pumpEventQueue();
      expect(client.activated, 1);

      wmCalls.clear();
      await fromNative('onMenuItem', {'id': 4}); // Show iron-link
      await pumpEventQueue();
      expect(wmCalls, containsAllInOrder(['show', 'focus']));
    },
  );

  test('Quit removes the status item, then lets the window close', () async {
    await started();
    wmCalls.clear();
    await fromNative('onMenuItem', {'id': 5});
    await pumpEventQueue();
    expect(trayCalls.last.method, 'hide');
    expect(wmCalls, containsAllInOrder(['setPreventClose', 'destroy']));
  });
}
