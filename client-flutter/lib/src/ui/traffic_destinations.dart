import 'dart:async';

import 'package:material_ui/material_ui.dart';

import '../app/formats.dart';
import '../ipc/client.dart';
import '../wire/wire.dart';
import 'theme/app_colors.dart';
import 'theme/app_typography.dart';
import 'widgets/iron_widgets.dart';

/// The time window the destination list covers. The daemon applies it
/// (`since`), so a long session's history is not shipped just to be hidden.
enum DestinationWindow { fiveMinutes, hour, session }

/// How the destination list is ordered: most recently seen first (default —
/// "what is happening now") or by total bytes.
enum DestinationSort { lastSeen, bytes }

Duration? _windowSpan(DestinationWindow w) => switch (w) {
      DestinationWindow.fiveMinutes => const Duration(minutes: 5),
      DestinationWindow.hour => const Duration(hours: 1),
      DestinationWindow.session => null,
    };

String _windowLabel(DestinationWindow w) => switch (w) {
      DestinationWindow.fiveMinutes => '5 min',
      DestinationWindow.hour => '1 hour',
      DestinationWindow.session => 'Session',
    };

String _emptyLabel(DestinationWindow w) => switch (w) {
      DestinationWindow.fiveMinutes => 'No connections in the last 5 minutes.',
      DestinationWindow.hour => 'No connections in the last hour.',
      DestinationWindow.session => 'No connections yet this session.',
    };

/// The semantic colour for one route outcome (shared with the per-app route
/// chips): proxy = the desired path, direct = neutral, blocked = error, dpi =
/// the DPI-circumvented path.
Color routeOutcomeColor(String outcome, AppColors c) => switch (outcome) {
      'proxy' => c.routeProxy,
      'direct' => c.routeDirect,
      'blocked' => c.routeBlocked,
      'dpi' => c.routeDpi,
      _ => c.routeDirect,
    };

/// One app's destinations — which domains / IPs it talked to this session —
/// shown under its row on the Traffic screen. Polls `traffic_destinations`
/// for [app] every [pollInterval] while mounted (the caller mounts it only
/// while the row is expanded), with a time-window filter and a sort.
class AppDestinations extends StatefulWidget {
  const AppDestinations({
    super.key,
    required this.client,
    required this.app,
    this.pollInterval = const Duration(milliseconds: 1500),
    this.clock,
    this.onAddRule,
  });

  final DaemonClient client;

  /// The app key exactly as `traffic_apps` reports it (`''` = unattributed).
  final String app;
  final Duration pollInterval;

  /// The wall clock (tests pin it); null = [DateTime.now].
  final DateTime Function()? clock;

  /// Opens "Add routing rule" for a destination; null = no rule button.
  final void Function(DestinationTraffic d)? onAddRule;

  @override
  State<AppDestinations> createState() => _AppDestinationsState();
}

class _AppDestinationsState extends State<AppDestinations> {
  /// How many rows render before "Show all" — a browser can reach hundreds
  /// of hosts in a session (the daemon keeps up to 256 per app).
  static const _pageSize = 30;

  Timer? _timer;
  bool _loaded = false;
  bool _inFlight = false;
  List<DestinationTraffic> _rows = const [];
  DestinationWindow _window = DestinationWindow.session;
  DestinationSort _sort = DestinationSort.lastSeen;
  bool _showAll = false;

  DateTime _now() => (widget.clock ?? DateTime.now)();

  @override
  void initState() {
    super.initState();
    _poll();
    _timer = Timer.periodic(widget.pollInterval, (_) => _poll());
  }

  @override
  void dispose() {
    _timer?.cancel();
    super.dispose();
  }

  Future<void> _poll() async {
    if (_inFlight) return;
    _inFlight = true;
    final window = _window;
    final span = _windowSpan(window);
    final since =
        span == null ? null : _now().subtract(span).millisecondsSinceEpoch;
    final List<DestinationTraffic> rows;
    try {
      rows = await widget.client.trafficDestinations(app: widget.app, since: since);
    } on ClientException {
      return; // daemon hiccup — keep the last frame, try again next tick
    } finally {
      _inFlight = false;
    }
    if (!mounted) return;
    if (_window != window) {
      // The window changed while this poll was in flight: its rows belong
      // to the old window, so fetch again instead of showing them.
      _poll();
      return;
    }
    setState(() {
      _loaded = true;
      _rows = _sorted(rows);
    });
  }

  List<DestinationTraffic> _sorted(List<DestinationTraffic> rows) {
    final out = [...rows];
    int tiebreak(DestinationTraffic a, DestinationTraffic b) =>
        a.host.compareTo(b.host);
    switch (_sort) {
      case DestinationSort.lastSeen:
        out.sort((a, b) {
          final c = b.lastSeen.compareTo(a.lastSeen);
          return c != 0 ? c : tiebreak(a, b);
        });
      case DestinationSort.bytes:
        out.sort((a, b) {
          final c = b.total.compareTo(a.total);
          return c != 0 ? c : tiebreak(a, b);
        });
    }
    return out;
  }

  void _setWindow(DestinationWindow w) {
    if (w == _window) return;
    setState(() {
      _window = w;
      _showAll = false;
    });
    _poll();
  }

