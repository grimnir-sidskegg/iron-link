import 'package:material_ui/material_ui.dart';

import '../app/diag_report.dart';
import '../wire/wire.dart';
import 'theme/app_colors.dart';
import 'theme/app_typography.dart';
import 'widgets/iron_widgets.dart';

/// The staged node diagnosis ("ladder") — shared by the Diagnose dialog and
/// the Doctor page. A verdict headline on top, then one row per stage with
/// its status icon, duration, detail, metrics, error and hint; a skipped
/// stage is greyed out with its reason. Each stage's attempts (the
/// individual dials / ClientHellos) fold out on demand.
///
/// Works with an older daemon too: without `status` a stage's state is
/// derived from `ok`, and the absent fields simply do not render.
class NodeLadder extends StatefulWidget {
  const NodeLadder({super.key, required this.diagnosis, this.showNode = true});

  final DiagnosisInfo diagnosis;

  /// Show the node name under the headline (the dialog already titles it).
  final bool showNode;

  @override
  State<NodeLadder> createState() => _NodeLadderState();
}

/// The icon + colour + tag label for a stage / attempt / ladder status.
(IconData, Color, String) ladderStatusVisual(
  BuildContext context,
  String status,
) {
  final t = context.iron;
  final app = context.appColors;
  return switch (status) {
    StageStatus.ok => (Icons.check_circle, app.statusRunning, 'OK'),
    StageStatus.warn => (Icons.warning_amber_rounded, app.warning, 'WARN'),
    StageStatus.fail => (Icons.error, t.danger, 'FAIL'),
    StageStatus.skipped => (Icons.remove_circle_outline, t.faint, 'SKIPPED'),
    _ => (Icons.help_outline, t.dim, '—'),
  };
}

class _NodeLadderState extends State<NodeLadder> {
  /// Stage indices whose attempts are folded out.
  final Set<int> _expanded = {};

  @override
  void didUpdateWidget(NodeLadder old) {
    super.didUpdateWidget(old);
    if (!identical(old.diagnosis, widget.diagnosis)) _expanded.clear();
  }

  String _overall(DiagnosisInfo d) {
    if (!d.ok) return StageStatus.fail;
    return d.stages.any((s) => s.effectiveStatus == StageStatus.warn)
        ? StageStatus.warn
        : StageStatus.ok;
  }

