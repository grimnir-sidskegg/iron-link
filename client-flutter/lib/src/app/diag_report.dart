/// The exportable diagnostics report: everything the Doctor page collected in
/// one session (node ladders, check rows, a settings summary) rendered as
/// plain text or JSON. Pure Dart — no widgets — so the export is testable on
/// its own.
///
/// Secrets never enter it: the inputs are the daemon's diagnosis/check rows
/// (which carry no credentials) plus a hand-picked settings summary, and
/// every string is scrubbed again on the way out (UUIDs, URL userinfo and
/// query strings). Node addresses can appear — the diagnosis names them —
/// so [DiagReport.toText] / [DiagReport.toJson] take `hideAddresses`, which
/// replaces every IP and hostname with a stable placeholder.
library;

import 'dart:convert';

import '../wire/wire.dart';
import 'formats.dart';

/// A human label for a diagnosis stage id; unknown ids pass through.
String stageLabel(String stage) => switch (stage) {
  'config' => 'Config',
  'tcp' => 'TCP connect',
  'tls' => 'TLS / SNI',
  'proxy' => 'Proxy',
  'bulk' => 'Bulk download',
  _ => stage,
};

/// The stage's metrics as one readable line, or null when it has none:
/// tcp `5/5 connects`; bulk `512.0 KiB of 512.0 KiB · 1.2 MiB/s · stalled at
/// 16.0 KiB`. Unknown keys are appended as `key=value`.
String? formatStageMetrics(StageInfo stage) {
  final m = Map<String, int>.of(stage.metrics);
  if (m.isEmpty) return null;
  final parts = <String>[];
  final successes = m.remove('successes');
  final tries = m.remove('tries');
  if (successes != null || tries != null) {
    parts.add('${successes ?? 0}/${tries ?? 0} connects');
  }
  final bytes = m.remove('bytes');
  final target = m.remove('target_bytes');
  if (bytes != null) {
    parts.add(
      target != null && target > 0
          ? '${formatBytes(bytes)} of ${formatBytes(target)}'
          : '${formatBytes(bytes)} received',
    );
  } else if (target != null) {
    parts.add('target ${formatBytes(target)}');
  }
  final rate = m.remove('bytes_per_sec');
  if (rate != null) parts.add(formatRate(rate));
  final stalled = m.remove('stalled_at');
  if (stalled != null) parts.add('stalled at ${formatBytes(stalled)}');
  for (final e in m.entries) {
    parts.add('${e.key}=${e.value}');
  }
  return parts.join(' · ');
}

/// The ladder's one-line headline: the daemon's verdict when it sent one,
/// else derived from ok / failed_stage.
String ladderHeadline(DiagnosisInfo d) {
  if (d.verdict != null) return d.verdict!;
  if (d.ok) {
    final warned = d.stages.any((s) => s.effectiveStatus == StageStatus.warn);
    return warned ? 'Works, with warnings' : 'All stages passed';
  }
  final failed = d.failedStage;
  return failed == null
      ? 'Diagnosis failed'
      : 'Failed at ${stageLabel(failed)}';
}

/// The settings summary the report carries — only non-secret fields.
class DiagSettingsSummary {
  const DiagSettingsSummary({
    this.ipVersion,
    this.dnsStrategy,
    this.dnsServers = const [],
    this.dnsViaTunnel,
    this.tun,
    this.routing,
    this.profile,
  });

  /// Picks the summary fields out of [settings] (null when it could not be
  /// read) and the activation intent [active] (null when idle).
  factory DiagSettingsSummary.from(
    Settings? settings,
    PersistedEntry? active,
  ) => DiagSettingsSummary(
    ipVersion: settings?.ipVersion,
    dnsStrategy: settings?.dns.strategy,
    dnsServers: [
      for (final s in settings?.dns.servers ?? const <DnsServer>[])
        '${s.type} ${s.address}',
    ],
    dnsViaTunnel: settings?.dns.viaTunnel,
    tun: active?.tun,
    routing: active?.routing,
    profile: active?.profile,
  );

  final String? ipVersion;
  final String? dnsStrategy;
  final List<String> dnsServers;
  final bool? dnsViaTunnel;

  /// The running session's TUN flag; null when no session is up.
  final bool? tun;
  final String? routing;
  final String? profile;
}

/// One titled group of check rows (General, Network report, …).
class DiagSection {
  const DiagSection(this.title, this.checks);

  final String title;
  final List<DoctorCheck> checks;
}

