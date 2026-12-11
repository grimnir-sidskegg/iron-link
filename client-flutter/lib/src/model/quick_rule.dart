/// "Add a routing rule from the Traffic screen" — the pure half.
///
/// Given the active routing config (an opaque JSON document, exactly as
/// `get_routing` returns it), one match ([QuickMatch]: a condition key + a
/// single value) and a route target, [planQuickRule] decides where the value
/// lands and [applyQuickRule] produces the edited document:
///
/// - If a plain rule with the SAME target and the SAME single condition key
///   already exists, the value is appended to that rule's list ([QuickMerge])
///   — the config keeps one rule per intent instead of growing a rule per
///   click, and the value inherits the position the user chose for that rule.
/// - Otherwise a new rule goes to the END of the list, just above the default
///   target ([QuickAppend]). New rules never jump to the top: first match
///   wins, and the user's existing order stays authoritative.
/// - If an earlier rule already matches the value, the outcome is either
///   [QuickAlready] (same target — nothing to do) or [QuickShadowed]
///   (different target — a rule at the end would never fire). A shadowed
///   value can still be placed directly above the shadowing rule, but only
///   as an explicit choice ([QuickPlaceAbove]).
///
/// A destination match can be scoped to one app ([QuickMatch.process]): the
/// rule then carries `process_name` next to the host condition, which
/// sing-box ANDs (different condition types in one rule all have to match;
/// the destination ones — domain*, ip_cidr — are ORed among themselves).
///
/// "Already matches" is decided for rules made only of comparable
/// conditions (domain / suffix / keyword, ip_cidr, process name / path);
/// rules that could still match but can't be evaluated here (logical rules,
/// rule-sets, rules with other conditions on the same traffic) set
/// [QuickPlan.uncertain], and for an all-apps destination rule, a rule
/// ahead that catches this particular app sets [QuickPlan.appRule].
///
/// Pure Dart, no Flutter imports.
library;

import 'dart:convert';

/// Condition keys the quick rule can write.
abstract final class QuickKey {
  static const processName = 'process_name';
  static const processPath = 'process_path';
  static const domain = 'domain';
  static const domainSuffix = 'domain_suffix';
  static const ipCidr = 'ip_cidr';
}

/// What a quick rule matches: [key] (a [QuickKey]) holding the single
/// [value], and for a destination key optionally [process] — a process
/// name the rule is limited to (null = every app).
final class QuickMatch {
  const QuickMatch(this.key, this.value, {this.process});

  final String key;
  final String value;
  final String? process;

  /// True for an app match (process_name / process_path) — no host.
  bool get isApp => key == QuickKey.processName || key == QuickKey.processPath;

  /// The rule this match writes (without a target).
  Map<String, Object?> get conditions => {
    if (process != null) QuickKey.processName: [process],
    key: [value],
  };

  @override
  bool operator ==(Object other) =>
      other is QuickMatch &&
      other.key == key &&
      other.value == value &&
      other.process == process;

  @override
  int get hashCode => Object.hash(key, value, process);

  @override
  String toString() =>
      process == null ? '$key: $value' : '$key: $value (only $process)';
}

/// Where a quick rule lands, from [planQuickRule]. Rule indices are 0-based
/// positions in the config's `rules` list.
sealed class QuickPlan {
  const QuickPlan({this.uncertain = false, this.appRule});

  /// A rule ahead of the landing spot might also match (rule-set, logical or
  /// multi-condition rule) — the outcome can't be proven here.
  final bool uncertain;

  /// A rule ahead of the landing spot that matches the destination's app
  /// with a different target: for THAT app the new rule never fires (it
  /// still does for every other app).
  final int? appRule;
}

/// The value is already routed to the target by rule [rule].
final class QuickAlready extends QuickPlan {
  const QuickAlready(this.rule);
  final int rule;
}

/// The value is appended to the existing rule [rule].
final class QuickMerge extends QuickPlan {
  const QuickMerge(this.rule, {super.uncertain, super.appRule});
  final int rule;
}

/// No rule matches and the config's default target already is the target —
/// a rule would add nothing.
final class QuickByDefault extends QuickPlan {
  const QuickByDefault();
}

/// A new rule is inserted at [index] (== the rule count: the end).
final class QuickAppend extends QuickPlan {
  const QuickAppend(this.index, {super.uncertain, super.appRule});
  final int index;
}

