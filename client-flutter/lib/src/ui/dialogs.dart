/// Shared prompt/report dialogs — moved unchanged (bar visibility) from
/// the former Nodes / Subscriptions / Profiles pages when they merged into
/// HomePage; the profile prompt is also used by the rail's profile menu.
library;

import 'package:material_ui/material_ui.dart';

import '../app/formats.dart';
import '../ipc/client.dart';
import '../wire/wire.dart';
import 'theme/app_colors.dart';
import 'theme/app_typography.dart';

/// Prompts for one thing to add — a node share link OR a subscription URL.
/// Resolves to the trimmed string, or null on cancel. The caller routes by
/// scheme: http(s):// is fetched as a subscription, anything else is parsed
/// as a single node.
Future<String?> promptAdd(BuildContext context) {
  final controller = TextEditingController();
  return showDialog<String>(
    context: context,
    builder: (context) => AlertDialog(
      title: const Text('Add'),
      content: SizedBox(
        width: 480,
        child: TextField(
          controller: controller,
          autofocus: true,
          decoration: const InputDecoration(
            labelText: 'Share link or subscription URL',
            hintText: 'vless://…   or   https://…',
            helperText:
                'http(s):// is fetched as a subscription; '
                'anything else is parsed as a single node',
          ),
          onSubmitted: (v) => Navigator.pop(context, v.trim()),
        ),
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.pop(context),
          child: const Text('Cancel'),
        ),
        FilledButton(
          onPressed: () => Navigator.pop(context, controller.text.trim()),
          child: const Text('Add'),
        ),
      ],
    ),
  );
}

/// The per-stage `diagnose` verdict report. Opens IMMEDIATELY on a spinner and
/// swaps in the verdict (or the failure) when the probe settles — a diagnose
/// runs every stage to its own budget, so a hung/timing-out node would
/// otherwise leave the screen blank for the whole run before any window shows.
class DiagnosisDialog extends StatelessWidget {
  const DiagnosisDialog({super.key, required this.node, required this.pending});

  /// The node under probe — titles the window while it is still running.
  final String node;

  /// The in-flight `diagnose` call; the dialog is built around it.
  final Future<DiagnosisInfo> pending;

  @override
  Widget build(BuildContext context) {
    return FutureBuilder<DiagnosisInfo>(
      future: pending,
      builder: (context, snap) {
        if (snap.connectionState != ConnectionState.done) {
          return _shell(
            context,
            leading: const SizedBox(
              width: 22,
              height: 22,
              child: CircularProgressIndicator(strokeWidth: 2),
            ),
            title: 'Diagnosing $node',
            content: const Padding(
              padding: EdgeInsets.symmetric(vertical: 4),
              child: Text('Probing each stage…'),
            ),
          );
        }
        if (snap.hasError) {
          final err = snap.error;
          final msg = err is ClientException ? err.message : '$err';
          return _shell(
            context,
            leading: Icon(
              Icons.error,
              color: Theme.of(context).colorScheme.error,
            ),
            title: 'Diagnosis: $node',
            content: Text(
              msg,
              style: TextStyle(color: Theme.of(context).colorScheme.error),
            ),
          );
        }
        return _verdict(context, snap.data!);
      },
    );
  }

  /// Bare title/content/Close frame, shared by the running and error states.
  Widget _shell(
    BuildContext context, {
    required Widget leading,
    required String title,
    required Widget content,
  }) {
    return AlertDialog(
      title: Row(
        children: [
          leading,
          const SizedBox(width: 8),
          Expanded(child: Text(title)),
        ],
      ),
      content: content,
      actions: [
        FilledButton(
          onPressed: () => Navigator.pop(context),
          child: const Text('Close'),
        ),
      ],
    );
  }