  @override
  Widget build(BuildContext context) {
    final d = widget.diagnosis;
    final t = context.iron;
    final theme = Theme.of(context);
    final (icon, color, _) = ladderStatusVisual(context, _overall(d));
    final sub = [
      if (widget.showNode && d.node.isNotEmpty) d.node,
      if (d.core != null) 'core ${d.core}',
    ].join(' · ');
    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        Row(
          children: [
            IronIconTile(icon, color: color),
            const SizedBox(width: 12),
            Expanded(
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Text(
                    ladderHeadline(d),
                    style: theme.textTheme.titleMedium?.copyWith(
                      color: color,
                      fontWeight: FontWeight.w600,
                    ),
                  ),
                  if (sub.isNotEmpty)
                    Padding(
                      padding: const EdgeInsets.only(top: 2),
                      child: Text(
                        sub,
                        style: theme.textTheme.bodySmall?.copyWith(
                          color: t.dim,
                        ),
                      ),
                    ),
                ],
              ),
            ),
          ],
        ),
        const SizedBox(height: 10),
        if (d.stages.isEmpty)
          Text(
            'The daemon reported no stages.',
            style: theme.textTheme.bodySmall?.copyWith(color: t.dim),
          ),
        for (var i = 0; i < d.stages.length; i++) ...[
          if (i > 0) const IronDivider(),
          _stageRow(context, i, d.stages[i]),
        ],
      ],
    );
  }

  Widget _stageRow(BuildContext context, int index, StageInfo st) {
    final t = context.iron;
    final theme = Theme.of(context);
    final status = st.effectiveStatus;
    final skipped = status == StageStatus.skipped;
    final (icon, color, tag) = ladderStatusVisual(context, status);
    final metrics = formatStageMetrics(st);
    final expanded = _expanded.contains(index);
    final small = theme.textTheme.bodySmall;

    final row = Padding(
      padding: const EdgeInsets.symmetric(vertical: 8),
      child: Row(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Padding(
            padding: const EdgeInsets.only(top: 1),
            child: Icon(icon, size: 18, color: color),
          ),
          const SizedBox(width: 10),
          Expanded(
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Row(
                  children: [
                    Expanded(
                      child: Text(
                        stageLabel(st.stage),
                        style: theme.textTheme.titleSmall?.copyWith(
                          color: skipped ? t.faint : t.text,
                        ),
                      ),
                    ),
                    if (skipped)
                      IronTag(tag, color: color, uppercase: true)
                    else
                      Text(
                        '${st.durationMs} ms',
                        style: context.monoBodySmall?.copyWith(color: t.dim),
                      ),
                  ],
                ),
                if (st.detail != null)
                  _line(
                    st.detail!,
                    small?.copyWith(color: skipped ? t.faint : t.dim),
                  ),
                if (metrics != null)
                  _line(metrics, context.monoBodySmall?.copyWith(color: t.dim)),
                if (st.error != null && !skipped)
                  _line(
                    st.error!,
                    context.monoBodySmall?.copyWith(
                      color: status == StageStatus.fail ? t.danger : t.dim,
                    ),
                  ),
                if (skipped && st.detail == null && st.error != null)
                  _line(st.error!, small?.copyWith(color: t.faint)),
                if (st.hint != null)
                  Padding(
                    padding: const EdgeInsets.only(top: 4),
                    child: Row(
                      crossAxisAlignment: CrossAxisAlignment.start,
                      children: [
                        Icon(
                          Icons.lightbulb_outline,
                          size: 15,
                          color: context.appColors.warning,
                        ),
                        const SizedBox(width: 6),
                        Expanded(child: Text(st.hint!, style: small)),
                      ],
                    ),
                  ),
                if (st.attempts.isNotEmpty)
                  Padding(
                    padding: const EdgeInsets.only(top: 2),
                    child: InkWell(
                      borderRadius: BorderRadius.circular(6),
                      onTap: () => setState(() {
                        expanded
                            ? _expanded.remove(index)
                            : _expanded.add(index);
                      }),
                      child: Padding(
                        padding: const EdgeInsets.symmetric(vertical: 3),
                        child: Row(
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            Icon(
                              expanded ? Icons.expand_less : Icons.expand_more,
                              size: 16,
                              color: t.accentStrong,
                            ),
                            const SizedBox(width: 4),
                            Text(
                              '${st.attempts.length} '
                              '${st.attempts.length == 1 ? 'attempt' : 'attempts'}',
                              style: small?.copyWith(color: t.accentStrong),
                            ),
                          ],
                        ),
                      ),
                    ),
                  ),
                if (expanded)
                  for (final a in st.attempts) _attemptRow(context, a),
              ],
            ),
          ),
        ],
      ),
    );
    return skipped ? Opacity(opacity: 0.75, child: row) : row;
  }

  Widget _line(String text, TextStyle? style) => Padding(
    padding: const EdgeInsets.only(top: 2),
    child: Text(text, style: style),
  );

  Widget _attemptRow(BuildContext context, StageAttempt a) {
    final t = context.iron;
    final (icon, color, _) = ladderStatusVisual(context, a.status);
    final mono = context.monoBodySmall;
    final why = [?a.error, ?a.note].join(' — ');
    return Padding(
      padding: const EdgeInsets.only(top: 6, left: 4),
      child: Row(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Padding(
            padding: const EdgeInsets.only(top: 1),
            child: Icon(icon, size: 14, color: color),
          ),
          const SizedBox(width: 8),
          Expanded(
            child: Column(
              crossAxisAlignment: CrossAxisAlignment.start,
              children: [
                Wrap(
                  spacing: 8,
                  runSpacing: 2,
                  crossAxisAlignment: WrapCrossAlignment.center,
                  children: [
                    SelectableText(a.target, style: mono),
                    if (a.family.isNotEmpty) IronTag(a.family, color: t.dim),
                    if (a.status != StageStatus.skipped)
                      Text(
                        '${a.durationMs} ms',
                        style: mono?.copyWith(color: t.dim),
                      ),
                    if (a.errorKind != null)
                      IronTag(a.errorKind!, color: t.danger),
                  ],
                ),
                if (why.isNotEmpty)
                  Padding(
                    padding: const EdgeInsets.only(top: 2),
                    child: Text(why, style: mono?.copyWith(color: t.dim)),
                  ),
              ],
            ),
          ),
        ],
      ),
    );
  }
}
