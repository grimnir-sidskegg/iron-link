/// "Add routing rule" from the Traffic screen: pick what to match (the app,
/// or one of its destinations) and where it goes, see exactly where the rule
/// lands, apply. The placement logic is [planQuickRule] (model/quick_rule.dart);
/// this file is the dialog and the apply flow, which reuses the Routing page's
/// confirm-then-restart behaviour.
library;

import 'package:material_ui/material_ui.dart';

import '../app/session.dart';
import '../ipc/client.dart';
import '../model/quick_rule.dart';
import '../model/routing_draft.dart' show NodeRef, nodeToken;
import '../wire/wire.dart';
import 'app.dart' show confirm, guard, guardOk, showSnack;
import 'routing_widgets.dart' show routeTargetColor;
import 'theme/app_colors.dart';
import 'theme/app_typography.dart';
import 'widgets/iron_widgets.dart';

/// What a quick rule is offered for.
sealed class QuickSubject {
  const QuickSubject(this.app, {this.route = ''});

  /// The full path of the app (as `traffic_apps` reports it).
  final String app;

  /// Where this traffic goes now (a `by_route` outcome: proxy / direct /
  /// blocked / dpi; '' = unknown) — the dialog preselects the opposite.
  final String route;
}

/// The app itself — a `process_name` (default) or `process_path` rule.
final class QuickAppSubject extends QuickSubject {
  const QuickAppSubject(super.app, {super.route});
}

/// One destination of [app] — a domain (`domain_suffix` at a chosen level,
/// or the exact `domain`) or an IP (`ip_cidr`).
final class QuickDestSubject extends QuickSubject {
  const QuickDestSubject(
    super.app, {
    required this.host,
    required this.isDomain,
    super.route,
  });

  final String host;
  final bool isDomain;
}

/// The target preselected for traffic now going to [route]: the opposite
/// one — proxied traffic → Direct, direct or blocked → Proxy — when the
/// schema offers it; otherwise Proxy, else the first target.
String suggestedTarget(String route, List<String> targets) {
  final opposite = switch (route) {
    'proxy' => 'Direct',
    'direct' || 'blocked' => 'DefaultProxy',
    _ => null,
  };
  if (opposite != null && targets.contains(opposite)) return opposite;
  return targets.contains('DefaultProxy') ? 'DefaultProxy' : targets.first;
}

/// Opens the dialog for [subject] and, on Apply, writes the rule and offers
/// to restart a running session onto it.
Future<void> addQuickRule(
  BuildContext context, {
  required DaemonClient client,
  required DaemonSession session,
  required QuickSubject subject,
}) async {
  final ctx = await guard(context, () => _QuickContext.load(client));
  if (ctx == null || !context.mounted) return;
  final result = await showDialog<_QuickResult>(
    context: context,
    builder: (_) => _QuickRuleDialog(ctx: ctx, subject: subject),
  );
  if (result == null || !context.mounted) return;
  await _apply(context, client, session, ctx, result);
}

/// Everything the dialog needs, loaded once: the routing list (which config
/// is active), the active config's document (null when it is the stock one),
/// the schema's targets and the node list.
final class _QuickContext {
  _QuickContext(this.routing, this.active, this.doc, this.targets, this.nodes);

  static Future<_QuickContext> load(DaemonClient client) async {
    final routing = await client.listRouting();
    final active = routing.where((r) => r.active).firstOrNull;
    final schema = await client.routingSchema();
    final nodes = await client.listNodes();
    final doc = active == null ? null : await client.getRouting(active.id);
    return _QuickContext(routing, active, doc, schema.targets, [
      for (final n in nodes) (id: n.id, name: n.name, isGroup: n.isGroup),
    ]);
  }

  final List<RoutingInfo> routing;
  final RoutingInfo? active;
  final Map<String, Object?>? doc;
  final List<String> targets;
  final List<NodeRef> nodes;

  /// True = the rule goes into a NEW config (the active one is stock).
  bool get createsConfig =>
      isStockRouting(name: active?.name, rules: active?.rules ?? 0);

  late final String newName = freshRoutingName(routing.map((r) => r.name));
}

final class _QuickResult {
  const _QuickResult(this.doc, {required this.created, required this.summary});

  /// The document to upsert.
  final Map<String, Object?> doc;

