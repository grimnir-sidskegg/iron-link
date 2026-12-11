/// Platform-neutral tray menu model. Every backend consumes this: the Linux
/// backend serves it as a `com.canonical.dbusmenu` tree; the Windows and macOS
/// backends serialize it across a method channel to build a native menu.
library;

/// One entry in the tray menu. Items may nest (a submenu carries [children])
/// and may be radio/checkbox toggles ([toggleType] + live [toggleState]).
class TrayMenuItem {
  TrayMenuItem({
    required this.id,
    this.label = '',
    this.labelFn,
    this.isSeparator = false,
    this.enabled,
    this.onClick,
    this.children = const [],
    this.toggleType,
    this.toggleState,
  });

  final int id;
  final String label;

  /// A live label, evaluated each draw (e.g. a node row whose `●`/`○` marker
  /// tracks the current selection). Wins over [label] when set.
  final String Function()? labelFn;
  final bool isSeparator;

  /// null ⇒ always enabled. Evaluated live each time the menu is drawn.
  final bool Function()? enabled;
  final void Function()? onClick;

  /// Submenu entries (empty for a leaf).
  final List<TrayMenuItem> children;

  /// 'radio' | 'checkmark' | null (not a toggle).
  final String? toggleType;

  /// Live toggle state: 1 = on, 0 = off. Evaluated each time the menu is drawn.
  final int Function()? toggleState;

  String get displayLabel => labelFn?.call() ?? label;
  bool get isSubmenu => children.isNotEmpty;
  bool get isEnabled => !isSeparator && (enabled?.call() ?? true);
}

/// Serializes [items] for a native menu built across the `iron_link/tray`
/// method channel (shared by the Windows and macOS backends). Labels, enabled
/// and toggle state are evaluated now, so the native side gets a snapshot: a
/// separator is `{'type': 'separator'}`, a submenu nests under `'submenu'`,
/// and a toggle carries `'checked'` (a host that draws no checkmark ignores
/// it).
List<Object?> serializeTrayMenu(List<TrayMenuItem> items) => [
  for (final it in items)
    if (it.isSeparator)
      {'type': 'separator'}
    else
      {
        'id': it.id,
        'label': it.displayLabel,
        'enabled': it.isEnabled,
        if (it.toggleType != null) 'checked': it.toggleState?.call() == 1,
        if (it.isSubmenu) 'submenu': serializeTrayMenu(it.children),
      },
];

/// Flattens [items] (submenus included) into [into], keyed by id: the lookup
/// a channel backend uses to route a native click back to its item.
void indexTrayMenu(List<TrayMenuItem> items, Map<int, TrayMenuItem> into) {
  for (final it in items) {
    into[it.id] = it;
    if (it.isSubmenu) indexTrayMenu(it.children, into);
  }
}