/// Rule [rule] already sends the value to [target], so a rule placed at the
/// end would never fire.
final class QuickShadowed extends QuickPlan {
  const QuickShadowed(this.rule, this.target);
  final int rule;
  final Object? target;
}

/// The explicit resolution of a [QuickShadowed]: a new rule directly above
/// rule [rule], taking priority over it.
final class QuickPlaceAbove extends QuickPlan {
  const QuickPlaceAbove(this.rule, {super.uncertain, super.appRule});
  final int rule;
}

/// Route targets — a rule with any other target (sniff / resolve /
/// hijack-dns) is an action, evaluation continues past it.
bool isRouteTarget(Object? t) =>
    t == 'DefaultProxy' ||
    t == 'Direct' ||
    t == 'Block' ||
    t == 'DpiBypass' ||
    (t is Map && t.length == 1 && t['Node'] is String);

bool _sameTarget(Object? a, Object? b) => jsonEncode(a) == jsonEncode(b);

/// The basename of a unix or Windows executable path.
String processBaseName(String path) {
  final cut = path.lastIndexOf(RegExp(r'[/\\]'));
  return cut < 0 ? path : path.substring(cut + 1);
}

/// The suffix levels of [host] a domain rule can target, longest first,
/// down to two labels: `a.b.example.com` → `[a.b.example.com, b.example.com,
/// example.com]`. A single-label host yields just itself.
List<String> domainLevels(String host) {
  final h = _normHost(host);
  final labels = h.split('.');
  if (labels.length <= 2) return [h];
  return [
    for (var i = 0; i <= labels.length - 2; i++) labels.sublist(i).join('.'),
  ];
}

/// The level preselected for [host]: the registrable-looking part (the last
/// two labels, or three under a common second-level such as `co.uk`).
String defaultDomainLevel(String host) {
  final levels = domainLevels(host);
  final labels = _normHost(host).split('.');
  const secondLevel = {
    'co',
    'com',
    'net',
    'org',
    'gov',
    'edu',
    'ac',
    'or',
    'ne',
  };
  if (labels.length >= 3 &&
      labels.last.length == 2 &&
      secondLevel.contains(labels[labels.length - 2])) {
    return levels[levels.length - 2];
  }
  return levels.last;
}

/// The single-address CIDR for [ip] (`/32` or `/128`); null if [ip] isn't
/// an address.
String? hostCidr(String ip) {
  final a = _parseIp(ip);
  if (a == null) return null;
  return '$ip/${a.length * 8}';
}

String _normHost(String h) {
  var s = h.trim().toLowerCase();
  while (s.endsWith('.')) {
    s = s.substring(0, s.length - 1);
  }
  return s;
}

/// sing-box `domain_suffix` semantics: `example.com` matches the domain and
/// its subdomains, `.example.com` only the subdomains.
bool _suffixMatches(String suffix, String domain) {
  final s = _normHost(suffix);
  final d = _normHost(domain);
  if (s.startsWith('.')) return d.endsWith(s);
  return d == s || d.endsWith('.$s');
}

/// Whether a suffix rule [ruleSuffix] covers every domain the suffix
/// [ours] (no leading dot: the domain and its subdomains) matches. With
/// sing-box semantics that is exactly "the rule matches [ours] itself".
bool _suffixCoversSuffix(String ruleSuffix, String ours) =>
    _suffixMatches(ruleSuffix, ours);

/// Whether a destination condition [ruleKey] = [values] matches every host
/// the destination match [m] matches.
bool _hostCovers(String ruleKey, Iterable<String> values, QuickMatch m) {
  switch (m.key) {
    case QuickKey.domain:
      final d = _normHost(m.value);
      return switch (ruleKey) {
        'domain' => values.any((v) => _normHost(v) == d),
        'domain_suffix' => values.any((v) => _suffixMatches(v, d)),
        'domain_keyword' => values.any((v) => v.isNotEmpty && d.contains(v)),
        _ => false,
      };
    case QuickKey.domainSuffix:
      final s = _normHost(m.value);
      return switch (ruleKey) {
        'domain_suffix' => values.any((v) => _suffixCoversSuffix(v, s)),
        'domain_keyword' => values.any((v) => v.isNotEmpty && s.contains(v)),
        _ => false,
      };
    case QuickKey.ipCidr:
      return ruleKey == 'ip_cidr' &&
          values.any((v) => _cidrContains(v, m.value));
  }
  return false;
}

