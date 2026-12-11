/// Widget tests for [DiagnosisDialog]: the window must appear the instant the
/// action is taken — driven by the in-flight `diagnose` future — so a node
/// that runs its stages out to a timeout no longer leaves the screen blank
/// until the whole probe returns. The verdict renders as the shared ladder,
/// and "Open in Doctor" hands off to the Doctor tab.
library;

import 'dart:async';

import 'package:material_ui/material_ui.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/ipc/client.dart';
import 'package:iron_link_flutter/src/ui/dialogs.dart';
import 'package:iron_link_flutter/src/ui/node_ladder.dart';
import 'package:iron_link_flutter/src/wire/wire.dart';

Widget _host(Future<DiagnosisInfo> pending, {VoidCallback? onOpen}) =>
    MaterialApp(
      home: Scaffold(
        body: DiagnosisDialog(
          node: 'tokyo',
          pending: pending,
          onOpenInDoctor: onOpen,
        ),
      ),
    );

void main() {
  testWidgets('shows a spinner immediately while the probe is in flight', (
    tester,
  ) async {
    final probe = Completer<DiagnosisInfo>();
    await tester.pumpWidget(_host(probe.future));

    // Window is already on screen — before the daemon has answered.
    expect(find.text('Diagnosing tokyo'), findsOneWidget);
    expect(find.byType(CircularProgressIndicator), findsOneWidget);
    expect(find.text('Close'), findsOneWidget);
    expect(find.text('Open in Doctor'), findsNothing); // no hand-off given

    // Verdict lands → the spinner is replaced by the staged report.
    probe.complete(
      const DiagnosisInfo(
        node: 'tokyo',
        ok: false,
        failedStage: 'proxy',
        stages: [
          StageInfo(stage: 'tcp', ok: true, durationMs: 12),
          StageInfo(
            stage: 'proxy',
            ok: false,
            durationMs: 5000,
            error: 'timeout',
          ),
        ],
      ),
    );
    await tester.pumpAndSettle();

    expect(find.byType(CircularProgressIndicator), findsNothing);
    expect(find.text('Diagnosis: tokyo'), findsOneWidget);
    expect(find.byType(NodeLadder), findsOneWidget);
    expect(find.text('Failed at Proxy'), findsOneWidget);
    expect(find.text('5000 ms'), findsOneWidget);
    expect(find.text('timeout'), findsOneWidget);
  });

  testWidgets('renders the daemon error inside the same window', (
    tester,
  ) async {
    final probe = Completer<DiagnosisInfo>();
    await tester.pumpWidget(_host(probe.future));
    expect(find.byType(CircularProgressIndicator), findsOneWidget);

    probe.completeError(const DaemonError('no such node'));
    await tester.pumpAndSettle();

    expect(find.byType(CircularProgressIndicator), findsNothing);
    expect(find.text('Diagnosis: tokyo'), findsOneWidget);
    expect(find.text('no such node'), findsOneWidget);
  });

  testWidgets('Open in Doctor closes the dialog and hands off', (tester) async {
    var opened = 0;
    await tester.pumpWidget(
      MaterialApp(
        home: Builder(
          builder: (context) => Scaffold(
            body: TextButton(
              onPressed: () => showDialog<void>(
                context: context,
                builder: (_) => DiagnosisDialog(
                  node: 'tokyo',
                  pending: Future.value(
                    const DiagnosisInfo(node: 'tokyo', ok: true),
                  ),
                  onOpenInDoctor: () => opened++,
                ),
              ),
              child: const Text('open'),
            ),
          ),
        ),
      ),
    );
    await tester.tap(find.text('open'));
    await tester.pumpAndSettle();
    expect(find.byType(DiagnosisDialog), findsOneWidget);

    await tester.tap(find.text('Open in Doctor'));
    await tester.pumpAndSettle();
    expect(opened, 1);
    expect(find.byType(DiagnosisDialog), findsNothing);
  });
}