  /// True = a new config, to be selected after the upsert.
  final bool created;
  final String summary;
}

Future<void> _apply(
  BuildContext context,
  DaemonClient client,
  DaemonSession session,
  _QuickContext ctx,
  _QuickResult r,
) async {
  final name = r.doc['name'] as String;
  if (!await guardOk(context, () => client.upsertRouting(r.doc))) return;
  if (r.created &&
      (!context.mounted ||
          !await guardOk(context, () => client.selectRouting(name)))) {
    return;
  }
  if (!context.mounted) return;
  if (!session.isRunning) {
    showSnack(context, '${r.summary}. It applies on the next connect');
    return;
  }
  final ok = r.created
      ? await confirm(
          context,
          'Switch routing',
          'Switching to "$name" will restart the connection onto the new '
              'routing. Continue?',
        )
      : await confirm(
          context,
          'Apply routing',
          'The connection still uses the previous version of this routing. '
              'Restart it now to apply the change?',
        );
  if (!context.mounted) return;
  if (!ok) {
    showSnack(context, '${r.summary}. It applies on the next connect');
    return;
  }
  final tun = session.active?.tun ?? true;
  if (await guardOk(context, () => client.activate(tun: tun))) {
    await session.refreshStatus();
    if (context.mounted) showSnack(context, '${r.summary} and applied');
  }
}

/// A match option the dialog offers: the condition plus its label.
typedef _Option = ({QuickMatch match, String label});

class _QuickRuleDialog extends StatefulWidget {
  const _QuickRuleDialog({required this.ctx, required this.subject});

  final _QuickContext ctx;
  final QuickSubject subject;

  @override
  State<_QuickRuleDialog> createState() => _QuickRuleDialogState();
}

class _QuickRuleDialogState extends State<_QuickRuleDialog> {
  late final List<_Option> _options = _optionsFor(widget.subject);
  late _Option _option = _options[_defaultOption()];

  /// The target token (a schema target) and, for Node, the node id.
  late String _kind = suggestedTarget(widget.subject.route, widget.ctx.targets);
  String? _node;

  /// The user chose to put a shadowed rule above the shadowing one.
  bool _placeAbove = false;

  /// Destination rules only: limit the rule to the row's app.
  bool _onlyThisApp = false;

  /// The match Apply writes: the chosen option, scoped to the app when
  /// [_onlyThisApp] is set.
  QuickMatch get _match {
    final m = _option.match;
    if (!_onlyThisApp || m.isApp) return m;
    return QuickMatch(
      m.key,
      m.value,
      process: processBaseName(widget.subject.app),
    );
  }

  static List<_Option> _optionsFor(QuickSubject s) {
    switch (s) {
      case QuickAppSubject(:final app):
        final name = processBaseName(app);
        return [
          (
            match: QuickMatch(QuickKey.processName, name),
            label: 'Process name  $name',
          ),
          (
            match: QuickMatch(QuickKey.processPath, app),
            label: 'Full path  $app',
          ),
        ];
      case QuickDestSubject(:final host, isDomain: true):
        return [
          for (final level in domainLevels(host))
            (
              match: QuickMatch(QuickKey.domainSuffix, level),
              label: '$level  and subdomains',
            ),
          (
            match: QuickMatch(QuickKey.domain, host.toLowerCase()),
            label: '$host  only',
          ),
        ];
      case QuickDestSubject(:final host):
        final cidr = hostCidr(host) ?? host;
        return [(match: QuickMatch(QuickKey.ipCidr, cidr), label: 'IP  $cidr')];
    }
  }

  int _defaultOption() {
    final s = widget.subject;
    if (s is QuickDestSubject && s.isDomain) {
      final level = defaultDomainLevel(s.host);
      final i = _options.indexWhere((o) => o.match.value == level);
      return i < 0 ? 0 : i;
    }
    return 0;
  }

  Object? get _target => _kind == nodeToken
      ? (_node == null ? null : <String, Object?>{nodeToken: _node})
      : _kind;

  String _targetLabel(Object? t) {
    if (t is Map && t[nodeToken] is String) {
      final id = t[nodeToken] as String;
      return widget.ctx.nodes.where((n) => n.id == id).firstOrNull?.name ?? id;
    }
    if (t == 'DefaultProxy') return 'Proxy';
    return '$t';
  }

  String _ruleLabel(int i) => 'rule #${i + 1}';