/// sing-box's destination-address conditions: ORed with each other inside
/// one rule, ANDed with everything else.
const _hostKeys = {
  'domain',
  'domain_suffix',
  'domain_keyword',
  'domain_regex',
  'ip_cidr',
  'ip_is_private',
};

/// The process conditions (each ANDed).
const _processKeys = {'process_name', 'process_path', 'process_path_regex'};

/// The rule's condition keys (everything but `target`).
Iterable<String> _condKeys(Map<String, Object?> rule) =>
    rule.keys.where((k) => k != 'target');

/// A plain rule this module can reason about: an object, not logical, not
/// inverted.
bool _plain(Object? rule) =>
    rule is Map<String, Object?> &&
    rule['type'] != 'logical' &&
    rule['invert'] != true;

Iterable<String> _strings(Object? v) =>
    v is List ? v.whereType<String>() : const [];

/// Whether process condition [key] = [values] matches every connection of
/// the process named [name] at [path] ([path] null = only the name known).
bool _processCovers(
  String key,
  Iterable<String> values,
  String name,
  String? path,
) => switch (key) {
  'process_name' => values.contains(name),
  'process_path' => path != null && values.contains(path),
  _ => false,
};

/// How a plain route rule relates to [m]:
///
/// - [_Fit.covers]: it matches everything [m] matches, so it wins first;
/// - [_Fit.maybe]: it might match some of it, and that can't be decided
///   here (a regex, a rule-set, or extra conditions such as a port on an
///   otherwise covering rule);
/// - [_Fit.none]: it never does — or it is NARROWER than [m] (another
///   domain under the same suffix, a per-domain rule ahead of an app rule):
///   such a rule is an exception the user put there on purpose, and a rule
///   at the end handles the rest.
///
/// [app] is the full path of the app the traffic belongs to.
enum _Fit { covers, maybe, none }

_Fit _fit(Map<String, Object?> rule, QuickMatch m, String? app) {
  final keys = _condKeys(rule).toSet();
  if (keys.contains('rule_set')) return _Fit.maybe;
  final host = keys.intersection(_hostKeys);
  final proc = keys.intersection(_processKeys);
  final other = keys.difference(_hostKeys).difference(_processKeys);
  // Rules on other fields only (network, port, …) are ignored.
  if (host.isEmpty && proc.isEmpty) return _Fit.none;

  // The process [m] pins, if any.
  final String? name;
  final String? path;
  if (m.isApp) {
    name = m.key == QuickKey.processName ? m.value : processBaseName(m.value);
    path = m.key == QuickKey.processPath ? m.value : null;
  } else {
    name = m.process;
    path = m.process == null ? null : app;
  }

  // The process side: does the rule's process part hold for all of [m]?
  var procCovers = true;
  if (proc.isNotEmpty) {
    if (name == null) {
      // An all-apps destination match: a process-scoped rule takes only
      // that app's share — reported as [QuickPlan.appRule].
      return _Fit.none;
    }
    procCovers = proc.every(
      (k) => _processCovers(k, _strings(rule[k]), name!, path),
    );
    if (!procCovers && !proc.contains('process_path_regex')) {
      return _Fit.none;
    }
  }

  // The destination side.
  var hostCovers = true;
  if (host.isNotEmpty) {
    if (m.isApp) return _Fit.none; // a per-host exception ahead
    hostCovers = host.any((k) => _hostCovers(k, _strings(rule[k]), m));
    if (!hostCovers && !host.contains('domain_regex')) return _Fit.none;
  }

  if (procCovers && hostCovers && other.isEmpty) return _Fit.covers;
  return _Fit.maybe;
}

/// Whether [rule] is one [m]'s value can be appended to: the same target,
/// and exactly [m]'s shape — the same single destination / app key, plus
/// for a scoped match `process_name: [that one process]`.
bool _mergeable(Map<String, Object?> rule, QuickMatch m, Object? target) {
  if (!_sameTarget(rule['target'], target)) return false;
  final keys = _condKeys(rule).toSet();
  if (rule[m.key] is! List) return false;
  if (m.process == null) return keys.length == 1 && keys.single == m.key;
  final names = rule[QuickKey.processName];
  return keys.length == 2 &&
      keys.contains(QuickKey.processName) &&
      names is List &&
      names.length == 1 &&
      names.single == m.process;
}

