import Cocoa
import FlutterMacOS

class MainFlutterWindow: NSWindow {
  /// The menu-bar status item, driven by the Dart MacosTray backend.
  let trayHost = TrayHost()
  private var trayChannel: FlutterMethodChannel?

  override func awakeFromNib() {
    let flutterViewController = FlutterViewController()
    let windowFrame = self.frame
    self.contentViewController = flutterViewController
    self.setFrame(windowFrame, display: true)

    RegisterGeneratedPlugins(registry: flutterViewController)
    registerTrayChannel(flutterViewController.engine.binaryMessenger)

    super.awakeFromNib()
  }

  // Must match the channel name in lib/src/platform/tray/macos_tray.dart.
  private func registerTrayChannel(_ messenger: FlutterBinaryMessenger) {
    let channel = FlutterMethodChannel(name: "iron_link/tray", binaryMessenger: messenger)
    trayChannel = channel
    trayHost.onClick = { [weak channel] id in
      channel?.invokeMethod("onMenuItem", arguments: ["id": id])
    }
    channel.setMethodCallHandler { [weak self] call, result in
      guard let tray = self?.trayHost else {
        result(nil)
        return
      }
      let args = call.arguments as? [String: Any] ?? [:]
      switch call.method {
      case "setMenu":
        tray.setMenu(args["items"] as? [Any] ?? [])
        result(nil)
      case "setIcon":
        let reps = (args["reps"] as? [Any] ?? []).compactMap { raw -> TrayHost.IconRep? in
          guard let rep = raw as? [String: Any],
            let pixels = rep["pixels"] as? FlutterStandardTypedData,
            let width = (rep["width"] as? NSNumber)?.intValue,
            let height = (rep["height"] as? NSNumber)?.intValue
          else { return nil }
          return TrayHost.IconRep(pixels: pixels.data, width: width, height: height)
        }
        let points = (args["pointSize"] as? NSNumber)?.doubleValue ?? 18
        tray.setIcon(reps: reps, pointSize: CGFloat(points))
        result(nil)
      case "show":
        tray.show()
        result(nil)
      case "hide":
        tray.hide()
        result(nil)
      default:
        result(FlutterMethodNotImplemented)
      }
    }
  }
}
