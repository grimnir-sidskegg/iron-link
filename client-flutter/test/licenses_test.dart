/// The daemon's Go module licenses: the Part 1 entry parser and the lazy
/// LicenseRegistry collector over the bundled asset.
library;

import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/app/licenses.dart';

final _rule = '=' * 80;
final _subrule = '-' * 80;

String _entry(String module, String version, String text) =>
    '$_rule\n$module  $version\nLicense file: LICENSE\n$_subrule\n$text\n\n';

void main() {
  // rootBundle (the collector's asset source) needs the services binding.
  TestWidgetsFlutterBinding.ensureInitialized();

  test('parses one entry per module, package name = module path', () {
    final text =
        _entry('example.com/a', 'v1.0.0', 'MIT License\n\nText A.') +
        // A bare rule inside a license text is not an entry boundary.
        _entry('example.com/b', 'v0.2.0', 'Apache\n$_rule\nstill B');
    final entries = parseGoModuleLicenses(text);
    expect(entries, hasLength(2));
    expect(entries[0].packages, ['example.com/a']);
    expect(entries[1].packages, ['example.com/b']);
    final b = entries[1].paragraphs.map((p) => p.text).join('\n');
    expect(b, contains('still B'));
    expect(b, isNot(contains('example.com/a')));
  });

  test('the bundled asset matches THIRD_PARTY_LICENSES Part 1', () {
    final asset = File(goModuleLicensesAsset).readAsStringSync();
    final entries = parseGoModuleLicenses(asset);
    final headers = RegExp(
      '^License file: ',
      multiLine: true,
    ).allMatches(asset).length;
    expect(entries, hasLength(headers));
    expect(entries.length, greaterThan(50));
    final all = File('../THIRD_PARTY_LICENSES').readAsStringSync();
    expect(all, contains(asset));
  });

  test('the registry serves the Go modules from the asset', () async {
    registerGoModuleLicenses();
    final packages = <String>{};
    await for (final e in LicenseRegistry.licenses) {
      packages.addAll(e.packages);
    }
    expect(packages, contains('github.com/sagernet/sing-box'));
  });
}