/// Decides where [match] → [target] lands in the routing [doc].
///
/// [app] is the full path of the app the traffic belongs to; it feeds
/// [QuickPlan.appRule] and lets `process_path` rules be compared.
QuickPlan planQuickRule(
  Map<String, Object?> doc,
  QuickMatch match,
  Object? target, {
  String? app,
}) {
  final rules = (doc['rules'] is List) ? doc['rules'] as List : const [];

  // The first route rule that definitely matches.
  int? first;
  for (var i = 0; i < rules.length; i++) {
    final r = rules[i];
    if (!_plain(r)) continue;
    r as Map<String, Object?>;
    if (!isRouteTarget(r['target'])) continue;
    if (_fit(r, match, app) == _Fit.covers) {
      first = i;
      break;
    }
  }

  // The first rule the value can be merged into.
  int? merge;
  for (var i = 0; i < rules.length; i++) {
    final r = rules[i];
    if (_plain(r) && _mergeable(r as Map<String, Object?>, match, target)) {
      merge = i;
      break;
    }
  }

  if (first != null && _sameTarget((rules[first] as Map)['target'], target)) {
    return QuickAlready(first);
  }
  if (merge != null && (first == null || merge < first)) {
    return QuickMerge(
      merge,
      uncertain: _uncertain(rules, merge, match, app),
      appRule: _appRule(rules, merge, match, target, app),
    );
  }
  if (first != null) {
    return QuickShadowed(first, (rules[first] as Map)['target']);
  }
  final uncertain = _uncertain(rules, rules.length, match, app);
  final appRule = _appRule(rules, rules.length, match, target, app);
  if (!uncertain &&
      appRule == null &&
      _sameTarget(doc['default_target'], target)) {
    return const QuickByDefault();
  }
  return QuickAppend(rules.length, uncertain: uncertain, appRule: appRule);
}

/// The explicit "place it above the shadowing rule" plan for [shadowed].
QuickPlan placeAbove(
  Map<String, Object?> doc,
  QuickShadowed shadowed,
  QuickMatch match,
  Object? target, {
  String? app,
}) {
  final rules = (doc['rules'] is List) ? doc['rules'] as List : const [];
  return QuickPlaceAbove(
    shadowed.rule,
    uncertain: _uncertain(rules, shadowed.rule, match, app),
    appRule: _appRule(rules, shadowed.rule, match, target, app),
  );
}

bool _uncertain(List rules, int before, QuickMatch match, String? app) {
  for (var i = 0; i < before; i++) {
    final r = rules[i];
    if (r is! Map<String, Object?>) return true;
    if (r['type'] == 'logical') return true;
    if (!isRouteTarget(r['target'])) continue;
    if (r['invert'] == true) {
      final keys = _condKeys(r).toSet();
      if (keys.any(_hostKeys.contains) || keys.any(_processKeys.contains)) {
        return true;
      }
      continue;
    }
    // A process-scoped rule ahead of an all-apps destination rule is
    // reported as [QuickPlan.appRule], not as uncertainty.
    if (_fit(r, match, app) == _Fit.maybe &&
        !(_isAppScopedFor(r, match, app))) {
      return true;
    }
  }
  return false;
}

/// [rule] limits itself to [app]'s process and otherwise covers the
/// all-apps destination match [m] — i.e. it is an "app rule" for [m].
bool _isAppScopedFor(Map<String, Object?> rule, QuickMatch m, String? app) {
  if (m.isApp || m.process != null || app == null || app.isEmpty) return false;
  final keys = _condKeys(rule).toSet();
  final proc = keys.intersection(_processKeys);
  if (proc.isEmpty) return false;
  final name = processBaseName(app);
  if (!proc.every((k) => _processCovers(k, _strings(rule[k]), name, app))) {
    return false;
  }
  final scoped = QuickMatch(m.key, m.value, process: name);
  return _fit(rule, scoped, app) == _Fit.covers;
}