  Widget _verdict(BuildContext context, DiagnosisInfo verdict) {
    return AlertDialog(
      title: Row(
        children: [
          Icon(
            verdict.ok ? Icons.check_circle : Icons.error,
            color: verdict.ok
                ? context.appColors.statusRunning
                : Theme.of(context).colorScheme.error,
          ),
          const SizedBox(width: 8),
          Expanded(child: Text('Diagnosis: ${verdict.node}')),
        ],
      ),
      content: Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          if (!verdict.ok && verdict.failedStage != null)
            Padding(
              padding: const EdgeInsets.only(bottom: 8),
              child: Text(
                'Failed at: ${verdict.failedStage}',
                style: TextStyle(color: Theme.of(context).colorScheme.error),
              ),
            ),
          for (final stage in verdict.stages)
            ListTile(
              dense: true,
              contentPadding: EdgeInsets.zero,
              leading: Icon(
                stage.ok ? Icons.check : Icons.close,
                color: stage.ok
                    ? context.appColors.statusRunning
                    : Theme.of(context).colorScheme.error,
                size: 18,
              ),
              title: Text('${stage.stage} · ${stage.durationMs} ms'),
              subtitle: stage.error == null ? null : Text(stage.error!),
            ),
        ],
      ),
      actions: [
        FilledButton(
          onPressed: () => Navigator.pop(context),
          child: const Text('Close'),
        ),
      ],
    );
  }
}

/// Read-only inspector for one node's full stored config — the `get_node`
/// reply ({name, protocol, profile:{…}}). Every configured field is shown,
/// flattened to a `dotted.path` = value row (nested security/transport params
/// included), values selectable so an address or id can be copied. Purely a
/// viewer: nothing here edits.
class NodeDetailsDialog extends StatelessWidget {
  const NodeDetailsDialog({super.key, required this.config});

  final Map<String, Object?> config;

  /// Flattens a decoded-JSON value to leaf rows, preserving field order. Nested
  /// objects join with dots (`security.reality.sni`); lists index (`alpn[0]`);
  /// an empty object/list becomes a single `{}` / `[]` leaf so the field still
  /// shows.
  static void _flatten(
    String prefix,
    Object? v,
    List<MapEntry<String, String>> out,
  ) {
    if (v is Map) {
      if (v.isEmpty) {
        out.add(MapEntry(prefix, '{}'));
        return;
      }
      v.forEach((k, val) {
        final key = prefix.isEmpty ? '$k' : '$prefix.$k';
        _flatten(key, val, out);
      });
    } else if (v is List) {
      if (v.isEmpty) {
        out.add(MapEntry(prefix, '[]'));
        return;
      }
      for (var i = 0; i < v.length; i++) {
        _flatten('$prefix[$i]', v[i], out);
      }
    } else {
      out.add(MapEntry(prefix, v == null ? '—' : '$v'));
    }
  }

  @override
  Widget build(BuildContext context) {
    final t = context.iron;
    final name = config['name'] is String ? config['name'] as String : '';
    final protocol = config['protocol'] is String
        ? config['protocol'] as String
        : '';
    final profile = config['profile'];

    final rows = <MapEntry<String, String>>[];
    if (protocol.isNotEmpty) rows.add(MapEntry('protocol', protocol));
    if (profile is Map<String, Object?>) _flatten('', profile, rows);

    return AlertDialog(
      title: Row(
        children: [
          const Icon(Icons.info_outline),
          const SizedBox(width: 8),
          Expanded(child: Text(name.isEmpty ? 'Node details' : name)),
        ],
      ),
      content: SizedBox(
        width: 480,
        child: rows.isEmpty
            ? const Text('No fields to show.')
            : SingleChildScrollView(
                child: Column(
                  mainAxisSize: MainAxisSize.min,
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    for (final row in rows)
                      Padding(
                        padding: const EdgeInsets.symmetric(vertical: 3),
                        child: Row(
                          crossAxisAlignment: CrossAxisAlignment.start,
                          children: [
                            SizedBox(
                              width: 150,
                              child: Text(
                                row.key,
                                style: TextStyle(
                                  color: t.faint,
                                  fontFamily: kMonoFamily,
                                  fontSize: 12,
                                ),
                              ),
                            ),
                            const SizedBox(width: 12),
                            Expanded(
                              child: SelectableText(
                                row.value,
                                style: TextStyle(
                                  color: t.text,
                                  fontFamily: kMonoFamily,
                                  fontSize: 12,
                                ),
                              ),
                            ),
                          ],
                        ),
                      ),
                  ],
                ),
              ),
      ),
      actions: [
        FilledButton(
          onPressed: () => Navigator.pop(context),
          child: const Text('Close'),
        ),
      ],
    );
  }
}

