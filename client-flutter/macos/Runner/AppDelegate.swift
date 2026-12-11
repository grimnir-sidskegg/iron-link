import Cocoa
import FlutterMacOS

@main
class AppDelegate: FlutterAppDelegate {
  private var trayShown: Bool {
    (mainFlutterWindow as? MainFlutterWindow)?.trayHost.isShown ?? false
  }

  // With the status item up, a closed (hidden) window leaves the app running
  // in the menu bar; without it, closing the window still quits, so the user
  // is never left with no way back in.
  override func applicationShouldTerminateAfterLastWindowClosed(_ sender: NSApplication) -> Bool {
    return !trayShown
  }

  // Clicking the Dock icon brings back a window hidden to the menu bar.
  override func applicationShouldHandleReopen(_ sender: NSApplication, hasVisibleWindows flag: Bool)
    -> Bool
  {
    if !flag, let window = mainFlutterWindow {
      window.makeKeyAndOrderFront(nil)
      NSApp.activate(ignoringOtherApps: true)
    }
    return true
  }

  override func applicationSupportsSecureRestorableState(_ app: NSApplication) -> Bool {
    return true
  }
}