  void _setSort(DestinationSort s) {
    setState(() {
      _sort = s;
      _rows = _sorted(_rows);
    });
  }

  @override
  Widget build(BuildContext context) {
    final t = context.iron;
    final shown = _showAll ? _rows : _rows.take(_pageSize).toList();
    return Column(
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Wrap(
          spacing: 10,
          runSpacing: 8,
          crossAxisAlignment: WrapCrossAlignment.center,
          children: [
            IronSegmented<DestinationWindow>(
              segments: [
                for (final w in DestinationWindow.values) (w, _windowLabel(w)),
              ],
              selected: _window,
              onChanged: _setWindow,
            ),
            IronSegmented<DestinationSort>(
              segments: const [
                (DestinationSort.lastSeen, 'Recent'),
                (DestinationSort.bytes, 'Bytes'),
              ],
              selected: _sort,
              onChanged: _setSort,
            ),
          ],
        ),
        if (widget.app.isEmpty)
          Padding(
            padding: const EdgeInsets.only(top: 10),
            child: Text(
              'Connections whose owning application could not be identified.',
              style: Theme.of(context)
                  .textTheme
                  .bodySmall
                  ?.copyWith(color: t.faint),
            ),
          ),
        const SizedBox(height: 10),
        if (!_loaded)
          _note(context, 'Loading…')
        else if (_rows.isEmpty)
          _note(context, _emptyLabel(_window))
        else ...[
          for (var i = 0; i < shown.length; i++) ...[
            if (i > 0) const IronDivider(),
            _DestinationRow(
              d: shown[i],
              now: _now(),
              onAddRule: widget.onAddRule == null
                  ? null
                  : () => widget.onAddRule!(shown[i]),
            ),
          ],
          if (shown.length < _rows.length)
            Align(
              alignment: Alignment.centerLeft,
              child: TextButton(
                onPressed: () => setState(() => _showAll = true),
                child: Text('Show all ${_rows.length}'),
              ),
            ),
        ],
      ],
    );
  }

  Widget _note(BuildContext context, String message) => Padding(
        padding: const EdgeInsets.symmetric(vertical: 8),
        child: Text(message,
            style: Theme.of(context)
                .textTheme
                .bodySmall
                ?.copyWith(color: context.iron.dim)),
      );
}

/// One destination: an activity dot, the host (domain or IP) with its ports,
/// connection counts and last-seen age, and on the right the route badge and
/// the byte totals.
class _DestinationRow extends StatelessWidget {
  const _DestinationRow({required this.d, required this.now, this.onAddRule});

  final DestinationTraffic d;
  final DateTime now;
  final VoidCallback? onAddRule;

  @override
  Widget build(BuildContext context) {
    final t = context.iron;
    final colors = context.appColors;
    final small = context.monoBodySmall;
    final details = <InlineSpan>[
      if (d.ports.isNotEmpty) TextSpan(text: 'port ${d.ports.join(', ')} · '),
      TextSpan(
          text: d.connections == 1
              ? '1 connection'
              : '${d.connections} connections'),
      if (d.active > 0) TextSpan(text: ' (${d.active} open)'),
      if (d.failed > 0)
        TextSpan(
          text: ' · ${d.failed} with no data received',
          style: TextStyle(color: t.danger),
        ),
      TextSpan(text: ' · ${formatAgoMillis(d.lastSeen, now: now)}'),
    ];
    return Padding(
      key: ValueKey('destination-${d.host}'),
      padding: const EdgeInsets.symmetric(vertical: 8),
      child: Row(
        children: [
          Tooltip(
            message: d.isActive ? 'Open connection' : 'No open connection',
            child: Container(
              width: 8,
              height: 8,
              decoration: BoxDecoration(
                shape: BoxShape.circle,
                color: d.isActive ? colors.statusRunning : t.border,
              ),
            ),
          ),
          const SizedBox(width: 10),
          Expanded(
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Tooltip(
                  message: d.isDomain && d.ip.isNotEmpty
                      ? '${d.host} (${d.ip})'
                      : d.host,
                  child: Text(d.host,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: context.mono(13,
                          weight: FontWeight.w600, color: t.text)),
                ),
                const SizedBox(height: 2),
                Text.rich(
                  TextSpan(children: details),
                  maxLines: 2,
                  overflow: TextOverflow.ellipsis,
                  style: small?.copyWith(color: t.dim),
                ),
              ],
            ),
          ),
          const SizedBox(width: 8),
          Column(
            crossAxisAlignment: CrossAxisAlignment.end,
            children: [
              if (d.route.isNotEmpty)
                IronTag(d.route,
                    color: routeOutcomeColor(d.route, colors)),
              const SizedBox(height: 4),
              Text('↑ ${formatBytes(d.up)} · ↓ ${formatBytes(d.down)}',
                  style: small?.copyWith(color: t.dim)),
            ],
          ),
          if (onAddRule != null) ...[
            const SizedBox(width: 4),
            IconButton(
              key: ValueKey('add-rule-${d.host}'),
              tooltip: 'Add routing rule',
              visualDensity: VisualDensity.compact,
              iconSize: 18,
              color: t.dim,
              icon: const Icon(Icons.alt_route),
              onPressed: onAddRule,
            ),
          ],
        ],
      ),
    );
  }
}