/// Read-only view of a group ("Auto" node): its membership and probe tuning,
/// the same facts the group editor shows but non-editable. A provider group
/// (materialized from a subscription) has no editor, so this is the only way
/// to inspect it; a user group shows the same facts without opening the editor.
class GroupDetailsDialog extends StatelessWidget {
  const GroupDetailsDialog({
    super.key,
    required this.name,
    required this.subscriptionName,
    required this.memberNames,
    required this.intervalSec,
    required this.probeUrl,
  });

  /// The group's display name.
  final String name;

  /// The tracked subscription's name when the group follows a whole
  /// subscription; null for a hand-picked-nodes group.
  final String? subscriptionName;

  /// The resolved member node names, in list order.
  final List<String> memberNames;

  /// The re-rank interval in seconds; null = the sing-box default (180 s).
  final int? intervalSec;

  /// The probe URL; null/empty = the built-in 204 check.
  final String? probeUrl;

  @override
  Widget build(BuildContext context) {
    final t = context.iron;
    final membership = subscriptionName != null
        ? 'Whole subscription — ${subscriptionName!}'
        : 'Hand-picked nodes';
    final interval = intervalSec != null ? '${intervalSec}s' : 'default (180s)';
    final url = (probeUrl != null && probeUrl!.isNotEmpty)
        ? probeUrl!
        : 'default (built-in 204 check)';

    Widget row(String label, Widget value) => Padding(
      padding: const EdgeInsets.symmetric(vertical: 4),
      child: Row(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          SizedBox(
            width: 130,
            child: Text(
              label,
              style: TextStyle(
                color: t.faint,
                fontFamily: kMonoFamily,
                fontSize: 12,
              ),
            ),
          ),
          const SizedBox(width: 12),
          Expanded(child: value),
        ],
      ),
    );

    Widget mono(String s) => SelectableText(
      s,
      style: TextStyle(color: t.text, fontFamily: kMonoFamily, fontSize: 12),
    );

    return AlertDialog(
      title: Row(
        children: [
          const Icon(Icons.bolt_outlined),
          const SizedBox(width: 8),
          Expanded(child: Text(name.isEmpty ? 'Group details' : name)),
        ],
      ),
      content: SizedBox(
        width: 480,
        child: SingleChildScrollView(
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              row('membership', mono(membership)),
              row(
                'members (${memberNames.length})',
                memberNames.isEmpty
                    ? mono('none')
                    : Column(
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [for (final n in memberNames) mono(n)],
                      ),
              ),
              row('re-rank every', mono(interval)),
              row('probe url', mono(url)),
            ],
          ),
        ),
      ),
      actions: [
        FilledButton(
          onPressed: () => Navigator.pop(context),
          child: const Text('Close'),
        ),
      ],
    );
  }
}

/// The one-click update consent (Windows): what the installer run costs the
/// user — the client is killed and relaunched, the tunnel drops meanwhile,
/// and UAC asks once. Resolves true on Install.
Future<bool> confirmInstallUpdate(BuildContext context, String version) async {
  final answer = await showDialog<bool>(
    context: context,
    builder: (context) => AlertDialog(
      title: Text('Install $version'),
      content: const Text(
        'iron-link will close, the connection drops for ~30 s while the '
        'installer runs, then the app restarts. Windows will ask for '
        'administrator permission once.',
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.pop(context, false),
          child: const Text('Cancel'),
        ),
        FilledButton(
          onPressed: () => Navigator.pop(context, true),
          child: const Text('Install'),
        ),
      ],
    ),
  );
  return answer ?? false;
}

/// Prompts for a new profile name; resolves to the trimmed name or null.
Future<String?> promptProfileName(BuildContext context) {
  final controller = TextEditingController();
  return showDialog<String>(
    context: context,
    builder: (context) => AlertDialog(
      title: const Text('New profile'),
      content: SizedBox(
        width: 360,
        child: TextField(
          controller: controller,
          autofocus: true,
          decoration: const InputDecoration(
            labelText: 'Name',
            helperText: 'Letters, digits, dot, dash, underscore (max 64)',
          ),
          onSubmitted: (v) => Navigator.pop(context, v.trim()),
        ),
      ),
      actions: [
        TextButton(
          onPressed: () => Navigator.pop(context),
          child: const Text('Cancel'),
        ),
        FilledButton(
          onPressed: () => Navigator.pop(context, controller.text.trim()),
          child: const Text('Create'),
        ),
      ],
    ),
  );
}

