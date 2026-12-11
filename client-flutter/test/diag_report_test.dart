/// The exported diagnostics report: versions, settings summary, the node
/// ladder and every check row are in it; "hide addresses" masks IPs and
/// hostnames (stably); secrets never appear.
library;

import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/app/diag_report.dart';
import 'package:iron_link_flutter/src/wire/wire.dart';

const _uuid = '6f1c2a9e-0b7d-4c55-9a1e-3d2f8b7c6a51';

DiagReport _report() => DiagReport(
  generatedAt: DateTime.utc(2026, 12, 12, 10, 30),
  clientVersion: 'v0.4.0',
  daemonVersion: 'v0.4.1',
  os: 'linux 6.1',
  settings: DiagSettingsSummary.from(
    Settings(
      ipVersion: 'v4',
      dns: DnsSettings(
        servers: [DnsServer(type: 'tls', address: '192.0.2.53')],
        strategy: 'ipv4_only',
        viaTunnel: true,
      ),
    ),
    const PersistedEntry(profile: 'main', routing: 'split', tun: true),
  ),
  ladders: const [
    DiagnosisInfo(
      node: 'tokyo',
      ok: false,
      failedStage: 'tls',
      verdict: 'The network filters node.example.com',
      core: 'Xray',
      stages: [
        StageInfo(
          stage: 'tcp',
          ok: true,
          status: 'ok',
          durationMs: 31,
          metrics: {'successes': 5, 'tries': 5},
          attempts: [
            StageAttempt(
              target: '[2001:db8::1]:443',
              family: 'ipv6',
              status: 'ok',
              durationMs: 31,
            ),
            StageAttempt(
              target: '198.51.100.7:443',
              family: 'ipv4',
              status: 'fail',
              durationMs: 5000,
              error: 'dial tcp 198.51.100.7:443: i/o timeout',
              errorKind: 'timeout',
            ),
          ],
        ),
        StageInfo(
          stage: 'tls',
          ok: false,
          status: 'fail',
          durationMs: 80,
          hint: 'the network filters this node SNI node.example.com',
          attempts: [
            StageAttempt(
              target: 'sni=node.example.com',
              status: 'fail',
              durationMs: 40,
              errorKind: 'reset',
            ),
            StageAttempt(target: 'no SNI', status: 'ok', durationMs: 40),
          ],
        ),
        StageInfo(
          stage: 'bulk',
          ok: false,
          status: 'skipped',
          detail: 'proxy failed',
        ),
      ],
    ),
  ],
  sections: const [
    DiagSection('Device and network', [
      DoctorCheck(
        id: 'clock',
        title: 'Clock',
        status: 'warn',
        summary: 'Clock is 45 s ahead',
        details: ['reference: www.example.com at 10:30:00'],
      ),
    ]),
    DiagSection('Network report', [
      DoctorCheck(
        id: 'sub',
        title: 'Subscription host',
        status: 'ok',
        summary: 'reachable',
        details: [
          'fetched https://user:pw@sub.example.com/api/$_uuid?token=abc',
        ],
      ),
    ]),
  ],
);

void main() {
  test('the text report carries versions, settings, ladder and checks', () {
    final text = _report().toText();
    expect(text, contains('Generated: 2026-12-12T10:30:00.000Z'));
    expect(text, contains('Client:    v0.4.0'));
    expect(text, contains('Daemon:    v0.4.1'));
    expect(text, contains('OS:        linux 6.1'));
    expect(text, contains('IP version:     v4'));
    expect(text, contains('DNS strategy:   ipv4_only'));
    expect(text, contains('DNS servers:    tls 192.0.2.53'));
    expect(text, contains('DNS via tunnel: yes'));
    expect(text, contains('TUN:            on'));
    expect(text, contains('Routing:        split'));
    expect(text, contains('== Node: tokyo =='));
    expect(text, contains('Verdict: The network filters node.example.com'));
    expect(text, contains('Core:    Xray'));
    expect(text, contains('[OK]   TCP connect  31 ms'));
    expect(text, contains('metrics: 5/5 connects'));
    expect(text, contains('[FAIL] TLS / SNI  80 ms'));
    expect(text, contains('[SKIP] Bulk download\n       proxy failed'));
    expect(text, contains('198.51.100.7:443 5000 ms [timeout]'));
    expect(text, contains('== Device and network =='));
    expect(text, contains('[WARN] Clock — Clock is 45 s ahead'));
    expect(text, contains('10:30:00')); // a clock time is not an address
    expect(text, contains('== Network report =='));
  });

  test('secrets never reach the report', () {
    for (final hide in [false, true]) {
      final text = _report().toText(hideAddresses: hide);
      final json = _report().toJsonText(hideAddresses: hide);
      for (final out in [text, json]) {
        expect(out, isNot(contains(_uuid)));
        expect(out, isNot(contains('user:pw')));
        expect(out, isNot(contains('token=abc')));
      }
    }
  });

  test('hide addresses masks IPs and hostnames, stably', () {
    final text = _report().toText(hideAddresses: true);
    expect(text, contains('Addresses: hidden'));
    for (final addr in [
      '198.51.100.7',
      '2001:db8::1',
      '192.0.2.53',
      'node.example.com',
      'sub.example.com',
      'www.example.com',
    ]) {
      expect(text, isNot(contains(addr)), reason: addr);
    }
    // The same host gets the same placeholder everywhere.
    final sni = RegExp(r'sni=(host-\d+)').firstMatch(text)![1]!;
    expect(text, contains('Verdict: The network filters $sni'));
    // Structure survives: ports, versions, stage names, clock times.
    expect(text, contains(':443'));
    expect(text, contains('Client:    v0.4.0'));
    expect(text, contains('TCP connect'));
    expect(text, contains('10:30:00'));
  });

  test('the JSON variant parses and carries the ladder', () {
    final doc = jsonDecode(
      _report().toJsonText(hideAddresses: true),
    ) as Map<String, Object?>;
    expect(doc['client_version'], 'v0.4.0');
    expect(doc['daemon_version'], 'v0.4.1');
    expect(doc['addresses_hidden'], true);
    final ladder = (doc['ladders'] as List).single as Map<String, Object?>;
    expect(ladder['node'], 'tokyo');
    expect(ladder['core'], 'Xray');
    final stages = ladder['stages'] as List;
    expect(stages, hasLength(3));
    expect(jsonEncode(doc), isNot(contains('198.51.100.7')));
  });
}