/// Everything collected on the Doctor page in one session.
class DiagReport {
  const DiagReport({
    required this.generatedAt,
    required this.clientVersion,
    required this.os,
    this.daemonVersion,
    this.ladders = const [],
    this.sections = const [],
    this.settings,
  });

  final DateTime generatedAt;
  final String clientVersion;
  final String? daemonVersion;
  final String os;

  /// Node ladders, in the order they were run.
  final List<DiagnosisInfo> ladders;
  final List<DiagSection> sections;
  final DiagSettingsSummary? settings;

  String _stamp() => generatedAt.toUtc().toIso8601String();

  /// The readable plain-text report.
  String toText({bool hideAddresses = false}) {
    final m = _Scrubber(hideAddresses: hideAddresses);
    final b = StringBuffer()
      ..writeln('iron-link diagnostics report')
      ..writeln('Generated: ${_stamp()}')
      ..writeln('Client:    $clientVersion')
      ..writeln('Daemon:    ${daemonVersion ?? 'unknown'}')
      ..writeln('OS:        $os');
    if (hideAddresses) b.writeln('Addresses: hidden');

    final s = settings;
    if (s != null) {
      b
        ..writeln()
        ..writeln('== Settings ==')
        ..writeln('IP version:     ${s.ipVersion ?? 'unknown'}')
        ..writeln('DNS strategy:   ${s.dnsStrategy ?? 'unknown'}')
        ..writeln(
          'DNS servers:    ${s.dnsServers.isEmpty ? 'unknown' : m(s.dnsServers.join(', '))}',
        )
        ..writeln('DNS via tunnel: ${_yesNo(s.dnsViaTunnel)}')
        ..writeln(
          'TUN:            ${s.tun == null ? 'no session' : (s.tun! ? 'on' : 'off')}',
        )
        ..writeln('Routing:        ${s.routing ?? 'none'}');
      if (s.profile != null) b.writeln('Profile:        ${m(s.profile!)}');
    }

    for (final d in ladders) {
      b
        ..writeln()
        ..writeln('== Node: ${m(d.node)} ==')
        ..writeln('Verdict: ${m(ladderHeadline(d))}')
        ..writeln(
          'Result:  ${d.ok ? 'OK' : 'FAIL'}'
          '${d.failedStage != null ? ' (at ${d.failedStage})' : ''}',
        );
      if (d.core != null) b.writeln('Core:    ${d.core}');
      for (final st in d.stages) {
        _writeStage(b, st, m);
      }
    }

    for (final sec in sections) {
      b
        ..writeln()
        ..writeln('== ${sec.title} ==');
      if (sec.checks.isEmpty) b.writeln('(no rows)');
      for (final c in sec.checks) {
        b.writeln(
          '${_tag(c.status)} ${m(c.title)}'
          '${c.summary.isEmpty ? '' : ' — ${m(c.summary)}'}',
        );
        for (final d in c.details) {
          b.writeln('       ${m(d)}');
        }
        if (c.remedy != null && c.remedy!.summary.isNotEmpty) {
          b.writeln('       suggested: ${m(c.remedy!.summary)}');
        }
      }
    }
    return b.toString();
  }

  void _writeStage(StringBuffer b, StageInfo st, _Scrubber m) {
    final status = st.effectiveStatus;
    final dur = status == StageStatus.skipped ? '' : '  ${st.durationMs} ms';
    b.writeln('${_tag(status)} ${stageLabel(st.stage)}$dur');
    if (st.detail != null) b.writeln('       ${m(st.detail!)}');
    final metrics = formatStageMetrics(st);
    if (metrics != null) b.writeln('       metrics: $metrics');
    if (st.error != null) b.writeln('       error: ${m(st.error!)}');
    if (st.hint != null) b.writeln('       hint: ${m(st.hint!)}');
    for (final a in st.attempts) {
      final parts = <String>[
        a.status.isEmpty ? '?' : a.status,
        if (a.family.isNotEmpty) a.family,
        m(a.target),
        if (a.status != StageStatus.skipped) '${a.durationMs} ms',
        if (a.errorKind != null) '[${a.errorKind}]',
      ];
      final tail = [?a.error, ?a.note].map(m.call).join('; ');
      b.writeln('       - ${parts.join(' ')}${tail.isEmpty ? '' : ': $tail'}');
    }
  }

  /// The same content as a JSON document (pretty-printed).
  String toJsonText({bool hideAddresses = false}) =>
      const JsonEncoder.withIndent('  ')
          .convert(toJson(hideAddresses: hideAddresses));