/// The membership mode of a user group: an explicit hand-picked set of
/// dialable nodes, or every dialable node of one subscription (all_of_sub).
enum GroupMode { nodes, subscription }

/// A group's current spec, for pre-filling [promptGroupEditor] on edit. Built
/// from the `get_group` reply (which carries the true membership mode and probe
/// — the resolved `list_nodes` row does not).
class GroupInitial {
  const GroupInitial({
    required this.name,
    required this.mode,
    this.members = const {},
    this.subId,
    this.intervalSec,
    this.probeUrl,
  });

  /// Decodes a `get_group` spec map into the editor's initial state. An
  /// `all_of_sub` present ⇒ subscription mode; otherwise the explicit-members
  /// mode. Probe fields are optional.
  factory GroupInitial.fromSpec(Map<String, Object?> spec) {
    final probe = spec['probe'];
    int? interval;
    String? url;
    if (probe is Map) {
      final iv = probe['interval_sec'];
      if (iv is num) interval = iv.toInt();
      final u = probe['url'];
      if (u is String && u.isNotEmpty) url = u;
    }
    final name = spec['name'] is String ? spec['name'] as String : '';
    final allOfSub = spec['all_of_sub'];
    if (allOfSub is String && allOfSub.isNotEmpty) {
      return GroupInitial(
        name: name,
        mode: GroupMode.subscription,
        subId: allOfSub,
        intervalSec: interval,
        probeUrl: url,
      );
    }
    final members = <String>{
      if (spec['members'] is List)
        for (final m in spec['members'] as List)
          if (m is String) m,
    };
    return GroupInitial(
      name: name,
      mode: GroupMode.nodes,
      members: members,
      intervalSec: interval,
      probeUrl: url,
    );
  }

  final String name;
  final GroupMode mode;
  final Set<String> members;
  final String? subId;
  final int? intervalSec;
  final String? probeUrl;
}

