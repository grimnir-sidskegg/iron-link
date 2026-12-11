import 'package:material_ui/material_ui.dart';

import '../app/formats.dart';
import '../app/session.dart';
import '../app/version.dart';
import '../ipc/client.dart';
import '../platform/open_url.dart';
import '../wire/wire.dart';
import 'app.dart';
import 'theme/app_colors.dart';
import 'theme/app_typography.dart';
import 'update_banner.dart';
import 'widgets/iron_widgets.dart';

/// The Updates screen: the live status block (versions, the age of the last
/// successful check, staleness and failing-check warnings, "Check now", the
/// offered update's affordance — the same widget the Home banner
/// uses) and the update policy (three persisted flags — the master switch
/// and the two transports the daemon may check/download over).
///
/// The policy flags live in the daemon-global settings document, which the
/// Settings page also edits as a whole. To never write back a stale copy of
/// the other fields, each toggle applies immediately as a read-modify-write:
/// fetch the current document, change the one flag, send it back.
class UpdatesPage extends StatefulWidget {
  const UpdatesPage({
    super.key,
    required this.client,
    required this.session,
    this.clock,
    this.host,
  });

  final DaemonClient client;
  final DaemonSession session;

  /// The wall clock the check age is measured against (tests pin it);
  /// null = [DateTime.now].
  final DateTime Function()? clock;

  /// The OS the release-notes link opens on; null = [HostOs.current].
  final HostOs? host;

  /// With automatic checks on, no successful check for this long means the
  /// daily checks are failing (the daemon checks about every 24 h).
  static const failingChecksAfter = Duration(days: 7);

  @override
  State<UpdatesPage> createState() => _UpdatesPageState();
}

class _UpdatesPageState extends State<UpdatesPage> {
  Settings? _doc;
  String? _error;
  bool _saving = false;

  @override
  void initState() {
    super.initState();
    _load();
  }

  Future<void> _load() async {
    try {
      final doc = await widget.client.getSettings();
      if (!mounted) return;
      setState(() {
        _doc = doc;
        _error = null;
      });
    } on ClientException catch (e) {
      if (!mounted) return;
      setState(() => _error = e.message);
    }
  }

  /// Applies one policy flag: re-reads the document so only [apply]'s field
  /// changes, then saves it. On failure the switches show the last state
  /// read from the daemon.
  Future<void> _set(void Function(Settings doc) apply) async {
    if (_saving) return;
    setState(() => _saving = true);
    try {
      final doc = await widget.client.getSettings();
      apply(doc);
      await widget.client.setSettings(doc);
      if (!mounted) return;
      setState(() {
        _doc = doc;
        _error = null;
        _saving = false;
      });
    } on ClientException catch (e) {
      if (!mounted) return;
      setState(() => _saving = false);
      showSnack(context, e.message, error: true);
      await _load();
    }
  }

  @override
  Widget build(BuildContext context) {
    final t = context.iron;
    final doc = _doc;
    return Scaffold(
      backgroundColor: t.panel,
      body: ListView(
        padding: const EdgeInsets.fromLTRB(24, 16, 24, 24),
        children: [
          // ---- Screen-title row (hosted below the shell's title bar) ----
          Padding(
            padding: const EdgeInsets.only(bottom: 4),
            child: Row(
              children: [
                Text('Updates', style: context.screenTitle),
                const Spacer(),
                IronIconButton(
                  icon: Icons.refresh,
                  onPressed: _load,
                  tooltip: 'Reload settings from the daemon',
                ),
              ],
            ),
          ),
          if (_error != null)
            Padding(
              padding: const EdgeInsets.only(top: 8),
              child: Text(_error!, style: TextStyle(color: t.danger)),
            ),
          const SizedBox(height: 16),
          // The status block tracks the session (busy flag, check replies,
          // download progress) — scoped so the rest of the page stays put.
          // It does not need the settings document, so it renders even when
          // that failed to load.
          IronSectionGroup(
            title: 'Status',
            rows: [
              ListenableBuilder(
                listenable: widget.session,
                builder: (context, _) => _updateStatusBlock(t),
              ),
            ],
          ),
          if (doc == null && _error == null)
            const Padding(
              padding: EdgeInsets.only(top: 48),
              child: Center(child: CircularProgressIndicator()),
            )
          else if (doc != null) ...[
            const SizedBox(height: 20),
            _policySection(doc),
          ],
          const SizedBox(height: 20),
          _aboutSection(),
        ],
      ),
    );
  }

  Widget _policySection(Settings doc) {
    final transportsOff = !doc.updateViaTunnel && !doc.updateViaDirect;
    final enabled = !_saving;
    return IronSectionGroup(
      title: 'Update checks',
      rows: [
        IronSettingRow(
          title: 'Check for updates automatically',
          subtitle: 'About once a day; nothing installs by itself',
          trailing: IronSwitch(
            value: doc.autoUpdate,
            onChanged: enabled ? (v) => _set((d) => d.autoUpdate = v) : null,
          ),
        ),
        IronSettingRow(
          title: 'Check through the tunnel',
          subtitle: 'Reach the update manifest over the active session',
          trailing: IronSwitch(
            value: doc.updateViaTunnel,
            onChanged: enabled
                ? (v) => _set((d) => d.updateViaTunnel = v)
                : null,
          ),
        ),
        IronSettingRow(
          title: 'Check directly',
          subtitle: 'Reach it outside the tunnel when no session is up',
          trailing: IronSwitch(
            value: doc.updateViaDirect,
            onChanged: enabled
                ? (v) => _set((d) => d.updateViaDirect = v)
                : null,
          ),
        ),
        if (transportsOff)
          Padding(
            padding: const EdgeInsets.fromLTRB(16, 10, 16, 10),
            child: Text(
              'Both transports are off — checks are disabled.',
              style: TextStyle(fontSize: 12, color: context.appColors.warning),
            ),
          ),
      ],
    );
  }

