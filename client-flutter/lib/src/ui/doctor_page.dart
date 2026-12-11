import 'dart:io' show FileSystemException, Platform, File;

import 'package:file_selector/file_selector.dart';
import 'package:flutter/services.dart' show Clipboard, ClipboardData;
import 'package:material_ui/material_ui.dart';

import '../app/diag_report.dart';
import '../app/session.dart';
import '../app/version.dart';
import '../ipc/client.dart';
import '../wire/wire.dart';
import 'app.dart';
import 'node_ladder.dart';
import 'theme/app_colors.dart';
import 'theme/app_typography.dart';
import 'widgets/iron_widgets.dart';

/// Asks the user where to save the report; null when cancelled.
typedef ReportPathPicker = Future<String?> Function(String suggestedName);

/// Writes [text] to [path].
typedef ReportFileWriter = Future<void> Function(String path, String text);

/// Puts [text] on the clipboard.
typedef ClipboardWriter = Future<void> Function(String text);

Future<String?> _pickWithDialog(String suggestedName) async {
  final location = await getSaveLocation(
    suggestedName: suggestedName,
    acceptedTypeGroups: const [
      XTypeGroup(label: 'Text report', extensions: ['txt']),
      XTypeGroup(label: 'JSON report', extensions: ['json']),
    ],
  );
  return location?.path;
}

Future<void> _writeFile(String path, String text) =>
    File(path).writeAsString(text);

Future<void> _copy(String text) => Clipboard.setData(ClipboardData(text: text));

/// The "Doctor" tab — the full diagnosis of one node plus this device and
/// network. On top, the staged node ladder (the same one the node menu's
/// Diagnose shows) for the active node or one picked here; below, the
/// device/network checks; then the heavier on-demand probes (every node,
/// network report, docker/LAN forwarding). Everything collected while the
/// page is open can be copied or saved as one report. A check that found a
/// fixable setting offers an Apply action; nothing changes until accepted.
class DoctorPage extends StatefulWidget {
  const DoctorPage({
    super.key,
    required this.client,
    this.session,
    this.initialNode,
    this.pickSavePath = _pickWithDialog,
    this.writeFile = _writeFile,
    this.copyText = _copy,
  });

  final DaemonClient client;

  /// Supplies the daemon version and the running session's TUN / routing
  /// for the report; optional so the page works stand-alone.
  final DaemonSession? session;

  /// Node id to diagnose first; null = the active node.
  final String? initialNode;

  /// The save dialog; injected in tests.
  final ReportPathPicker pickSavePath;

  /// The file write; injected in tests.
  final ReportFileWriter writeFile;

  /// The clipboard write; injected in tests.
  final ClipboardWriter copyText;

  @override
  State<DoctorPage> createState() => _DoctorPageState();
}

class _DoctorPageState extends State<DoctorPage> {
  List<DoctorCheck>? _checks; // null until the first run completes
  DiagnosisInfo? _diagnosis; // the ladder of the latest run
  List<DoctorCheck>? _nodeChecks; // null until "probe all nodes" is pressed
  List<DoctorCheck>? _netReport; // null until "network report" is pressed
  List<DoctorCheck>? _dockerChecks; // null until the docker "check" is pressed
  bool _running = false;
  bool _runningNodes = false;
  bool _runningNet = false;
  bool _runningDocker = false;
  bool _exporting = false;
  bool _hideAddresses = false;
  String? _error;

  /// Dialable nodes of the active profile, for the picker (null until
  /// listed, or when listing failed — the picker then hides).
  List<NodeInfo>? _nodes;

  /// The picked node id; null = the active node.
  String? _node;

  /// Every ladder run while the page is open, latest per node, in run order
  /// — all of them go into the report.
  final List<DiagnosisInfo> _ladders = [];

  @override
  void initState() {
    super.initState();
    _node = widget.initialNode;
    _loadNodes();
    _run();
  }