/// Prompts to build or edit a user group (an "Auto" node): a name, a membership
/// mode (a hand-picked set of nodes OR every node of one subscription), and
/// optional probe
/// tuning (re-rank interval / probe URL). Resolves to the `upsert_group` spec map
/// ({name, members|all_of_sub, probe?}) — the caller injects the id on edit — or
/// null on cancel.
///
/// [dialable] are the profile's dialable nodes (groups already excluded) and
/// [subs] its subscriptions; the caller guarantees at least one is non-empty
/// (and, on edit, that [initial]'s subscription is present in [subs]). A mode
/// whose source is empty is hidden, and Save stays disabled until the name is
/// set and the active mode has a valid selection. [initial] pre-fills the form
/// for an edit; null is a fresh create.
Future<Map<String, Object?>?> promptGroupEditor(
  BuildContext context, {
  required List<NodeInfo> dialable,
  required List<SubscriptionInfo> subs,
  GroupInitial? initial,
}) {
  final editing = initial != null;
  final nameController = TextEditingController(text: initial?.name ?? '');
  final intervalController = TextEditingController(
    text: initial?.intervalSec != null ? '${initial!.intervalSec}' : '',
  );
  final urlController = TextEditingController(text: initial?.probeUrl ?? '');
  final dialableIds = {for (final n in dialable) n.id};
  // Stale stored members (a churned node) have no checkbox — drop them so an
  // edit never re-submits a member id the daemon would reject.
  final selected = <String>{
    if (initial != null) ...initial.members.where(dialableIds.contains),
  };
  final canNodes = dialable.isNotEmpty;
  final canSub = subs.isNotEmpty;
  var mode =
      initial?.mode ?? (canNodes ? GroupMode.nodes : GroupMode.subscription);
  // A mode with no source (e.g. an all_of_sub edit whose sub is gone) falls back
  // to the one that has content.
  if (mode == GroupMode.nodes && !canNodes) mode = GroupMode.subscription;
  if (mode == GroupMode.subscription && !canSub) mode = GroupMode.nodes;
  var subId = initial?.subId ?? (subs.isNotEmpty ? subs.first.id : null);
  if (subId != null && !subs.any((s) => s.id == subId)) {
    subId = subs.isNotEmpty ? subs.first.id : null;
  }
  final subName = {for (final s in subs) s.id: s.name};

  return showDialog<Map<String, Object?>>(
    context: context,
    builder: (context) => StatefulBuilder(
      builder: (context, setState) {
        final name = nameController.text.trim();
        // The daemon stores interval_sec as a uint32; an empty field means
        // "use the sing-box default", anything else must be a positive uint32
        // — validate it client-side so an out-of-range value disables Create
        // rather than sailing past to an opaque daemon unmarshal error.
        final intervalText = intervalController.text.trim();
        final intervalNum = int.tryParse(intervalText);
        final intervalOk =
            intervalText.isEmpty ||
            (intervalNum != null &&
                intervalNum > 0 &&
                intervalNum <= 0xFFFFFFFF);
        final membershipOk = mode == GroupMode.nodes
            ? selected.isNotEmpty
            : subId != null;
        final valid = name.isNotEmpty && membershipOk && intervalOk;

        Map<String, Object?> spec() {
          final group = <String, Object?>{'name': name};
          if (mode == GroupMode.nodes) {
            group['members'] = selected.toList();
          } else {
            group['all_of_sub'] = subId;
          }
          final probe = <String, Object?>{};
          if (intervalNum != null) probe['interval_sec'] = intervalNum;
          final url = urlController.text.trim();
          if (url.isNotEmpty) probe['url'] = url;
          if (probe.isNotEmpty) group['probe'] = probe;
          return group;
        }

        return AlertDialog(
          title: Text(editing ? 'Edit auto group' : 'New auto group'),
          content: SizedBox(
            width: 520,
            child: SingleChildScrollView(
              child: Column(
                mainAxisSize: MainAxisSize.min,
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  TextField(
                    controller: nameController,
                    autofocus: true,
                    decoration: const InputDecoration(
                      labelText: 'Name',
                      hintText: '⚡ Auto',
                      helperText:
                          'The group auto-picks the fastest member '
                          'by latency',
                    ),
                    onChanged: (_) => setState(() {}),
                  ),
                  const SizedBox(height: 16),
                  if (canNodes && canSub) ...[
                    SegmentedButton<GroupMode>(
                      segments: const [
                        ButtonSegment(
                          value: GroupMode.nodes,
                          label: Text('Pick nodes'),
                        ),
                        ButtonSegment(
                          value: GroupMode.subscription,
                          label: Text('From a subscription'),
                        ),
                      ],
                      selected: {mode},
                      onSelectionChanged: (s) => setState(() => mode = s.first),
                    ),
                    const SizedBox(height: 12),
                  ],
                  if (mode == GroupMode.nodes)
                    _NodePicker(
                      dialable: dialable,
                      selected: selected,
                      subName: subName,
                      onChanged: () => setState(() {}),
                    )
                  else
                    DropdownButtonFormField<String>(
                      initialValue: subId,
                      decoration: const InputDecoration(
                        labelText: 'Subscription',
                        helperText:
                            'the group follows every node of the '
                            'subscription you pick',
                      ),
                      items: [
                        for (final s in subs)
                          DropdownMenuItem(
                            value: s.id,
                            child: Text(s.name.isNotEmpty ? s.name : s.url),
                          ),
                      ],
                      onChanged: (v) => setState(() => subId = v),
                    ),
                  const SizedBox(height: 16),
                  TextField(
                    controller: intervalController,
                    keyboardType: TextInputType.number,
                    decoration: InputDecoration(
                      labelText: 'Re-rank interval (seconds)',
                      helperText: 'optional — default 180',
                      errorText: intervalOk ? null : 'must be 1…4294967295',
                    ),
                    onChanged: (_) => setState(() {}),
                  ),
                  const SizedBox(height: 12),
                  TextField(
                    controller: urlController,
                    decoration: const InputDecoration(
                      labelText: 'Probe URL',
                      helperText: 'optional — default: the built-in 204 check',
                    ),
                  ),
                ],
              ),
            ),
          ),
          actions: [
            TextButton(
              onPressed: () => Navigator.pop(context),
              child: const Text('Cancel'),
            ),
            FilledButton(
              onPressed: valid ? () => Navigator.pop(context, spec()) : null,
              child: Text(editing ? 'Save' : 'Create'),
            ),
          ],
        );
      },
    ),
  );
}