int? _appRule(
  List rules,
  int before,
  QuickMatch match,
  Object? target,
  String? app,
) {
  for (var i = 0; i < before; i++) {
    final r = rules[i];
    if (!_plain(r)) continue;
    r as Map<String, Object?>;
    if (!isRouteTarget(r['target']) || _sameTarget(r['target'], target)) {
      continue;
    }
    if (_isAppScopedFor(r, match, app)) return i;
  }
  return null;
}

/// A deep copy of a JSON document.
Map<String, Object?> _copy(Map<String, Object?> doc) =>
    (jsonDecode(jsonEncode(doc)) as Map).cast<String, Object?>();

/// [doc] with [plan] applied: the value merged, or a new single-condition
/// rule inserted. [QuickAlready] and [QuickShadowed] change nothing.
Map<String, Object?> applyQuickRule(
  Map<String, Object?> doc,
  QuickPlan plan,
  QuickMatch match,
  Object? target,
) {
  final out = _copy(doc);
  final rules = (out['rules'] is List)
      ? (out['rules'] as List).cast<Object?>().toList()
      : <Object?>[];
  final fresh = <String, Object?>{...match.conditions, 'target': target};
  switch (plan) {
    case QuickMerge(:final rule):
      final r = (rules[rule] as Map).cast<String, Object?>();
      r[match.key] = [...(r[match.key] as List), match.value];
      rules[rule] = r;
    case QuickAppend(:final index):
      rules.insert(index, fresh);
    case QuickPlaceAbove(:final rule):
      rules.insert(rule, fresh);
    case QuickAlready() || QuickShadowed() || QuickByDefault():
      return out;
  }
  out['rules'] = rules;
  return out;
}

/// The name for a config the quick rule creates: [base], or `base-2`,
/// `base-3`, … if taken.
String freshRoutingName(Iterable<String> taken, {String base = 'my-rules'}) {
  final set = taken.toSet();
  if (!set.contains(base)) return base;
  for (var n = 2; ; n++) {
    final name = '$base-$n';
    if (!set.contains(name)) return name;
  }
}

/// Whether the active routing is one the user never edited: none at all, or
/// the profile's stock `default` with no rules. A quick rule never edits
/// that one — it creates a fresh config instead.
bool isStockRouting({required String? name, required int rules}) =>
    name == null || (name == 'default' && rules == 0);

/// A new config named [name]: [base]'s rule-sets and default target (or the
/// stock "everything to the default proxy") plus the single rule
/// [match] → [target]. No id — the daemon assigns one.
Map<String, Object?> newQuickRouting(
  String name,
  QuickMatch match,
  Object? target, {
  Map<String, Object?>? base,
}) {
  return <String, Object?>{
    'name': name,
    'rule_sets': base == null ? <Object?>[] : _copy(base)['rule_sets'] ?? [],
    'rules': [
      <String, Object?>{...match.conditions, 'target': target},
    ],
    'default_target': base?['default_target'] ?? 'DefaultProxy',
  };
}

// --- IP / CIDR -------------------------------------------------------------

List<int>? _parseIp(String s) {
  try {
    if (s.contains(':')) return Uri.parseIPv6Address(s);
    return Uri.parseIPv4Address(s);
  } on FormatException {
    return null;
  }
}

/// Whether the CIDR [cidr] contains [ours] (a CIDR or a bare address).
bool _cidrContains(String cidr, String ours) {
  final (net, bits) = _splitCidr(cidr) ?? (null, 0);
  final (addr, obits) = _splitCidr(ours) ?? (null, 0);
  if (net == null || addr == null || net.length != addr.length) return false;
  if (obits < bits) return false;
  for (var i = 0; i < bits; i++) {
    final byte = i ~/ 8;
    final mask = 0x80 >> (i % 8);
    if ((net[byte] & mask) != (addr[byte] & mask)) return false;
  }
  return true;
}

(List<int>, int)? _splitCidr(String s) {
  final slash = s.indexOf('/');
  final ip = _parseIp(slash < 0 ? s.trim() : s.substring(0, slash).trim());
  if (ip == null) return null;
  final max = ip.length * 8;
  if (slash < 0) return (ip, max);
  final bits = int.tryParse(s.substring(slash + 1).trim(), radix: 10);
  if (bits == null || bits < 0 || bits > max) return null;
  return (ip, bits);
}