  Map<String, Object?> toJson({bool hideAddresses = false}) {
    final m = _Scrubber(hideAddresses: hideAddresses);
    final s = settings;
    return {
      'generated_at': _stamp(),
      'client_version': clientVersion,
      'daemon_version': daemonVersion,
      'os': os,
      'addresses_hidden': hideAddresses,
      if (s != null)
        'settings': {
          'ip_version': s.ipVersion,
          'dns_strategy': s.dnsStrategy,
          'dns_servers': [for (final d in s.dnsServers) m(d)],
          'dns_via_tunnel': s.dnsViaTunnel,
          'tun': s.tun,
          'routing': s.routing,
          'profile': s.profile == null ? null : m(s.profile!),
        },
      'ladders': [for (final d in ladders) m.deep(d.toJson())],
      'sections': [
        for (final sec in sections)
          {
            'title': sec.title,
            'checks': [
              for (final c in sec.checks)
                m.deep({
                  'id': c.id,
                  'title': c.title,
                  'status': c.status,
                  'summary': c.summary,
                  'details': c.details,
                  if (c.remedy != null) 'remedy': c.remedy!.summary,
                }),
            ],
          },
      ],
    };
  }

  static String _yesNo(bool? v) => v == null ? 'unknown' : (v ? 'yes' : 'no');

  static String _tag(String status) => switch (status) {
    'ok' => '[OK]  ',
    'warn' => '[WARN]',
    'fail' => '[FAIL]',
    'skipped' => '[SKIP]',
    _ => '[ -- ]',
  };
}

/// Scrubs one string for export: always strips UUIDs, URL userinfo and URL
/// query strings; with [hideAddresses] also replaces IPs and hostnames with
/// stable numbered placeholders (`ip-1`, `host-2`) so rows stay comparable.
class _Scrubber {
  _Scrubber({required this.hideAddresses});

  final bool hideAddresses;
  final Map<String, String> _seen = {};
  int _ips = 0;
  int _hosts = 0;

  static final _uuid = RegExp(
    r'\b[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-'
    r'[0-9a-fA-F]{12}\b',
  );
  static final _userinfo = RegExp(r'([a-zA-Z][a-zA-Z0-9+.-]*://)[^\s/@"]+@');
  static final _query = RegExp(
    r'(\b[a-zA-Z][a-zA-Z0-9+.-]*://[^\s?"#]*)[?#][^\s"]*',
  );

  // An IPv6 candidate: hex groups and colons (optionally ending in a dotted
  // quad); accepted only with `::` or the full eight groups so clock times
  // like 10:00:00 survive.
  static final _ipv6 = RegExp(
    r'(?<![0-9A-Za-z:.])(?:[0-9A-Fa-f]{0,4}:){2,7}'
    r'(?:[0-9A-Fa-f]{1,4}|(?:\d{1,3}\.){3}\d{1,3})?(?![0-9A-Za-z:])',
  );
  static final _ipv4 = RegExp(r'(?<![\d.])(?:\d{1,3}\.){3}\d{1,3}(?![\d.])');
  static final _host = RegExp(
    r'(?<![\w.-])(?:[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?\.)+'
    r'[A-Za-z]{2,63}(?![\w-])',
  );

  String call(String s) {
    var out = s
        .replaceAll(_uuid, '<uuid>')
        .replaceAllMapped(_userinfo, (m) => m[1]!)
        .replaceAllMapped(_query, (m) => '${m[1]}?…');
    if (!hideAddresses) return out;
    out = out.replaceAllMapped(_ipv6, (m) {
      final v = m[0]!;
      final colons = ':'.allMatches(v).length;
      if (!v.contains('::') && colons < 7) return v;
      return _seen.putIfAbsent(v.toLowerCase(), () => 'ip-${++_ips}');
    });
    out = out.replaceAllMapped(
      _ipv4,
      (m) => _seen.putIfAbsent(m[0]!, () => 'ip-${++_ips}'),
    );
    out = out.replaceAllMapped(
      _host,
      (m) => _seen.putIfAbsent(m[0]!.toLowerCase(), () => 'host-${++_hosts}'),
    );
    return out;
  }

  /// Applies [call] to every string inside a decoded-JSON value.
  Object? deep(Object? v) {
    if (v is String) return call(v);
    if (v is Map) return {for (final e in v.entries) e.key: deep(e.value)};
    if (v is List) return [for (final x in v) deep(x)];
    return v;
  }
}