  Future<void> _loadNodes() async {
    try {
      final nodes = await widget.client.listNodes();
      if (!mounted) return;
      setState(() => _nodes = nodes.where((n) => !n.isGroup).toList());
    } on ClientException {
      // The picker is optional; the run itself reports daemon trouble.
    }
  }

  Future<void> _run() async {
    setState(() {
      _running = true;
      _error = null;
    });
    try {
      final reply = await widget.client.doctorReport(node: _node);
      if (!mounted) return;
      setState(() {
        _checks = reply.checks;
        _diagnosis = reply.diagnosis;
        final d = reply.diagnosis;
        if (d != null) {
          _ladders
            ..removeWhere((l) => l.node == d.node)
            ..add(d);
        }
      });
    } on ClientException catch (e) {
      if (!mounted) return;
      setState(() => _error = e.message);
    } finally {
      if (mounted) setState(() => _running = false);
    }
  }

  void _pickNode(String? id) {
    if (id == _node) return;
    setState(() => _node = id);
    _run();
  }

  /// Probes every node's camouflage (the heavier sweep behind its own button).
  Future<void> _runAllNodes() async {
    setState(() => _runningNodes = true);
    final checks = await guard(context, () => widget.client.doctorNodes());
    if (!mounted) return;
    setState(() {
      if (checks != null) _nodeChecks = checks;
      _runningNodes = false;
    });
  }

  /// Runs the heavier "Network report" — provider reachability, DNS integrity,
  /// transports. Read-only; characterizes the SHAPE of blocking on this network.
  Future<void> _runNetworkReport() async {
    setState(() => _runningNet = true);
    final checks = await guard(context, () => widget.client.networkReport());
    if (!mounted) return;
    setState(() {
      if (checks != null) _netReport = checks;
      _runningNet = false;
    });
  }

  /// Runs the Linux-only docker / LAN-forwarding ↔ host-firewall check (its own
  /// section). A local read on the daemon; returns one row, or empty off Linux.
  Future<void> _runDocker() async {
    setState(() => _runningDocker = true);
    final checks = await guard(context, () => widget.client.forwardingCheck());
    if (!mounted) return;
    setState(() {
      if (checks != null) _dockerChecks = checks;
      _runningDocker = false;
    });
  }

  /// Applies a check's remedy by editing the effective settings document in
  /// place (whichever DNS levers the remedy carries) and sending it back, then
  /// re-runs so the row reflects the fix.
  Future<void> _apply(DoctorRemedy remedy) async {
    final ok = await guardOk(context, () async {
      final settings = await widget.client.getSettings();
      if (remedy.dnsStrategy != null) {
        settings.dns.strategy = remedy.dnsStrategy!;
      }
      if (remedy.dnsServers != null) settings.dns.servers = remedy.dnsServers!;
      if (remedy.dnsViaTunnel != null) {
        settings.dns.viaTunnel = remedy.dnsViaTunnel!;
      }
      final reply = await widget.client.setSettings(settings);
      if (reply.needsReactivation && mounted) {
        showSnack(
          context,
          'Saved — reconnect to apply it to the running session.',
        );
      }
    });
    if (ok && mounted) await _run();
  }

  // ---- export ---------------------------------------------------------------

  /// Assembles the report from everything collected so far, plus a fresh
  /// settings summary (left out when the daemon cannot be read).
  Future<DiagReport> _buildReport() async {
    Settings? settings;
    try {
      settings = await widget.client.getSettings();
    } on ClientException {
      settings = null;
    }
    final session = widget.session;
    return DiagReport(
      generatedAt: DateTime.now().toUtc(),
      clientVersion: clientVersion,
      daemonVersion: session?.daemonVersion,
      os: '${Platform.operatingSystem} ${Platform.operatingSystemVersion}',
      ladders: List.of(_ladders),
      sections: [
        if (_checks != null) DiagSection('Device and network', _checks!),
        if (_nodeChecks != null) DiagSection('All nodes', _nodeChecks!),
        if (_netReport != null) DiagSection('Network report', _netReport!),
        if (_dockerChecks != null)
          DiagSection('Docker / LAN forwarding', _dockerChecks!),
      ],
      settings: DiagSettingsSummary.from(
        settings,
        session != null && session.isRunning ? session.active : null,
      ),
    );
  }