  /// The outcome for the current choices: the plan (null for a new config)
  /// and the document that Apply would write.
  ({QuickPlan? plan, Map<String, Object?>? doc}) _outcome() {
    final target = _target;
    if (target == null) return (plan: null, doc: null);
    final app = widget.subject is QuickDestSubject ? widget.subject.app : null;
    final ctx = widget.ctx;
    if (ctx.createsConfig) {
      return (
        plan: null,
        doc: newQuickRouting(ctx.newName, _match, target, base: ctx.doc),
      );
    }
    final doc = ctx.doc!;
    var plan = planQuickRule(doc, _match, target, app: app);
    if (plan is QuickShadowed && _placeAbove) {
      plan = placeAbove(doc, plan, _match, target, app: app);
    }
    final changes =
        plan is QuickMerge || plan is QuickAppend || plan is QuickPlaceAbove;
    return (
      plan: plan,
      doc: changes ? applyQuickRule(doc, plan, _match, target) : null,
    );
  }

  @override
  Widget build(BuildContext context) {
    final t = context.iron;
    final ctx = widget.ctx;
    final outcome = _outcome();
    final summary = _summary(outcome.plan);
    return AlertDialog(
      title: const Text('Add routing rule'),
      content: SizedBox(
        width: 460,
        child: SingleChildScrollView(
          child: Column(
            crossAxisAlignment: CrossAxisAlignment.start,
            mainAxisSize: MainAxisSize.min,
            children: [
              _sectionLabel('Match'),
              RadioGroup<int>(
                groupValue: _options.indexOf(_option),
                onChanged: (i) => setState(() {
                  if (i != null) _option = _options[i];
                  _placeAbove = false;
                }),
                child: Column(
                  children: [
                    for (final (i, o) in _options.indexed)
                      RadioListTile<int>(
                        key: ValueKey('quick-option-$i'),
                        value: i,
                        dense: true,
                        contentPadding: EdgeInsets.zero,
                        title: Text(
                          o.label,
                          maxLines: 1,
                          overflow: TextOverflow.ellipsis,
                          style: context.mono(13, color: t.text),
                        ),
                      ),
                  ],
                ),
              ),
              if (widget.subject is QuickDestSubject) ...[
                const SizedBox(height: 8),
                _sectionLabel('For'),
                SegmentedButton<bool>(
                  key: const ValueKey('quick-scope'),
                  showSelectedIcon: false,
                  segments: [
                    const ButtonSegment(value: false, label: Text('All apps')),
                    ButtonSegment(
                      value: true,
                      label: Text(
                        'Only ${processBaseName(widget.subject.app)}',
                        overflow: TextOverflow.ellipsis,
                      ),
                    ),
                  ],
                  selected: {_onlyThisApp},
                  onSelectionChanged: (v) => setState(() {
                    _onlyThisApp = v.first;
                    _placeAbove = false;
                  }),
                ),
              ],
              const SizedBox(height: 12),
              _sectionLabel('Send to'),
              Wrap(
                spacing: 8,
                runSpacing: 8,
                children: [
                  for (final k in ctx.targets)
                    if (k != nodeToken || ctx.nodes.isNotEmpty)
                      ChoiceChip(
                        key: ValueKey('quick-target-$k'),
                        label: Text(
                          k == 'DefaultProxy'
                              ? 'Proxy'
                              : k == nodeToken
                              ? 'Node'
                              : k,
                        ),
                        selected: _kind == k,
                        selectedColor: routeTargetColor(
                          context,
                          k,
                        ).withValues(alpha: 0.25),
                        onSelected: (_) => setState(() {
                          _kind = k;
                          if (k == nodeToken) _node ??= ctx.nodes.first.id;
                          _placeAbove = false;
                        }),
                      ),
                ],
              ),
              if (_kind == nodeToken) ...[
                const SizedBox(height: 8),
                DropdownButton<String>(
                  isExpanded: true,
                  value: _node,
                  items: [
                    for (final n in ctx.nodes)
                      DropdownMenuItem(
                        value: n.id,
                        child: Text(n.name, overflow: TextOverflow.ellipsis),
                      ),
                  ],
                  onChanged: (v) => setState(() {
                    _node = v;
                    _placeAbove = false;
                  }),
                ),
              ],
              const SizedBox(height: 16),
              IronCard(
                padding: const EdgeInsets.all(12),
                child: Material(
                  type: MaterialType.transparency,
                  child: Column(
                    crossAxisAlignment: CrossAxisAlignment.start,
                    children: [
                      Text(
                        summary.text,
                        key: const ValueKey('quick-summary'),
                        style: Theme.of(context).textTheme.bodyMedium
                            ?.copyWith(color: summary.warn ? t.danger : t.text),
                      ),
                      if (outcome.plan case QuickShadowed(:final rule)) ...[
                        const SizedBox(height: 8),
                        CheckboxListTile(
                          key: const ValueKey('quick-place-above'),
                          value: _placeAbove,
                          dense: true,
                          contentPadding: EdgeInsets.zero,
                          controlAffinity: ListTileControlAffinity.leading,
                          title: Text(
                            'Place it directly above ${_ruleLabel(rule)} '
                            'so it takes priority',
                          ),
                          onChanged: (v) =>
                              setState(() => _placeAbove = v ?? false),
                        ),
                      ],
                      for (final note in _notes(outcome.plan)) ...[
                        const SizedBox(height: 6),
                        Text(
                          note,
                          style: Theme.of(context).textTheme.bodySmall
                              ?.copyWith(color: t.dim),
                        ),
                      ],
                    ],
                  ),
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
          key: const ValueKey('quick-apply'),
          onPressed: outcome.doc == null
              ? null
              : () => Navigator.pop(
                  context,
                  _QuickResult(
                    outcome.doc!,
                    created: ctx.createsConfig,
                    summary: _done(),
                  ),
                ),
          child: const Text('Apply'),
        ),
      ],
    );
  }

  Widget _sectionLabel(String text) => Padding(
    padding: const EdgeInsets.only(bottom: 4),
    child: Text(
      text.toUpperCase(),
      style: context.mono(11, weight: FontWeight.w600, color: context.iron.dim),
    ),
  );

  /// The one-line "where it lands" text; [warn] = Apply does nothing useful.
  ({String text, bool warn}) _summary(QuickPlan? plan) {
    final ctx = widget.ctx;
    final target = _target;
    if (target == null) return (text: 'Pick a node.', warn: true);
    final to = _targetLabel(target);
    final config = ctx.active?.name ?? '';
    if (ctx.createsConfig) {
      return (
        text:
            'A new routing "${ctx.newName}" is created with this rule '
            '(everything else keeps going where "${config.isEmpty ? 'default' : config}" sends it) '
            'and becomes the active routing.',
        warn: false,
      );
    }
    return switch (plan!) {
      QuickMerge(:final rule) => (
        text:
            'Added to ${_ruleLabel(rule)} of "$config", which already '
            'sends similar traffic to $to.',
        warn: false,
      ),
      QuickAppend(:final index) => (
        text:
            'New ${_ruleLabel(index)} at the end of "$config", just above '
            'the default.',
        warn: false,
      ),
      QuickPlaceAbove(:final rule) => (
        text:
            'New ${_ruleLabel(rule)} in "$config", above the rule that '
            'used to catch it.',
        warn: false,
      ),
      QuickAlready(:final rule) => (
        text: '${_ruleLabel(rule)} of "$config" already sends this to $to.',
        warn: true,
      ),
      QuickByDefault() => (
        text: '"$config" already sends this to $to by default.',
        warn: true,
      ),
      QuickShadowed(:final rule, :final target) => (
        text:
            '${_ruleLabel(rule)} of "$config" already sends this to '
            '${_targetLabel(target)}, so a rule at the end would never '
            'fire.',
        warn: true,
      ),
    };
  }

  List<String> _notes(QuickPlan? plan) {
    if (plan == null) return const [];
    final app = processBaseName(widget.subject.app);
    return [
      if (plan.appRule case final i?)
        'For $app, ${_ruleLabel(i)} matches first, so this rule applies '
            'to other apps only. To change it for $app, choose "Only $app".',
      if (plan.uncertain)
        'Rules above use rule-sets or combined conditions that may also '
            'match; check the order on the Routing page.',
    ];
  }

  /// The snackbar text after a successful write.
  String _done() => widget.ctx.createsConfig
      ? 'Rule added to the new routing "${widget.ctx.newName}"'
      : 'Rule added to "${widget.ctx.active?.name}"';
}
