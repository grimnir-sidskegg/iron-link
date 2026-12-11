// The menu-bar status item behind the Dart MacosTray backend. AppKit only (no
// FlutterMacOS import) so it builds and runs on its own; MainFlutterWindow
// bridges the `iron_link/tray` method channel to it.
//
// The menu arrives as the decoded channel model: a list of dictionaries, each
// either ["type": "separator"] or ["id", "label", "enabled", optional
// "checked", optional "submenu": [...]]. The icon arrives as straight-alpha
// RGBA bitmaps that become the representations of one NSImage of a given
// point size. It is a colour image (the status dot carries state), so it is
// never a template image.

import AppKit

final class TrayHost: NSObject {
  /// One straight (non-premultiplied) RGBA bitmap, rows top-down.
  struct IconRep {
    let pixels: Data
    let width: Int
    let height: Int
  }

  /// Called with the id of a clicked leaf item.
  var onClick: ((Int) -> Void)?

  private var statusItem: NSStatusItem?
  private(set) var menu = NSMenu()
  private(set) var image: NSImage?

  /// True while the status item is in the menu bar.
  var isShown: Bool { statusItem != nil }

  /// Adds the status item (idempotent), carrying the current icon and menu.
  func show() {
    guard statusItem == nil else { return }
    let item = NSStatusBar.system.statusItem(withLength: NSStatusItem.variableLength)
    item.button?.image = image
    item.button?.imagePosition = .imageOnly
    item.button?.toolTip = "iron-link"
    item.button?.setAccessibilityTitle("iron-link")
    item.menu = menu
    statusItem = item
  }

  /// Removes the status item (idempotent).
  func hide() {
    guard let item = statusItem else { return }
    NSStatusBar.system.removeStatusItem(item)
    statusItem = nil
  }

  /// Replaces the menu with one built from the decoded channel model.
  func setMenu(_ items: [Any]) {
    let built = NSMenu()
    TrayHost.fill(built, from: items, target: self)
    menu = built
    statusItem?.menu = built
  }

  /// Replaces the icon. Reps are straight RGBA; [pointSize] is the drawn size.
  func setIcon(reps: [IconRep], pointSize: CGFloat) {
    let size = NSSize(width: pointSize, height: pointSize)
    let img = NSImage(size: size)
    for rep in reps {
      guard let cg = TrayHost.cgImage(rep) else { continue }
      let bitmap = NSBitmapImageRep(cgImage: cg)
      bitmap.size = size  // pixels per point = scale factor of this rep
      img.addRepresentation(bitmap)
    }
    guard !img.representations.isEmpty else { return }
    img.isTemplate = false
    image = img
    statusItem?.button?.image = img
  }

  /// The status item's on-screen frame (nil while hidden or not yet placed).
  var buttonFrameOnScreen: NSRect? {
    guard let button = statusItem?.button, let window = button.window else { return nil }
    return window.convertToScreen(button.convert(button.bounds, to: nil))
  }

  @objc private func itemClicked(_ sender: NSMenuItem) {
    onClick?(sender.tag)
  }

  private static func fill(_ menu: NSMenu, from items: [Any], target: TrayHost) {
    menu.autoenablesItems = false  // the model's "enabled" is authoritative
    for case let entry as [String: Any] in items {
      if entry["type"] as? String == "separator" {
        menu.addItem(NSMenuItem.separator())
        continue
      }
      let label = entry["label"] as? String ?? ""
      let item = NSMenuItem(title: label, action: nil, keyEquivalent: "")
      item.tag = (entry["id"] as? NSNumber)?.intValue ?? 0
      item.isEnabled = (entry["enabled"] as? NSNumber)?.boolValue ?? true
      if let checked = entry["checked"] as? NSNumber {
        item.state = checked.boolValue ? .on : .off
      }
      if let children = entry["submenu"] as? [Any] {
        let sub = NSMenu(title: label)
        fill(sub, from: children, target: target)
        item.submenu = sub
      } else {
        item.target = target
        item.action = #selector(TrayHost.itemClicked(_:))
      }
      menu.addItem(item)
    }
  }

  /// CGImage from straight-alpha RGBA. CoreGraphics takes non-premultiplied
  /// alpha for an image (not for a bitmap context), so no conversion is needed.
  private static func cgImage(_ rep: IconRep) -> CGImage? {
    let w = rep.width, h = rep.height
    guard w > 0, h > 0, rep.pixels.count == w * h * 4,
      let provider = CGDataProvider(data: rep.pixels as CFData)
    else { return nil }
    return CGImage(
      width: w, height: h, bitsPerComponent: 8, bitsPerPixel: 32, bytesPerRow: w * 4,
      space: CGColorSpace(name: CGColorSpace.sRGB) ?? CGColorSpaceCreateDeviceRGB(),
      bitmapInfo: CGBitmapInfo(rawValue: CGImageAlphaInfo.last.rawValue),
      provider: provider, decode: nil, shouldInterpolate: true, intent: .defaultIntent)
  }
}