  Future<void> _copyReport() async {
    setState(() => _exporting = true);
    try {
      final report = await _buildReport();
      await widget.copyText(report.toText(hideAddresses: _hideAddresses));
      if (mounted) showSnack(context, 'Report copied to the clipboard');
    } finally {
      if (mounted) setState(() => _exporting = false);
    }
  }

  /// Saves the report where the user picks: JSON when the chosen name ends
  /// in `.json`, plain text otherwise.
  Future<void> _saveReport() async {
    final stamp = DateTime.now()
        .toUtc()
        .toIso8601String()
        .replaceAll(RegExp(r'[-:]'), '')
        .split('.')
        .first;
    final path = await widget.pickSavePath('iron-link-doctor-${stamp}Z.txt');
    if (path == null || !mounted) return; // cancelled
    setState(() => _exporting = true);
    try {
      final report = await _buildReport();
      final body = path.toLowerCase().endsWith('.json')
          ? report.toJsonText(hideAddresses: _hideAddresses)
          : report.toText(hideAddresses: _hideAddresses);
      await widget.writeFile(path, body);
      if (mounted) showSnack(context, 'Report saved to $path');
    } on FileSystemException catch (e) {
      if (mounted) {
        showSnack(context, 'Could not save: ${e.message}', error: true);
      }
    } finally {
      if (mounted) setState(() => _exporting = false);
    }
  }