  /// The license page lists the client's own (Flutter engine and Dart
  /// packages) and, registered in main(), the daemon's Go modules. It needs
  /// neither the daemon nor the settings document, so it always renders.
  Widget _aboutSection() {
    return IronSectionGroup(
      title: 'About',
      rows: [
        IronSettingRow(
          title: 'Open-source licenses',
          subtitle: 'Third-party components in the client and the daemon',
          trailing: IronButton(
            label: 'View',
            icon: Icons.description_outlined,
            onPressed: () => showLicensePage(
              context: context,
              applicationName: 'iron-link',
              applicationVersion: clientVersion,
            ),
          ),
        ),
      ],
    );
  }

  Future<void> _openNotes(String url) async {
    final ok = await openUrl(url, host: widget.host);
    if (!ok && mounted) {
      showSnack(context, 'Could not open $url', error: true);
    }
  }

  Widget _updateStatusBlock(IronTheme t) {
    final now = (widget.clock ?? DateTime.now)();
    final s = widget.session;
    final st = s.updateStatus;
    final offered = s.offeredUpdate;
    final err = s.lastUpdateCheckError;
    final versions = 'Daemon ${s.daemonVersion ?? '—'} · Client $clientVersion';
    final String detail;
    if (!s.connected) {
      detail = 'Daemon unreachable.';
    } else if (st == null) {
      // The verb answered "unimplemented" (or has not answered yet).
      detail = 'This daemon does not support update checks.';
    } else {
      // checked_at is the last SUCCESSFUL check (a failed one keeps the
      // previous verdict); the wire carries no failed-attempt stamp. The
      // daemon holds it in memory, so it is absent again after a restart.
      final age = timestampAge(st.checkedAt, now: now);
      detail = age == null
          ? 'Last successful check: none yet'
          : 'Last successful check: ${formatAge(age)} '
                '(${formatTimestamp(st.checkedAt)})';
    }
    final checkAge = timestampAge(st?.checkedAt, now: now);
    // Automatic checks on, a transport available, yet nothing succeeded
    // for a week: the checks are failing (host unreachable or blocked).
    // The settings document may still be loading — no hint until it is.
    final checksFailing =
        s.connected &&
        st != null &&
        _doc?.autoUpdate == true &&
        st.transport != 'disabled' &&
        checkAge != null &&
        checkAge >= UpdatesPage.failingChecksAfter;
    final staleNotes = st != null && st.stale && isOpenableUrl(st.notesUrl)
        ? st.notesUrl
        : null;
    final canCheck = s.connected && st != null;
    final small = Theme.of(context).textTheme.bodySmall;
    return Padding(
      padding: const EdgeInsets.fromLTRB(16, 12, 16, 12),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.start,
        children: [
          Row(
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Expanded(
                child: Column(
                  crossAxisAlignment: CrossAxisAlignment.start,
                  children: [
                    Text(versions, style: context.mono(13, color: t.text)),
                    const SizedBox(height: 3),
                    Text(detail, style: small?.copyWith(color: t.dim)),
                    if (offered != null)
                      Padding(
                        padding: const EdgeInsets.only(top: 3),
                        child: Text(
                          '${offered.latestVersion} available',
                          style: small?.copyWith(
                            color: t.accentStrong,
                            fontWeight: FontWeight.w600,
                          ),
                        ),
                      ),
                    if (st?.transport == 'disabled')
                      Padding(
                        padding: const EdgeInsets.only(top: 3),
                        child: Text(
                          'Checks are disabled by the transport settings.',
                          style: small?.copyWith(
                            color: context.appColors.warning,
                          ),
                        ),
                      ),
                    if (s.connected && st != null && st.stale)
                      Padding(
                        padding: const EdgeInsets.only(top: 3),
                        child: Text(
                          'The update feed is past its expiry date: the '
                          'publisher has not refreshed it for a long time, so '
                          'newer versions may be missing here. Check the '
                          "project's release page.",
                          style: small?.copyWith(
                            color: context.appColors.warning,
                          ),
                        ),
                      ),
                    if (checksFailing)
                      Padding(
                        padding: const EdgeInsets.only(top: 3),
                        child: Text(
                          'No successful check for ${checkAge.inDays} days '
                          'although automatic checks are on — the checks are '
                          'probably failing (update host unreachable or '
                          'blocked). The daemon log on the Logs screen has the '
                          'reason.',
                          style: small?.copyWith(
                            color: context.appColors.warning,
                          ),
                        ),
                      ),
                    if (err != null)
                      Padding(
                        padding: const EdgeInsets.only(top: 3),
                        child: Text(
                          err,
                          style: small?.copyWith(color: t.danger),
                        ),
                      ),
                  ],
                ),
              ),
              if (canCheck) ...[
                const SizedBox(width: 12),
                if (s.updateBusy)
                  const Padding(
                    padding: EdgeInsets.all(8),
                    child: SizedBox(
                      width: 18,
                      height: 18,
                      child: CircularProgressIndicator(strokeWidth: 2),
                    ),
                  )
                else
                  IronButton(
                    label: 'Check now',
                    icon: Icons.refresh,
                    onPressed: s.checkForUpdates,
                  ),
              ],
            ],
          ),
          if (offered != null && s.connected) ...[
            const SizedBox(height: 10),
            UpdateActions(session: s, status: offered),
          ] else if (staleNotes != null && s.connected) ...[
            const SizedBox(height: 10),
            IronButton(
              label: 'Last release notes',
              icon: Icons.open_in_new,
              onPressed: () => _openNotes(staleNotes),
            ),
          ],
        ],
      ),
    );
  }
}
