/// macOS menu-bar backend: drives an NSStatusItem + NSMenu owned by the app's
/// Swift runner (macos/Runner/TrayHost.swift) over the same `iron_link/tray`
/// method channel the Windows runner serves. The shared [TrayController]
/// builds the menu/state; this serializes the menu and the icon pixels to
/// native and routes native clicks back into the actions.
///
/// Channel protocol (Dart → native):
///   - `setMenu {items}`: the [serializeTrayMenu] snapshot,
///   - `setIcon {pointSize, reps: [{pixels, width, height}]}`: straight RGBA
///     bitmaps, one NSImage representation each, drawn at [pointSize] points,
///   - `show` / `hide`: add / remove the status item.
///
/// Native → Dart: `onMenuItem {id}`.
///
/// Unlike Windows there is no `onTrayClick`: a status item with a menu opens
/// that menu on click (the platform convention), so the window is surfaced via
/// the "Show iron-link" entry or the Dock icon (handled natively).
library;

import 'package:flutter/services.dart';

import '../../ui/theme/status_palette.dart';
import 'tray_controller.dart';
import 'tray_icon.dart';
import 'tray_menu_item.dart';

class MacosTray extends TrayController {
  MacosTray({required super.client, required super.session});

  // Must match the channel name in macos/Runner/MainFlutterWindow.swift.
  static const _channel = MethodChannel('iron_link/tray');

  /// The icon's size in points. Menu-bar extras are 16–22 pt tall glyphs in
  /// a ~22–24 pt bar; the emblem is a filled disc, so 18 pt matches the
  /// visual weight of the system extras without touching the bar edges.
  static const pointSize = 18;

  // Status-dot colors shared with the in-app indicators via StatusPalette.
  static const _dotOff = StatusPalette.off;
  static const _dotConnecting = StatusPalette.connecting;
  static const _dotConnected = StatusPalette.connected;

  TrayIconRenderer? _icons;
  final _byId = <int, TrayMenuItem>{}; // current menu, for click routing

  @override
  Future<void> platformStart(List<TrayMenuItem> menu, TrayState state) async {
    _channel.setMethodCallHandler(_onNative);
    _icons = await TrayIconRenderer.load();
    await platformSetIcon(state);
    await platformSetMenu(menu);
    await _channel.invokeMethod('show');
    // The menu bar always hosts status items: once shown, close hides.
    await enableCloseToTray();
  }

  Future<dynamic> _onNative(MethodCall call) async {
    switch (call.method) {
      case 'onMenuItem':
        final id = (call.arguments as Map)['id'] as int;
        final it = _byId[id];
        if (it != null && it.isEnabled && !it.isSubmenu) it.onClick?.call();
    }
    return null;
  }

  @override
  Future<void> platformSetMenu(List<TrayMenuItem> menu) async {
    _byId.clear();
    indexTrayMenu(menu, _byId);
    await _channel.invokeMethod('setMenu', {'items': serializeTrayMenu(menu)});
  }

  @override
  Future<void> platformSetIcon(TrayState state) async {
    final icons = _icons;
    if (icons == null) return;
    final color = switch (state) {
      TrayState.off => _dotOff,
      TrayState.connecting => _dotConnecting,
      TrayState.connected => _dotConnected,
    };
    // 1x and 2x pixels for the same point size; AppKit picks per display.
    // A colour image (never a template: the dot carries state), so the halo
    // keeps the dark badge visible on a dark menu bar too.
    final bmps = await icons.render(
      color,
      sizes: const [pointSize, pointSize * 2],
      halo: true,
    );
    await _channel.invokeMethod('setIcon', {
      'pointSize': pointSize,
      'reps': [
        for (final b in bmps)
          {'pixels': b.rgba, 'width': b.size, 'height': b.size},
      ],
    });
  }

  @override
  Future<void> platformDispose() async {
    try {
      await _channel.invokeMethod('hide');
    } catch (_) {
      // The engine may already be tearing down; nothing to clean up Dart-side.
    }
    _channel.setMethodCallHandler(null);
    _icons?.dispose();
    _icons = null;
  }
}