  @override
  Widget build(BuildContext context) {
    final t = context.iron;
    final ready = _checks != null && !_exporting;
    return Scaffold(
      backgroundColor: t.panel,
      body: Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          // Screen-title row: title + subtitle, the export controls and the
          // refresh.
          Padding(
            padding: const EdgeInsets.fromLTRB(24, 16, 24, 8),
            child: Row(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Expanded(
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Text('Doctor', style: context.screenTitle),
                      Padding(
                        padding: const EdgeInsets.only(top: 2),
                        child: Text(
                          'Node, device and network diagnosis.',
                          style: Theme.of(context).textTheme.bodyMedium
                              ?.copyWith(color: t.dim),
                        ),
                      ),
                    ],
                  ),
                ),
                const SizedBox(width: 12),
                Tooltip(
                  message: 'Mask IP addresses and hostnames in the report',
                  child: Row(
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      Text(
                        'Hide addresses',
                        style: Theme.of(context).textTheme.bodySmall
                            ?.copyWith(color: t.dim),
                      ),
                      const SizedBox(width: 8),
                      IronSwitch(
                        key: const ValueKey('hide-addresses'),
                        value: _hideAddresses,
                        onChanged: (v) => setState(() => _hideAddresses = v),
                      ),
                    ],
                  ),
                ),
                const SizedBox(width: 12),
                IronButton(
                  label: 'Copy report',
                  icon: Icons.copy_all_outlined,
                  onPressed: ready ? _copyReport : null,
                ),
                const SizedBox(width: 8),
                IronButton(
                  label: 'Save report',
                  icon: Icons.save_alt,
                  onPressed: ready ? _saveReport : null,
                ),
                const SizedBox(width: 8),
                IronIconButton(
                  icon: Icons.refresh,
                  tooltip: 'Run the checks again',
                  onPressed: _running ? null : _run,
                ),
              ],
            ),
          ),
          if (_running)
            LinearProgressIndicator(
              minHeight: 2,
              backgroundColor: t.border,
              color: t.accent,
            ),
          Expanded(child: _body()),
        ],
      ),
    );
  }

  Widget _body() {
    if (_error != null) {
      return _Centered(
        icon: Icons.error_outline,
        color: context.iron.danger,
        text: _error!,
      );
    }
    final checks = _checks;
    if (checks == null) {
      return const Center(child: CircularProgressIndicator());
    }

    final children = <Widget>[
      // ---- Node: the staged ladder for the active / picked node ----------
      _sectionHeader('Node', action: _nodePicker()),
      _ladderCard(),
      // ---- Device and network: the auto-run battery ----------------------
      _sectionHeader(
        'Device and network',
        action: _actionButton(
          label: 'Run checks',
          icon: Icons.refresh,
          running: _running,
          onPressed: _running ? null : _run,
        ),
      ),
      _summary(checks),
      for (final c in checks) _CheckCard(check: c, onApply: _apply),
      // ---- All nodes: the camouflage sweep -------------------------------
      _sectionHeader(
        'All nodes',
        action: _actionButton(
          label: 'Probe all nodes',
          icon: Icons.lan_outlined,
          running: _runningNodes,
          onPressed: _runningNodes ? null : _runAllNodes,
        ),
      ),
    ];
    final nodeChecks = _nodeChecks;
    if (nodeChecks == null) {
      children.add(
        _hint('Checks the TLS camouflage of every node in the profile.'),
      );
    } else if (nodeChecks.isEmpty) {
      children.add(_hint('No TLS-bearing nodes to probe.'));
    } else {
      for (final c in nodeChecks) {
        children.add(_CheckCard(check: c, onApply: _apply));
      }
    }

    // ---- Network report: provider reachability / DNS integrity / transports.
    children.add(
      _sectionHeader(
        'Network report',
        action: _actionButton(
          label: 'Run',
          icon: Icons.travel_explore,
          running: _runningNet,
          onPressed: _runningNet ? null : _runNetworkReport,
        ),
      ),
    );
    final netReport = _netReport;
    if (netReport == null) {
      children.add(
        _hint(
          'Characterizes how this network blocks — provider '
          'reachability, DNS integrity, transports.',
        ),
      );
    } else {
      for (final c in netReport) {
        children.add(_CheckCard(check: c, onApply: _apply));
      }
    }

    // ---- Docker / LAN forwarding (Linux only — auto_redirect is Linux-only).
    if (Platform.isLinux) {
      children.add(
        _sectionHeader(
          'Docker / LAN forwarding',
          action: _actionButton(
            label: 'Check',
            icon: Icons.dns_outlined,
            running: _runningDocker,
            onPressed: _runningDocker ? null : _runDocker,
          ),
        ),
      );
      final dockerChecks = _dockerChecks;
      if (dockerChecks == null) {
        children.add(
          _hint(
            'Checks whether the host firewall drops docker / '
            'LAN builds while the VPN is up.',
          ),
        );
      } else if (dockerChecks.isEmpty) {
        children.add(_hint('Not applicable on this system.'));
      } else {
        for (final c in dockerChecks) {
          children.add(_CheckCard(check: c, onApply: _apply));
        }
      }
    }

    return Center(
      child: ConstrainedBox(
        constraints: const BoxConstraints(maxWidth: 760),
        child: ListView.separated(
          padding: const EdgeInsets.fromLTRB(24, 8, 24, 88),
          itemCount: children.length,
          separatorBuilder: (_, _) => const SizedBox(height: 10),
          itemBuilder: (context, i) => children[i],
        ),
      ),
    );
  }

  /// The node picker: "Active node" plus every dialable node of the active
  /// profile. Picking one re-runs the doctor for it.
  Widget? _nodePicker() {
    final nodes = _nodes;
    if (nodes == null) return null;
    final active = nodes.where((n) => n.active).firstOrNull;
    final known = _node == null || nodes.any((n) => n.id == _node);
    return DropdownButton<String?>(
      key: const ValueKey('doctor-node-picker'),
      value: known ? _node : null,
      isDense: true,
      underline: const SizedBox.shrink(),
      onChanged: _running ? null : _pickNode,
      items: [
        DropdownMenuItem<String?>(
          value: null,
          child: Text(
            active == null ? 'Active node' : 'Active node (${active.name})',
          ),
        ),
        for (final n in nodes)
          DropdownMenuItem<String?>(value: n.id, child: Text(n.name)),
      ],
    );
  }

  /// The node ladder card, or a note when the reply carried none (no node
  /// to diagnose, or a daemon predating the ladder).
  Widget _ladderCard() {
    final d = _diagnosis;
    if (d == null) {
      return _hint(
        _running
            ? 'Diagnosing…'
            : 'No node diagnosis in this report — no active node, or the '
                  'daemon is older than this app.',
      );
    }
    return IronCard(child: NodeLadder(diagnosis: d));
  }

  /// A section divider: the uppercase faint title with an optional trailing
  /// action (the section's run/refresh button).
  Widget _sectionHeader(String title, {Widget? action}) {
    final t = context.iron;
    return Padding(
      padding: const EdgeInsets.fromLTRB(4, 16, 4, 0),
      child: Row(
        children: [
          Text(
            title.toUpperCase(),
            style: TextStyle(
              color: t.faint,
              fontSize: 11,
              fontWeight: FontWeight.w700,
              letterSpacing: 0.8,
            ),
          ),
          const Spacer(),
          ?action,
        ],
      ),
    );
  }

  /// A section's run button: an icon (or a spinner while running) + label,
  /// styled as the accent-outline [IronButton].
  Widget _actionButton({
    required String label,
    required IconData icon,
    required bool running,
    required VoidCallback? onPressed,
  }) {
    // While a section is running we swap the leading icon for a spinner; the
    // IronButton itself carries the outline + label.
    if (!running) {
      return IronButton(
        label: label,
        icon: icon,
        accent: true,
        onPressed: onPressed,
      );
    }
    final t = context.iron;
    return Opacity(
      opacity: 0.6,
      child: Container(
        padding: const EdgeInsets.symmetric(horizontal: 13, vertical: 9),
        decoration: BoxDecoration(
          borderRadius: BorderRadius.circular(11),
          border: Border.all(color: t.accent.withValues(alpha: 0.5)),
        ),
        child: Row(
          mainAxisSize: MainAxisSize.min,
          children: [
            SizedBox(
              width: 16,
              height: 16,
              child: CircularProgressIndicator(strokeWidth: 2, color: t.accent),
            ),
            const SizedBox(width: 7),
            Text(
              label,
              style: TextStyle(
                fontSize: 13,
                fontWeight: FontWeight.w600,
                color: t.accentStrong,
              ),
            ),
          ],
        ),
      ),
    );
  }

  /// A muted one-line note shown before a section's button has been pressed.
  Widget _hint(String text) {
    final t = context.iron;
    return Padding(
      padding: const EdgeInsets.only(left: 4, top: 2, bottom: 2),
      child: Text(
        text,
        style: Theme.of(context).textTheme.bodySmall?.copyWith(color: t.dim),
      ),
    );
  }

  /// The at-a-glance verdict above the per-check cards: green when everything
  /// passed, otherwise the count of failures (which dominate) and/or warnings.
  Widget _summary(List<DoctorCheck> checks) {
    final fails = checks.where((c) => c.status == 'fail').length;
    final warns = checks.where((c) => c.status == 'warn').length;
    final app = context.appColors;
    final t = context.iron;
    final (IconData icon, Color color, String text) = fails > 0
        ? (
            Icons.error,
            t.danger,
            '$fails ${fails == 1 ? 'issue needs' : 'issues need'} attention'
                '${warns > 0 ? ' · $warns warning${warns == 1 ? '' : 's'}' : ''}',
          )
        : warns > 0
        ? (
            Icons.warning_amber_rounded,
            app.warning,
            '$warns warning${warns == 1 ? '' : 's'}',
          )
        : (Icons.check_circle, app.statusRunning, 'All checks passed');
    return IronCard(
      tinted: color,
      child: Row(
        children: [
          IronIconTile(icon, color: color),
          const SizedBox(width: 12),
          Expanded(
            child: Text(
              text,
              style: Theme.of(context).textTheme.titleMedium
                  ?.copyWith(color: color, fontWeight: FontWeight.w600),
            ),
          ),
        ],
      ),
    );
  }
}

