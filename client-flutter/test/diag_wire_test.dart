/// Decoding of the node-diagnosis ladder fields (stage status / detail /
/// hint / attempts / metrics, the verdict headline, the doctor reply's
/// diagnosis) and the settings.diagnostics block — both the current shape
/// and the older one that carries none of them.
library;

import 'package:collection/collection.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/wire/wire.dart';

const _newDiagnosis = {
  'node': 'tokyo',
  'ok': false,
  'failed_stage': 'tcp',
  'verdict': 'The node does not accept connections from this network',
  'core': 'Xray',
  'stages': [
    {'stage': 'config', 'ok': true, 'status': 'ok', 'duration_ms': 0},
    {
      'stage': 'tcp',
      'ok': false,
      'status': 'fail',
      'duration_ms': 5000,
      'error': 'dial tcp 198.51.100.7:443: i/o timeout',
      'detail': 'no address answered',
      'hint': 'the provider may filter this address',
      'attempts': [
        {
          'target': '[2001:db8::1]:443',
          'family': 'ipv6',
          'status': 'fail',
          'duration_ms': 5000,
          'error': 'connect: network is unreachable',
          'error_kind': 'unreachable',
        },
        {
          'target': '198.51.100.7:443',
          'family': 'ipv4',
          'status': 'fail',
          'duration_ms': 5000,
          'error': 'dial tcp 198.51.100.7:443: i/o timeout',
          'error_kind': 'timeout',
        },
        {
          'target': '203.0.113.9:443',
          'family': 'ipv4',
          'status': 'skipped',
          'note': 'IPv4 disabled in settings',
        },
      ],
      'metrics': {'successes': 0, 'tries': 5},
    },
    {
      'stage': 'tls',
      'ok': false,
      'status': 'skipped',
      'duration_ms': 0,
      'detail': 'tcp failed',
    },
  ],
};

void main() {
  test('a current diagnosis decodes every new field', () {
    final d = DiagnosisInfo.fromJson(_newDiagnosis);
    expect(d.verdict, startsWith('The node does not accept'));
    expect(d.core, 'Xray');
    expect(d.failedStage, 'tcp');
    final tcp = d.stages[1];
    expect(tcp.effectiveStatus, StageStatus.fail);
    expect(tcp.detail, 'no address answered');
    expect(tcp.hint, contains('filter'));
    expect(tcp.metrics, {'successes': 0, 'tries': 5});
    expect(tcp.attempts, hasLength(3));
    expect(tcp.attempts[0].family, 'ipv6');
    expect(tcp.attempts[1].errorKind, 'timeout');
    expect(tcp.attempts[2].status, 'skipped');
    expect(tcp.attempts[2].note, 'IPv4 disabled in settings');
    expect(tcp.attempts[2].error, isNull);
    expect(d.stages[2].isSkipped, isTrue);
  });

  test('an older diagnosis (no status/attempts/verdict) still decodes', () {
    final d = DiagnosisInfo.fromJson(const {
      'node': 'tokyo',
      'ok': false,
      'failed_stage': 'proxy',
      'stages': [
        {'stage': 'tcp', 'ok': true, 'duration_ms': 31},
        {
          'stage': 'proxy',
          'ok': false,
          'duration_ms': 8000,
          'error': 'context deadline exceeded',
        },
      ],
    });
    expect(d.verdict, isNull);
    expect(d.core, isNull);
    expect(d.stages[0].status, isNull);
    expect(d.stages[0].effectiveStatus, StageStatus.ok);
    expect(d.stages[1].effectiveStatus, StageStatus.fail);
    expect(d.stages[1].attempts, isEmpty);
    expect(d.stages[1].metrics, isEmpty);
    expect(d.stages[1].detail, isNull);
  });

  test('an unknown stage status falls back to ok/error', () {
    final s = StageInfo.fromJson(const {
      'stage': 'x',
      'ok': true,
      'status': 'mystery',
    });
    expect(s.effectiveStatus, StageStatus.ok);
  });

  test('the doctor request carries the node only when one is picked', () {
    expect(const DoctorRequest().toJson(), {'command': 'doctor'});
    expect(const DoctorRequest(node: 'n1').toJson(), {
      'command': 'doctor',
      'node': 'n1',
    });
  });

  test('doctor_report decodes the optional diagnosis', () {
    final withLadder = Response.fromJson({
      'status': 'doctor_report',
      'checks': [
        {'id': 'clock', 'title': 'Clock', 'status': 'ok'},
      ],
      'diagnosis': _newDiagnosis,
    });
    withLadder as DoctorReportResponse;
    expect(withLadder.checks.single.id, 'clock');
    expect(withLadder.diagnosis?.node, 'tokyo');

    final old = Response.fromJson({
      'status': 'doctor_report',
      'checks': [
        {'id': 'node_health', 'title': 'Node', 'status': 'fail'},
      ],
    });
    old as DoctorReportResponse;
    expect(old.diagnosis, isNull);
    expect(old.checks.single.id, 'node_health');
  });

  group('settings.diagnostics', () {
    Map<String, Object?> base() => Settings().toJson();

    test('absent stays absent on the way back (older daemon)', () {
      final s = Settings.fromJson(base());
      expect(s.diagnostics, isNull);
      expect(s.toJson().containsKey('diagnostics'), isFalse);
    });

    test('present round-trips unchanged', () {
      final json = base()
        ..['diagnostics'] = {
          'control_snis': ['www.example.com', 'cdn.example.net'],
          'bulk_url': 'https://example.com/blob',
        };
      final s = Settings.fromJson(json);
      expect(s.diagnostics!.controlSnis, [
        'www.example.com',
        'cdn.example.net',
      ]);
      expect(s.diagnostics!.bulkUrl, 'https://example.com/blob');
      expect(const DeepCollectionEquality().equals(s.toJson(), json), isTrue);
    });

    test('empty object decodes to empty defaults', () {
      final s = Settings.fromJson(
        base()..['diagnostics'] = <String, Object?>{},
      );
      expect(s.diagnostics!.controlSnis, isEmpty);
      expect(s.diagnostics!.bulkUrl, '');
      // Growable: the settings editor appends to it in place.
      s.diagnostics!.controlSnis.add('www.example.com');
    });
  });
}
