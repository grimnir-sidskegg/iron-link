import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/model/quick_rule.dart';

Map<String, Object?> doc(List<Object?> rules) => {
  'id': 'r1',
  'name': 'basic',
  'rule_sets': <Object?>[],
  'rules': rules,
  'default_target': 'Direct',
};

void main() {
  group('helpers', () {
    test('domain levels and default level', () {
      expect(domainLevels('rr3.sn-x.googlevideo.com'), [
        'rr3.sn-x.googlevideo.com',
        'sn-x.googlevideo.com',
        'googlevideo.com',
      ]);
      expect(domainLevels('example.com'), ['example.com']);
      expect(domainLevels('localhost'), ['localhost']);
      expect(defaultDomainLevel('a.b.example.com'), 'example.com');
      expect(defaultDomainLevel('www.bbc.co.uk'), 'bbc.co.uk');
      expect(defaultDomainLevel('WWW.Example.COM.'), 'example.com');
    });

    test('host cidr', () {
      expect(hostCidr('203.0.113.7'), '203.0.113.7/32');
      expect(hostCidr('2001:db8::1'), '2001:db8::1/128');
      expect(hostCidr('example.com'), isNull);
    });

    test('process base name', () {
      expect(processBaseName('/usr/bin/firefox'), 'firefox');
      expect(processBaseName(r'C:\Program Files\App\app.exe'), 'app.exe');
    });

    test('stock routing and fresh names', () {
      expect(isStockRouting(name: null, rules: 0), isTrue);
      expect(isStockRouting(name: 'default', rules: 0), isTrue);
      expect(isStockRouting(name: 'default', rules: 2), isFalse);
      expect(isStockRouting(name: 'basic', rules: 0), isFalse);
      expect(freshRoutingName(['default']), 'my-rules');
      expect(freshRoutingName(['my-rules', 'my-rules-2']), 'my-rules-3');
    });
  });

  group('plan', () {
    test('nothing to add when the default target already matches', () {
      final d = doc([]); // default_target: Direct
      const m = QuickMatch(QuickKey.domainSuffix, 'example.com');
      expect(planQuickRule(d, m, 'Direct'), isA<QuickByDefault>());
      final r = doc([
        {
          'rule_set': ['x'],
          'target': 'Block',
        },
      ]);
      expect(planQuickRule(r, m, 'Direct'), isA<QuickAppend>()); // uncertain
    });

    const m = QuickMatch(QuickKey.domainSuffix, 'example.com');

    test('empty config appends at the end', () {
      final d = doc([]);
      final p = planQuickRule(d, m, 'DefaultProxy');
      expect(p, isA<QuickAppend>());
      expect((p as QuickAppend).index, 0);
      expect(applyQuickRule(d, p, m, 'DefaultProxy')['rules'], [
        {
          'domain_suffix': ['example.com'],
          'target': 'DefaultProxy',
        },
      ]);
    });

    test('new rule goes to the end, not the top', () {
      final d = doc([
        {
          'process_name': ['steam'],
          'target': 'Direct',
        },
        {
          'domain_suffix': ['other.org'],
          'target': 'Block',
        },
      ]);
      final p = planQuickRule(d, m, 'DefaultProxy') as QuickAppend;
      expect(p.index, 2);
      final rules = applyQuickRule(d, p, m, 'DefaultProxy')['rules'] as List;
      expect(rules.last, {
        'domain_suffix': ['example.com'],
        'target': 'DefaultProxy',
      });
      expect(rules.first, {
        'process_name': ['steam'],
        'target': 'Direct',
      });
    });

    test('merges into an existing rule with the same key and target', () {
      final d = doc([
        {
          'process_name': ['steam'],
          'target': 'Direct',
        },
        {
          'domain_suffix': ['a.org', 'b.org'],
          'target': 'DefaultProxy',
        },
        {
          'domain_suffix': ['c.org'],
          'target': 'DefaultProxy',
        },
      ]);
      final p = planQuickRule(d, m, 'DefaultProxy');
      expect(p, isA<QuickMerge>());
      expect((p as QuickMerge).rule, 1);
      final out = applyQuickRule(d, p, m, 'DefaultProxy');
      expect((out['rules'] as List)[1], {
        'domain_suffix': ['a.org', 'b.org', 'example.com'],
        'target': 'DefaultProxy',
      });
      // The input document is untouched.
      expect(((d['rules'] as List)[1] as Map)['domain_suffix'], [
        'a.org',
        'b.org',
      ]);
    });

    test('does not merge into a multi-condition rule or another target', () {
      final d = doc([
        {
          'domain_suffix': ['example.com'],
          'port': [443],
          'target': 'DefaultProxy',
        },
        {
          'domain_suffix': ['b.org'],
          'target': 'Direct',
        },
      ]);
      final p = planQuickRule(d, m, 'DefaultProxy');
      expect(p, isA<QuickAppend>());
      expect(p.uncertain, isTrue); // the port rule touches domains too
    });

    test('node targets compare by node id', () {
      final d = doc([
        {
          'domain_suffix': ['a.org'],
          'target': {'Node': 'n1'},
        },
        {
          'domain_suffix': ['b.org'],
          'target': {'Node': 'n2'},
        },
      ]);
      final p = planQuickRule(d, m, {'Node': 'n2'}) as QuickMerge;
      expect(p.rule, 1);
    });

    test('already routed by a covering suffix with the same target', () {
      final d = doc([
        {
          'domain_suffix': ['example.com'],
          'target': 'DefaultProxy',
        },
      ]);
      const sub = QuickMatch(QuickKey.domainSuffix, 'cdn.example.com');
      expect(planQuickRule(d, sub, 'DefaultProxy'), isA<QuickAlready>());
      const exact = QuickMatch(QuickKey.domain, 'www.example.com');
      expect(planQuickRule(d, exact, 'DefaultProxy'), isA<QuickAlready>());
    });

    test('shadowed by an earlier rule with another target', () {
      final d = doc([
        {
          'domain_suffix': ['google.com'],
          'target': 'DefaultProxy',
        },
        {
          'process_name': ['steam'],
          'target': 'Direct',
        },
      ]);
      const mail = QuickMatch(QuickKey.domainSuffix, 'mail.google.com');
      final p = planQuickRule(d, mail, 'Direct');
      expect(p, isA<QuickShadowed>());
      expect((p as QuickShadowed).rule, 0);
      expect(p.target, 'DefaultProxy');
      // Nothing changes unless the user explicitly places it above.
      expect(applyQuickRule(d, p, mail, 'Direct'), d);
      final above = placeAbove(d, p, mail, 'Direct');
      final rules = applyQuickRule(d, above, mail, 'Direct')['rules'] as List;
      expect(rules.first, {
        'domain_suffix': ['mail.google.com'],
        'target': 'Direct',
      });
      expect(rules.length, 3);
    });

    test('a merge candidate above the shadowing rule wins', () {
      final d = doc([
        {
          'domain_suffix': ['x.org'],
          'target': 'Direct',
        },
        {
          'domain_suffix': ['google.com'],
          'target': 'DefaultProxy',
        },
      ]);
      const mail = QuickMatch(QuickKey.domainSuffix, 'mail.google.com');
      final p = planQuickRule(d, mail, 'Direct');
      expect(p, isA<QuickMerge>());
      expect((p as QuickMerge).rule, 0);
    });

    test('a narrower earlier rule does not shadow a wider suffix', () {
      final d = doc([
        {
          'domain_suffix': ['mail.google.com'],
          'target': 'Direct',
        },
        {
          'domain': ['google.com'],
          'target': 'Direct',
        },
      ]);
      const g = QuickMatch(QuickKey.domainSuffix, 'google.com');
      expect(planQuickRule(d, g, 'DefaultProxy'), isA<QuickAppend>());
    });

    test('leading-dot suffix and keyword', () {
      final d = doc([
        {
          'domain_suffix': ['.example.com'],
          'target': 'Block',
        },
      ]);
      // `.example.com` matches subdomains only — not example.com itself.
      expect(planQuickRule(d, m, 'DefaultProxy'), isA<QuickAppend>());
      const sub = QuickMatch(QuickKey.domainSuffix, 'a.example.com');
      expect(planQuickRule(d, sub, 'DefaultProxy'), isA<QuickShadowed>());
      final k = doc([
        {
          'domain_keyword': ['goog'],
          'target': 'Block',
        },
      ]);
      const g = QuickMatch(QuickKey.domainSuffix, 'google.com');
      expect(planQuickRule(k, g, 'DefaultProxy'), isA<QuickShadowed>());
    });

    test('process name and path', () {
      final d = doc([
        {
          'process_name': ['firefox'],
          'target': 'DefaultProxy',
        },
      ]);
      const path = QuickMatch(QuickKey.processPath, '/usr/lib/firefox/firefox');
      expect(planQuickRule(d, path, 'DefaultProxy'), isA<QuickAlready>());
      expect(planQuickRule(d, path, 'Direct'), isA<QuickShadowed>());
      const name = QuickMatch(QuickKey.processName, 'firefox-bin');
      expect(planQuickRule(d, name, 'Block'), isA<QuickAppend>());
    });

    test('ip cidr containment', () {
      final d = doc([
        {
          'ip_cidr': ['203.0.113.0/24'],
          'target': 'Direct',
        },
      ]);
      const inside = QuickMatch(QuickKey.ipCidr, '203.0.113.7/32');
      const outside = QuickMatch(QuickKey.ipCidr, '198.51.100.7/32');
      const v6 = QuickMatch(QuickKey.ipCidr, '2001:db8::1/128');
      expect(planQuickRule(d, inside, 'Block'), isA<QuickShadowed>());
      expect(planQuickRule(d, inside, 'Direct'), isA<QuickAlready>());
      expect(planQuickRule(d, outside, 'Block'), isA<QuickAppend>());
      expect(planQuickRule(d, v6, 'Block'), isA<QuickAppend>());
    });

    test('logical, rule-set, inverted and action rules', () {
      final d = doc([
        {
          'protocol': ['dns'],
          'target': 'HijackDns',
        },
        {'type': 'logical', 'mode': 'and', 'rules': [], 'target': 'Direct'},
        {
          'domain_suffix': ['example.com'],
          'invert': true,
          'target': 'Block',
        },
      ]);
      final p = planQuickRule(d, m, 'DefaultProxy');
      expect(p, isA<QuickAppend>());
      expect(p.uncertain, isTrue);
      final rs = doc([
        {
          'rule_set': ['geosite-x'],
          'target': 'Block',
        },
      ]);
      expect(planQuickRule(rs, m, 'DefaultProxy').uncertain, isTrue);
      final action = doc([
        {
          'domain_suffix': ['example.com'],
          'target': {'Sniff': {}},
        },
      ]);
      final pa = planQuickRule(action, m, 'DefaultProxy');
      expect(pa, isA<QuickAppend>());
      expect(pa.uncertain, isFalse);
    });

    test('app rule ahead of a destination rule', () {
      final d = doc([
        {
          'process_name': ['firefox'],
          'target': 'DefaultProxy',
        },
      ]);
      final p = planQuickRule(d, m, 'Direct', app: '/usr/bin/firefox');
      expect(p, isA<QuickAppend>());
      expect(p.appRule, 0);
      expect(
        planQuickRule(d, m, 'DefaultProxy', app: '/usr/bin/firefox').appRule,
        isNull,
      );
      expect(
        planQuickRule(d, m, 'Direct', app: '/usr/bin/curl').appRule,
        isNull,
      );
    });
  });

  test('new config copies the base default target and rule-sets', () {
    const m = QuickMatch(QuickKey.processName, 'steam');
    final base = {
      'id': 'd1',
      'name': 'default',
      'rule_sets': [
        {
          'tag': 't',
          'url': 'https://example.com/t.srs',
          'format': 'binary',
          'download_detour': null,
        },
      ],
      'rules': <Object?>[],
      'default_target': 'DefaultProxy',
    };
    final out = newQuickRouting('my-rules', m, 'Direct', base: base);
    expect(out.containsKey('id'), isFalse);
    expect(out['name'], 'my-rules');
    expect(out['default_target'], 'DefaultProxy');
    expect(out['rule_sets'], base['rule_sets']);
    expect(out['rules'], [
      {
        'process_name': ['steam'],
        'target': 'Direct',
      },
    ]);
    expect(newQuickRouting('x', m, 'Direct')['default_target'], 'DefaultProxy');
  });

  group('scoped to one app', () {
    const scoped = QuickMatch(
      QuickKey.domainSuffix,
      'example.com',
      process: 'firefox',
    );
    const app = '/usr/lib/firefox/firefox';

    test('writes process_name next to the host', () {
      final d = doc([]);
      final p = planQuickRule(d, scoped, 'DefaultProxy', app: app);
      expect(applyQuickRule(d, p, scoped, 'DefaultProxy')['rules'], [
        {
          'process_name': ['firefox'],
          'domain_suffix': ['example.com'],
          'target': 'DefaultProxy',
        },
      ]);
    });

    test('merges only into a rule for the same single process', () {
      final d = doc([
        {
          'process_name': ['firefox', 'chromium'],
          'domain_suffix': ['a.org'],
          'target': 'DefaultProxy',
        },
        {
          'process_name': ['firefox'],
          'domain_suffix': ['b.org'],
          'target': 'DefaultProxy',
        },
        {
          'domain_suffix': ['c.org'],
          'target': 'DefaultProxy',
        },
      ]);
      final p = planQuickRule(d, scoped, 'DefaultProxy', app: app);
      expect((p as QuickMerge).rule, 1);
      expect(
        ((applyQuickRule(d, p, scoped, 'DefaultProxy')['rules'] as List)[1]
            as Map)['domain_suffix'],
        ['b.org', 'example.com'],
      );
      // An all-apps value never merges into a process-scoped rule.
      const all = QuickMatch(QuickKey.domainSuffix, 'example.com');
      final pa = planQuickRule(d, all, 'DefaultProxy', app: app);
      expect((pa as QuickMerge).rule, 2);
    });

    test('an all-apps host rule or a whole-app rule covers it', () {
      final hostRule = doc([
        {
          'domain_suffix': ['example.com'],
          'target': 'Direct',
        },
      ]);
      expect(
        planQuickRule(hostRule, scoped, 'DefaultProxy', app: app),
        isA<QuickShadowed>(),
      );
      final appRule = doc([
        {
          'process_name': ['firefox'],
          'target': 'Block',
        },
      ]);
      expect(
        planQuickRule(appRule, scoped, 'DefaultProxy', app: app),
        isA<QuickShadowed>(),
      );
      final pathRule = doc([
        {
          'process_path': [app],
          'target': 'DefaultProxy',
        },
      ]);
      expect(
        planQuickRule(pathRule, scoped, 'DefaultProxy', app: app),
        isA<QuickAlready>(),
      );
    });

    test('another app or a narrower host does not interfere', () {
      final d = doc([
        {
          'process_name': ['chromium'],
          'target': 'Block',
        },
        {
          'process_name': ['firefox'],
          'domain': ['www.example.com'],
          'target': 'Block',
        },
      ]);
      final p = planQuickRule(d, scoped, 'DefaultProxy', app: app);
      expect(p, isA<QuickAppend>());
      expect(p.uncertain, isFalse);
      expect(p.appRule, isNull);
    });

    test('an all-apps rule at the end yields to a scoped rule ahead', () {
      final d = doc([
        {
          'process_name': ['firefox'],
          'domain_suffix': ['example.com'],
          'target': 'Block',
        },
      ]);
      const all = QuickMatch(QuickKey.domainSuffix, 'example.com');
      final p = planQuickRule(d, all, 'DefaultProxy', app: app);
      expect(p, isA<QuickAppend>());
      expect(p.appRule, 0);
      expect(p.uncertain, isFalse);
      // For another app's row the scoped rule is irrelevant.
      expect(
        planQuickRule(d, all, 'DefaultProxy', app: '/usr/bin/curl').appRule,
        isNull,
      );
    });

    test('per-host rules ahead of an app rule are exceptions', () {
      final d = doc([
        {
          'domain_suffix': ['example.com'],
          'target': 'Direct',
        },
      ]);
      const steam = QuickMatch(QuickKey.processName, 'steam');
      final p = planQuickRule(d, steam, 'Block');
      expect(p, isA<QuickAppend>());
      expect(p.uncertain, isFalse);
    });

    test('a regex condition makes it uncertain', () {
      final d = doc([
        {
          'domain_regex': [r'^ads\.'],
          'target': 'Block',
        },
      ]);
      final p = planQuickRule(d, scoped, 'DefaultProxy', app: app);
      expect(p.uncertain, isTrue);
    });
  });
}