/// The bounded, scrollable multi-select of dialable nodes inside
/// [promptNewGroup] — each row a checkbox with the node name and, when the
/// node belongs to a subscription, that subscription's name as a subtitle.
class _NodePicker extends StatelessWidget {
  const _NodePicker({
    required this.dialable,
    required this.selected,
    required this.subName,
    required this.onChanged,
  });

  final List<NodeInfo> dialable;
  final Set<String> selected;
  final Map<String, String> subName;
  final VoidCallback onChanged;

  @override
  Widget build(BuildContext context) {
    final t = Theme.of(context);
    return Column(
      crossAxisAlignment: CrossAxisAlignment.start,
      children: [
        Padding(
          padding: const EdgeInsets.only(left: 4, bottom: 4),
          child: Text(
            '${selected.length} of ${dialable.length} selected',
            style: t.textTheme.bodySmall,
          ),
        ),
        DecoratedBox(
          decoration: BoxDecoration(
            border: Border.all(color: t.dividerColor),
            borderRadius: BorderRadius.circular(8),
          ),
          child: SizedBox(
            height: 220,
            // No explicit Scrollbar: the desktop MaterialScrollBehavior already
            // wraps the ListView in a controller-backed one — adding a second,
            // controllerless Scrollbar stacks a non-interactive thumb over it.
            child: ListView(
              shrinkWrap: true,
              children: [
                for (final n in dialable)
                  CheckboxListTile(
                    dense: true,
                    controlAffinity: ListTileControlAffinity.leading,
                    value: selected.contains(n.id),
                    title: Text(n.name, overflow: TextOverflow.ellipsis),
                    subtitle: n.subId != null && subName[n.subId] != null
                        ? Text(
                            subName[n.subId]!,
                            overflow: TextOverflow.ellipsis,
                          )
                        : null,
                    onChanged: (v) {
                      v == true ? selected.add(n.id) : selected.remove(n.id);
                      onChanged();
                    },
                  ),
              ],
            ),
          ),
        ),
      ],
    );
  }
}

/// The subscription parse formats the daemon accepts, in dropdown order.
const _subscriptionFormats = [
  'auto',
  'links',
  'xray',
  'sing-box',
  'clash',
  'sip008',
];

/// The background-refresh intervals offered by the editor, in seconds and in
/// dropdown order (1 h … 7 d).
const _refreshIntervals = [3600, 14400, 28800, 43200, 86400, 604800];

/// The editable fields [promptEditSubscription] returns.
class SubscriptionEdit {
  SubscriptionEdit({
    required this.name,
    required this.url,
    required this.enabled,
    required this.allowInvalidCerts,
    required this.updateIntervalSec,
    this.format,
  });

  final String name;
  final String url;

  /// The auto-update toggle. A disabled subscription keeps its nodes; only
  /// the daemon's background refresh skips it.
  final bool enabled;
  final bool allowInvalidCerts;

  /// The newly chosen refresh interval, or null when unchanged (the
  /// `update_subscription` verb leaves an absent field alone; a stored value
  /// below the daemon's floor is never echoed back).
  final int? updateIntervalSec;

  /// The newly chosen parse format, or null when unchanged (the
  /// `update_subscription` verb leaves an absent field alone).
  final String? format;
}

