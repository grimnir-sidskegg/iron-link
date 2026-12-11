import 'package:flutter_test/flutter_test.dart';
import 'package:iron_link_flutter/src/ui/theme/app_theme.dart';
import 'package:material_ui/material_ui.dart';

void main() {
  test('every theme keeps 54% black modal barriers', () {
    for (final family in themeFamilies) {
      for (final theme in [family.dark, family.light]) {
        expect(theme.dialogTheme.barrierColor, Colors.black54);
        expect(theme.bottomSheetTheme.modalBarrierColor, Colors.black54);
      }
    }
  });

  testWidgets('dialog and bottom sheet barriers render 54% black', (
    tester,
  ) async {
    late BuildContext ctx;
    await tester.pumpWidget(
      MaterialApp(
        theme: buildAppTheme(),
        home: Builder(
          builder: (c) {
            ctx = c;
            return const SizedBox();
          },
        ),
      ),
    );

    Color? topBarrierColor() =>
        tester.widgetList<ModalBarrier>(find.byType(ModalBarrier)).last.color;

    showDialog<void>(context: ctx, builder: (_) => const Text('dialog'));
    await tester.pumpAndSettle();
    expect(topBarrierColor(), Colors.black54);
    Navigator.of(ctx).pop();
    await tester.pumpAndSettle();

    showModalBottomSheet<void>(
      context: ctx,
      builder: (_) => const Text('sheet'),
    );
    await tester.pumpAndSettle();
    expect(topBarrierColor(), Colors.black54);
  });
}