/// One check rendered as a card: a status icon tile + title + verdict, the
/// supporting detail lines, and (for a warn/fail with a remedy) an Apply row.
class _CheckCard extends StatelessWidget {
  const _CheckCard({required this.check, required this.onApply});

  final DoctorCheck check;
  final Future<void> Function(DoctorRemedy) onApply;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final t = context.iron;
    final (icon, color, tagLabel) = _statusVisual(context, check.status);
    return IronCard(
      // Tint problem cards so they stand out; passing checks stay neutral.
      tinted: check.status == 'ok' ? null : color,
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Row(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              IronIconTile(icon, color: color),
              const SizedBox(width: 12),
              Expanded(
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Text(check.title, style: theme.textTheme.titleMedium),
                    if (check.summary.isNotEmpty)
                      Padding(
                        padding: const EdgeInsets.only(top: 2),
                        child: Text(
                          check.summary,
                          style: theme.textTheme.bodyMedium?.copyWith(
                            color: t.dim,
                          ),
                        ),
                      ),
                  ],
                ),
              ),
              const SizedBox(width: 12),
              IronTag(tagLabel, color: color, uppercase: true),
            ],
          ),
          if (check.details.isNotEmpty)
            Padding(
              padding: const EdgeInsets.only(top: 12, left: 50),
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  for (final d in check.details)
                    Padding(
                      padding: const EdgeInsets.only(bottom: 3),
                      // Detail lines read as values — monospace, dim.
                      child: Text(
                        d,
                        style: context.monoBodySmall?.copyWith(color: t.dim),
                      ),
                    ),
                ],
              ),
            ),
          if (check.remedy != null)
            Padding(
              padding: const EdgeInsets.only(top: 12, left: 50),
              child: Row(
                children: [
                  Expanded(
                    child: Text(
                      check.remedy!.summary,
                      style: theme.textTheme.bodyMedium,
                    ),
                  ),
                  const SizedBox(width: 12),
                  IronButton(
                    label: 'Apply',
                    accent: true,
                    onPressed: () => onApply(check.remedy!),
                  ),
                ],
              ),
            ),
        ],
      ),
    );
  }

  /// The status icon + colour + tag label: ok = green check / "OK",
  /// warn = amber triangle / "NOTICE", fail = error / "FAIL".
  (IconData, Color, String) _statusVisual(BuildContext context, String status) {
    final t = context.iron;
    final app = context.appColors;
    return switch (status) {
      'ok' => (Icons.check_circle, app.statusRunning, 'OK'),
      'warn' => (Icons.warning_amber_rounded, app.warning, 'NOTICE'),
      'fail' => (Icons.error, t.danger, 'FAIL'),
      _ => (Icons.help_outline, t.dim, '—'),
    };
  }
}

/// A centered icon + message for the empty / error / loading-failed states.
class _Centered extends StatelessWidget {
  const _Centered({required this.icon, required this.text, this.color});

  final IconData icon;
  final String text;
  final Color? color;

  @override
  Widget build(BuildContext context) {
    final c = color ?? context.iron.dim;
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(32),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(icon, size: 48, color: c),
            const SizedBox(height: 12),
            Text(
              text,
              textAlign: TextAlign.center,
              style: TextStyle(color: c),
            ),
          ],
        ),
      ),
    );
  }
}
