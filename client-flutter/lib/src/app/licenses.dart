/// The daemon's Go module licenses on the in-app license page.
///
/// Flutter's LicenseRegistry already carries the engine's and every Dart
/// package's licenses (the NOTICES aggregate). The daemon is a separate Go
/// binary, so its modules are added here from a bundled asset: Part 1 of the
/// repository's THIRD_PARTY_LICENSES, which scripts/gen-go-licenses.py writes
/// to [goModuleLicensesAsset] and checks for staleness.
library;

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';

const goModuleLicensesAsset = 'assets/licenses/go-modules.txt';

final _rule = '=' * 80;
final _subrule = '-' * 80;
final _header = RegExp(r'^(\S+)  (\S+)$');

bool _registered = false;

/// Adds a LicenseRegistry collector for the daemon's Go modules. The
/// collector is lazy: the asset is read and parsed only when a license page
/// asks for the licenses. Repeated calls register once.
void registerGoModuleLicenses({AssetBundle? bundle}) {
  if (_registered) return;
  _registered = true;
  LicenseRegistry.addLicense(() async* {
    final text = await (bundle ?? rootBundle).loadString(
      goModuleLicensesAsset,
      cache: false,
    );
    yield* Stream.fromIterable(parseGoModuleLicenses(text));
  });
}

/// Parses the Part 1 entry format, one entry per module:
///
///     ==== (80)
///     <module path>  <version>
///     License file: <name>
///     ---- (80)
///     <license text up to the next entry>
///
/// Each becomes a [LicenseEntryWithLineBreaks] whose package name is the
/// module path. Text before the first entry is ignored.
List<LicenseEntry> parseGoModuleLicenses(String text) {
  final lines = text.replaceAll('\r\n', '\n').split('\n');
  final entries = <LicenseEntry>[];
  String? module;
  final body = <String>[];

  void flush() {
    final m = module;
    if (m == null) return;
    final licence = body.join('\n').trim();
    if (licence.isNotEmpty) {
      entries.add(LicenseEntryWithLineBreaks([m], licence));
    }
    body.clear();
    module = null;
  }

  var i = 0;
  while (i < lines.length) {
    // An entry header is the rule, "<module>  <version>", "License file:",
    // and the sub-rule — all four, so a stray rule inside a license text
    // stays part of that text.
    if (lines[i] == _rule &&
        i + 3 < lines.length &&
        _header.hasMatch(lines[i + 1]) &&
        lines[i + 2].startsWith('License file: ') &&
        lines[i + 3] == _subrule) {
      flush();
      module = _header.firstMatch(lines[i + 1])!.group(1);
      i += 4;
      continue;
    }
    if (module != null) body.add(lines[i]);
    i++;
  }
  flush();
  return entries;
}