/// Prompts to edit a subscription's metadata, pre-filled from [sub]; resolves
/// to null on cancel. [now] anchors the "Last updated" age (tests pin it).
Future<SubscriptionEdit?> promptEditSubscription(
  BuildContext context,
  SubscriptionInfo sub, {
  DateTime? now,
}) {
  final nameController = TextEditingController(text: sub.name);
  final urlController = TextEditingController(text: sub.url);
  var enabled = sub.enabled;
  var allowInvalidCerts = sub.allowInvalidCerts;
  var format = sub.format;
  var interval = sub.updateIntervalSec;
  // A format this client does not know (a newer daemon) still preselects —
  // it joins the list rather than tripping the dropdown's value assert.
  final formats = _subscriptionFormats.contains(sub.format)
      ? _subscriptionFormats
      : [sub.format, ..._subscriptionFormats];
  // Same for a stored interval outside the presets (set by another client or
  // an older default): it is offered as an extra item, in sorted position.
  final intervals = _refreshIntervals.contains(interval)
      ? _refreshIntervals
      : ([..._refreshIntervals, interval]..sort());
  final lastUpdated = formatRelativeTime(sub.lastUpdated, now: now);
  final lastError = sub.lastError;
  return showDialog<SubscriptionEdit>(
    context: context,
    builder: (context) => StatefulBuilder(
      builder: (context, setState) => AlertDialog(
        title: const Text('Edit subscription'),
        content: SizedBox(
          width: 480,
          child: SingleChildScrollView(
            child: Column(
              mainAxisSize: MainAxisSize.min,
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                TextField(
                  controller: nameController,
                  autofocus: true,
                  decoration: const InputDecoration(labelText: 'Name'),
                ),
                const SizedBox(height: 12),
                TextField(
                  controller: urlController,
                  decoration: const InputDecoration(labelText: 'URL'),
                ),
                const SizedBox(height: 8),
                Text(
                  'Last updated: $lastUpdated',
                  style: Theme.of(context).textTheme.bodySmall
                      ?.copyWith(color: context.iron.dim),
                ),
                if (lastError != null && lastError.isNotEmpty) ...[
                  const SizedBox(height: 4),
                  Text(
                    'Last attempt failed: $lastError',
                    style: Theme.of(context).textTheme.bodySmall
                        ?.copyWith(color: context.iron.danger),
                  ),
                ],
                const SizedBox(height: 12),
                DropdownButtonFormField<String>(
                  initialValue: format,
                  decoration: const InputDecoration(labelText: 'Format'),
                  items: [
                    for (final f in formats)
                      DropdownMenuItem(
                        value: f,
                        child: Text(f == 'auto' ? 'auto (detect)' : f),
                      ),
                  ],
                  onChanged: (v) => setState(() => format = v ?? format),
                ),
                const SizedBox(height: 8),
                SwitchListTile(
                  contentPadding: EdgeInsets.zero,
                  title: const Text('Auto-update'),
                  subtitle: const Text(
                    'Nodes stay; only the background refresh stops',
                  ),
                  value: enabled,
                  onChanged: (v) => setState(() => enabled = v),
                ),
                const SizedBox(height: 4),
                // Greyed out (not hidden) while auto-update is off, so the
                // stored interval stays visible and comes back untouched.
                DropdownButtonFormField<int>(
                  initialValue: interval,
                  decoration: const InputDecoration(labelText: 'Refresh every'),
                  items: [
                    for (final secs in intervals)
                      DropdownMenuItem(
                        value: secs,
                        child: Text(formatInterval(secs)),
                      ),
                  ],
                  onChanged: enabled
                      ? (v) => setState(() => interval = v ?? interval)
                      : null,
                ),
                const SizedBox(height: 8),
                CheckboxListTile(
                  contentPadding: EdgeInsets.zero,
                  title: const Text('Allow invalid TLS certificates'),
                  value: allowInvalidCerts,
                  onChanged: (v) =>
                      setState(() => allowInvalidCerts = v ?? false),
                ),
              ],
            ),
          ),
        ),
        actions: [
          TextButton(
            onPressed: () => Navigator.pop(context),
            child: const Text('Cancel'),
          ),
          FilledButton(
            onPressed: () {
              final name = nameController.text.trim();
              final url = urlController.text.trim();
              if (name.isEmpty || url.isEmpty) return;
              Navigator.pop(
                context,
                SubscriptionEdit(
                  name: name,
                  url: url,
                  enabled: enabled,
                  allowInvalidCerts: allowInvalidCerts,
                  // Only a CHANGED interval goes on the wire, like the
                  // format: echoing a stored value below the daemon's
                  // floor would block every other edit.
                  updateIntervalSec: interval == sub.updateIntervalSec
                      ? null
                      : interval,
                  // Only a CHANGED format goes on the wire; null keeps
                  // the daemon's stored pin untouched.
                  format: format == sub.format ? null : format,
                ),
              );
            },
            child: const Text('Save'),
          ),
        ],
      ),
    ),
  );
}
