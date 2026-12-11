// Renders every icon salt.md ships from ONE source, build/AppIcon.icon, and
// the picture behind the window the disk image opens.
//
//   cd desktop && swift scripts/icons.swift
//
// Needs a Mac with Xcode 26 or newer: Icon Composer's renderer (ictool) and
// actool are the only programs that read the .icon format. Everything this
// writes is committed, so building the app needs neither.
//
//   build/Assets.car            macOS 26 and newer: the live icon, in light,
//                               dark, tinted and clear. Older macOS reads the
//                               flat images actool puts in the same file.
//   build/icon.icns             what CFBundleIconFile names, and the icon of
//                               the mounted disk image
//   build/icon.png              1024 px, the icon as Finder draws it
//   build/icon.ico              Windows
//   build/icons/<n>x<n>.png     Linux
//   ../web/public/apple-touch-icon.png, icon-192.png, icon-512.png,
//   icon-maskable-512.png       the installed web app (iPhone, Android, desktop)
//   build/background.tiff       the disk image's window, at 1x and 2x
//
// The tile is black in light mode and dark mode alike, as the TV app's is: a
// light tile with fine lines on it looked washed out beside Apple's icons in a
// light Dock. Every platform gets the same picture.
//
// Edit the drawing in build/AppIcon.icon/Assets/mark.svg or open the .icon in
// Icon Composer, then run this again. actool stamps every Assets.car it
// writes, so that file differs after each run even when nothing changed: commit
// it with a change to the icon, not on its own.

import AppKit
import CoreImage
import Foundation
import UniformTypeIdentifiers

let desktop = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
let build = desktop.appendingPathComponent("build")
let source = build.appendingPathComponent("AppIcon.icon")
let webPublic = desktop.deletingLastPathComponent().appendingPathComponent("web/public")
let fm = FileManager.default

let tmp = fm.temporaryDirectory.appendingPathComponent("salt-icons-\(UUID().uuidString)")
try! fm.createDirectory(at: tmp, withIntermediateDirectories: true)
defer { try? fm.removeItem(at: tmp) }

func fail(_ message: String) -> Never {
    FileHandle.standardError.write(("\n  " + message + "\n\n").data(using: .utf8)!)
    try? fm.removeItem(at: tmp)
    exit(1)
}

@discardableResult
func run(_ tool: String, _ args: [String]) -> String {
    let p = Process()
    p.executableURL = URL(fileURLWithPath: tool)
    p.arguments = args
    let out = Pipe(), err = Pipe()
    p.standardOutput = out
    p.standardError = err
    do { try p.run() } catch { fail("cannot start \(tool): \(error)") }
    let stdout = String(decoding: out.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
    let stderr = String(decoding: err.fileHandleForReading.readDataToEndOfFile(), as: UTF8.self)
    p.waitUntilExit()
    if p.terminationStatus != 0 { fail("\(tool) \(args.joined(separator: " ")) failed:\n\(stderr)\(stdout)") }
    return stdout
}

// ---- the tools ---------------------------------------------------------------

guard fm.fileExists(atPath: source.appendingPathComponent("icon.json").path) else {
    fail("no icon source at \(source.path)")
}
let developer = run("/usr/bin/xcode-select", ["-p"]).trimmingCharacters(in: .whitespacesAndNewlines)
let ictool = URL(fileURLWithPath: developer).deletingLastPathComponent()
    .appendingPathComponent("Applications/Icon Composer.app/Contents/Executables/ictool").path
guard fm.isExecutableFile(atPath: ictool) else {
    fail("Icon Composer's renderer is missing (\(ictool)). This needs Xcode 26 or newer.")
}

// ---- images ------------------------------------------------------------------

let sRGB = CGColorSpace(name: CGColorSpace.sRGB)!

func load(_ url: URL) -> CGImage {
    guard let src = CGImageSourceCreateWithURL(url as CFURL, nil),
          let img = CGImageSourceCreateImageAtIndex(src, 0, nil) else { fail("cannot read \(url.path)") }
    return img
}

func pngData(_ img: CGImage) -> Data {
    let data = NSMutableData()
    let dest = CGImageDestinationCreateWithData(data, UTType.png.identifier as CFString, 1, nil)!
    CGImageDestinationAddImage(dest, img, nil)
    guard CGImageDestinationFinalize(dest) else { fail("cannot encode a PNG") }
    return data as Data
}

func write(_ data: Data, _ url: URL) {
    try! fm.createDirectory(at: url.deletingLastPathComponent(), withIntermediateDirectories: true)
    try! data.write(to: url)
}

// 8-bit sRGB with alpha: what every consumer of these files expects. The
// renderer works in 16 bit and a wide gamut; drawing into this converts.
func canvas(_ size: Int, _ draw: (CGContext) -> Void) -> CGImage {
    let ctx = CGContext(data: nil, width: size, height: size, bitsPerComponent: 8, bytesPerRow: 0,
                        space: sRGB, bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)!
    ctx.interpolationQuality = .high
    draw(ctx)
    return ctx.makeImage()!
}

// Icon Composer's own renderer, so every file shows the same glass, light and
// edges the system draws. Rendered at the size it is used at rather than scaled
// down from 1024: the renderer is what keeps the small sizes sharp.
func render(_ icon: URL = source, platform: String, rendition: String = "Default", size: Int) -> CGImage {
    let out = tmp.appendingPathComponent("render-\(UUID().uuidString).png")
    run(ictool, [icon.path, "--export-image", "--output-file", out.path,
                 "--platform", platform, "--rendition", rendition,
                 "--width", "\(size)", "--height", "\(size)", "--scale", "1"])
    return load(out)
}

// A copy of the source with the drawing scaled, for renders that crop.
func scaledSource(_ scale: Double) -> URL {
    let copy = tmp.appendingPathComponent("scaled-\(UUID().uuidString).icon")
    try! fm.copyItem(at: source, to: copy)
    let jsonURL = copy.appendingPathComponent("icon.json")
    var json = try! JSONSerialization.jsonObject(with: Data(contentsOf: jsonURL)) as! [String: Any]
    var groups = json["groups"] as! [[String: Any]]
    for g in groups.indices {
        var layers = groups[g]["layers"] as! [[String: Any]]
        for l in layers.indices {
            var position = layers[l]["position"] as? [String: Any] ?? ["translation-in-points": [0, 0]]
            position["scale"] = ((position["scale"] as? Double) ?? 1) * scale
            layers[l]["position"] = position
        }
        groups[g]["layers"] = layers
    }
    json["groups"] = groups
    try! JSONSerialization.data(withJSONObject: json, options: [.prettyPrinted]).write(to: jsonURL)
    return copy
}

// The icon as macOS draws it in Finder: Apple's grid puts the 824 px shape in a
// 1024 px field with a soft shadow under it. Drawn edge to edge, an icon looks
// bigger than everything beside it in the Dock.
var macCache: [Int: CGImage] = [:]
func macIcon(_ size: Int) -> CGImage {
    if let hit = macCache[size] { return hit }
    var inner = Int((Double(size) * 824 / 1024).rounded())
    if (size - inner) % 2 != 0 { inner += 1 }  // whole-pixel margins stay sharp
    let shape = render(platform: "macOS", size: inner)
    let img = canvas(size) { ctx in
        let s = CGFloat(size) / 1024
        let o = CGFloat(size - inner) / 2
        ctx.setShadow(offset: CGSize(width: 0, height: -6 * s), blur: 18 * s, color: CGColor(gray: 0, alpha: 0.35))
        ctx.draw(shape, in: CGRect(x: o, y: o, width: CGFloat(inner), height: CGFloat(inner)))
    }
    macCache[size] = img
    return img
}

// Windows, Linux and a web app installed on a desktop show an icon as it is,
// with no shape of their own: the rounded tile with a little air, no shadow.
let flatMargin = 0.05
func flatIcon(_ size: Int) -> CGImage {
    var inner = max(1, Int((Double(size) * (1 - 2 * flatMargin)).rounded()))
    if (size - inner) % 2 != 0 { inner += 1 }
    let shape = render(platform: "macOS", size: inner)
    return canvas(size) { ctx in
        let o = CGFloat(size - inner) / 2
        ctx.draw(shape, in: CGRect(x: o, y: o, width: CGFloat(inner), height: CGFloat(inner)))
    }
}

// iOS and Android cut the shape themselves, so they get a square: opaque and
// edge to edge. A file with its own rounded corners is rounded twice and shows
// a pale halo, and iOS fills transparency with black on some versions and white
// on others. The render is made larger and cropped to its middle, which keeps
// the tile's own light and drops the rounded edge; the drawing is scaled down
// by the same factor so it keeps its size on the tile.
let keep = 0.78  // the crop stays clear of the rounded corners
func fullBleed(_ size: Int, drawing: Double = 1) -> CGImage {
    var big = Int((Double(size) / keep).rounded())
    if (big - size) % 2 != 0 { big += 1 }
    let img = render(scaledSource(Double(size) / Double(big) * drawing), platform: "iOS", size: big)
    let o = (big - size) / 2
    let crop = img.cropping(to: CGRect(x: o, y: o, width: size, height: size))!
    return canvas(size) { ctx in ctx.draw(crop, in: CGRect(x: 0, y: 0, width: size, height: size)) }
}

// A Windows .ico: a directory of PNGs. Every Windows since Vista reads PNG
// entries; electron-builder insists on the 256 px one.
func ico(_ sizes: [Int]) -> Data {
    let images = sizes.map { ($0, pngData(flatIcon($0))) }
    var d = Data()
    func u16(_ v: Int) { d.append(contentsOf: [UInt8(v & 0xff), UInt8(v >> 8 & 0xff)]) }
    func u32(_ v: Int) { u16(v & 0xffff); u16(v >> 16 & 0xffff) }
    u16(0); u16(1); u16(images.count)
    var offset = 6 + 16 * images.count
    for (size, data) in images {
        d.append(UInt8(size >= 256 ? 0 : size))  // 0 means 256
        d.append(UInt8(size >= 256 ? 0 : size))
        d.append(0); d.append(0)
        u16(1); u16(32)
        u32(data.count); u32(offset)
        offset += data.count
    }
    for (_, data) in images { d.append(data) }
    return d
}

// ---- macOS -------------------------------------------------------------------

print("  macOS")
let car = tmp.appendingPathComponent("car")
try! fm.createDirectory(at: car, withIntermediateDirectories: true)
run("/usr/bin/xcrun", ["actool", source.path, "--compile", car.path,
                       "--output-format", "human-readable-text", "--errors", "--warnings",
                       "--output-partial-info-plist", tmp.appendingPathComponent("partial.plist").path,
                       "--app-icon", "AppIcon", "--include-all-app-icons",
                       "--enable-on-demand-resources", "NO", "--development-region", "en",
                       "--target-device", "mac", "--minimum-deployment-target", "11.0",
                       "--platform", "macosx"])
let carOut = build.appendingPathComponent("Assets.car")
try? fm.removeItem(at: carOut)
try! fm.copyItem(at: car.appendingPathComponent("Assets.car"), to: carOut)
print("    build/Assets.car")

let iconset = tmp.appendingPathComponent("icon.iconset")
for (name, px) in [("16x16", 16), ("16x16@2x", 32), ("32x32", 32), ("32x32@2x", 64),
                   ("128x128", 128), ("128x128@2x", 256), ("256x256", 256), ("256x256@2x", 512),
                   ("512x512", 512), ("512x512@2x", 1024)] {
    write(pngData(macIcon(px)), iconset.appendingPathComponent("icon_\(name).png"))
}
run("/usr/bin/iconutil", ["-c", "icns", iconset.path, "-o", build.appendingPathComponent("icon.icns").path])
print("    build/icon.icns")
write(pngData(macIcon(1024)), build.appendingPathComponent("icon.png"))
print("    build/icon.png")

// ---- Windows -----------------------------------------------------------------

print("  Windows")
write(ico([16, 20, 24, 32, 40, 48, 64, 96, 128, 256]), build.appendingPathComponent("icon.ico"))
print("    build/icon.ico")

// ---- Linux -------------------------------------------------------------------

print("  Linux")
for n in [16, 24, 32, 48, 64, 128, 256, 512, 1024] {
    write(pngData(flatIcon(n)), build.appendingPathComponent("icons/\(n)x\(n).png"))
}
print("    build/icons/16x16.png … 1024x1024.png")

// ---- the web app ---------------------------------------------------------------

print("  web app")
// The home-screen icon. iOS reads the apple-touch-icon link, not the manifest.
// Since iOS 26 the home screen redraws it dark, tinted and clear. In the iOS
// 26 simulator (December 2026) a dark tile needed no adapting in dark mode and
// read in all four looks beside Apple's own icons.
write(pngData(fullBleed(180)), webPublic.appendingPathComponent("apple-touch-icon.png"))
// Android crops a maskable icon to a circle and keeps the middle 80 %: the
// drawing shrinks to fit inside it and the tile runs to the edge.
write(pngData(fullBleed(512, drawing: 0.8)), webPublic.appendingPathComponent("icon-maskable-512.png"))
// "any": what a desktop browser installs, shown exactly as it is.
write(pngData(flatIcon(192)), webPublic.appendingPathComponent("icon-192.png"))
write(pngData(flatIcon(512)), webPublic.appendingPathComponent("icon-512.png"))
print("    web/public/apple-touch-icon.png, icon-192.png, icon-512.png, icon-maskable-512.png")

// ---- the disk image -----------------------------------------------------------
//
// The window Finder opens when the .dmg is mounted: the app on the left, the
// Applications folder on the right, an arrow between them. A dark room lit by
// the brand's rainbow from a strip on the horizon, like the website; the app
// stands in front of it.
//
// The floor is grey on purpose. Finder writes the two labels under the icons
// itself, black when the Mac is in light mode and white in dark mode, and has
// no setting for their colour. Dark behind them loses the black, light loses
// the white. A mid grey is the one tone both read on (4.5:1 each way), so the
// labels stand on a lit floor; the check at the end holds the picture to that.
//
// Where the icons sit comes from the dmg block in package.json: the picture
// and the layout cannot drift apart.

print("  disk image")
let package = try! JSONSerialization.jsonObject(with: Data(contentsOf: desktop.appendingPathComponent("package.json"))) as! [String: Any]
let dmg = (package["build"] as! [String: Any])["dmg"] as! [String: Any]
let window = dmg["window"] as! [String: NSNumber]
let W = CGFloat(window["width"]!.doubleValue), H = CGFloat(window["height"]!.doubleValue)
let iconBox = CGFloat((dmg["iconSize"] as! NSNumber).doubleValue)
let spots = (dmg["contents"] as! [[String: Any]]).map {
    CGPoint(x: ($0["x"] as! NSNumber).doubleValue, y: ($0["y"] as! NSNumber).doubleValue)
}.sorted { $0.x < $1.x }
guard spots.count == 2, spots[0].y == spots[1].y else { fail("the dmg block should place two icons side by side") }
let row = spots[0].y
// The horizon sits just under the icons' drawn shapes, so they stand on it,
// and above the labels, so those are on the floor.
let horizon = row + iconBox / 2 - 4

func color(_ hex: Int, _ alpha: CGFloat = 1) -> CGColor {
    CGColor(srgbRed: CGFloat(hex >> 16 & 0xff) / 255, green: CGFloat(hex >> 8 & 0xff) / 255,
            blue: CGFloat(hex & 0xff) / 255, alpha: alpha)
}
func ramp(_ colors: [CGColor], _ locations: [CGFloat]) -> CGGradient {
    CGGradient(colorsSpace: sRGB, colors: colors as CFArray, locations: locations)!
}
// The brand rainbow, the website's colours, run from violet to red: the way
// the spectrum on the icon runs, so the strip and the arrow flow with the app
// that stands in front of them. `weights` dims single colours: yellow and
// green at low strength on black turn olive, so the wide glow keeps them low.
let brand: [(Int, CGFloat)] = [(0x9333ea, 0), (0x3b82f6, 0.20), (0x22c55e, 0.38),
                               (0xffd12d, 0.55), (0xff8a2d, 0.75), (0xff2d60, 1)]
func rainbow(_ alpha: CGFloat = 1, weights: [CGFloat] = [1, 1, 1, 1, 1, 1]) -> CGGradient {
    ramp(brand.enumerated().map { color($1.0, alpha * weights[$0]) }, brand.map(\.1))
}
// The rainbow across `rect`, fading out at both ends.
func band(_ c: CGContext, _ rect: CGRect, alpha: CGFloat = 1, weights: [CGFloat] = [1, 1, 1, 1, 1, 1], fade: CGFloat = 110) {
    c.beginTransparencyLayer(auxiliaryInfo: nil)
    c.saveGState()
    c.clip(to: rect)
    c.drawLinearGradient(rainbow(alpha, weights: weights), start: CGPoint(x: rect.minX, y: 0), end: CGPoint(x: rect.maxX, y: 0), options: [])
    c.setBlendMode(.destinationOut)
    c.drawLinearGradient(ramp([color(0), color(0, 0)], [0, 1]), start: CGPoint(x: rect.minX, y: 0),
                         end: CGPoint(x: rect.minX + fade, y: 0), options: [])
    c.drawLinearGradient(ramp([color(0, 0), color(0)], [0, 1]), start: CGPoint(x: rect.maxX - fade, y: 0),
                         end: CGPoint(x: rect.maxX, y: 0), options: [])
    c.restoreGState()
    c.endTransparencyLayer()
}

let coreImage = CIContext(options: [.workingColorSpace: sRGB, .outputColorSpace: sRGB])

func backdrop(scale s: CGFloat) -> CGImage {
    let w = Int(W * s), h = Int(H * s)
    // Draws in points with the origin top left, the way package.json counts.
    func surface() -> CGContext {
        let c = CGContext(data: nil, width: w, height: h, bitsPerComponent: 8, bytesPerRow: 0, space: sRGB,
                          bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)!
        c.translateBy(x: 0, y: CGFloat(h))
        c.scaleBy(x: s, y: -s)
        return c
    }
    // Light: drawn on its own, blurred, then added to what is there.
    func light(_ c: CGContext, blur: CGFloat, clip: CGRect, _ draw: (CGContext) -> Void) {
        let l = surface()
        draw(l)
        let blurred = CIImage(cgImage: l.makeImage()!).clampedToExtent()
            .applyingFilter("CIGaussianBlur", parameters: [kCIInputRadiusKey: blur * s])
        let img = coreImage.createCGImage(blurred, from: CGRect(x: 0, y: 0, width: w, height: h), format: .RGBA8, colorSpace: sRGB)!
        c.saveGState()
        c.clip(to: clip)
        c.setBlendMode(.plusLighter)
        c.translateBy(x: 0, y: H)
        c.scaleBy(x: 1, y: -1)
        c.draw(img, in: CGRect(x: 0, y: 0, width: W, height: H))
        c.restoreGState()
    }
    let c = surface()
    let wall = CGRect(x: 0, y: 0, width: W, height: horizon)
    let floor = CGRect(x: 0, y: horizon, width: W, height: H - horizon)

    // The wall: near black, darker still towards the top corners.
    c.drawLinearGradient(ramp([color(0x0b0b0e), color(0x1d1d23)], [0, 1]), start: .zero, end: CGPoint(x: 0, y: horizon), options: [])
    c.saveGState()
    c.clip(to: wall)
    c.translateBy(x: W / 2, y: horizon)
    c.scaleBy(x: 1, y: 0.62)
    c.drawRadialGradient(ramp([color(0, 0), color(0, 0), color(0, 0.55)], [0, 0.55, 1]), startCenter: .zero, startRadius: 0,
                         endCenter: .zero, endRadius: W * 0.66, options: [.drawsAfterEndLocation])
    c.restoreGState()
    // Coloured light rising from the horizon: a wide haze and a tight glow.
    light(c, blur: 44, clip: wall) {
        band($0, CGRect(x: 30, y: horizon - 60, width: W - 60, height: 60), alpha: 0.5, weights: [1, 0.85, 0.3, 0.3, 0.85, 1], fade: 160)
    }
    light(c, blur: 9, clip: wall) { band($0, CGRect(x: 40, y: horizon - 10, width: W - 80, height: 10), alpha: 0.38) }

    // The floor: a pool of light, level mid grey wherever a label can be.
    c.saveGState()
    c.clip(to: floor)
    c.translateBy(x: W / 2, y: horizon - 10)
    c.scaleBy(x: 1, y: 150 / (W * 0.8))
    c.drawRadialGradient(ramp([0x767678, 0x767678, 0x727275, 0x68686c, 0x5a5a5f, 0x4a4a4f, 0x3c3c41].map { color($0) },
                              [0, 0.47, 0.6, 0.7, 0.8, 0.9, 1]),
                         startCenter: .zero, startRadius: 0, endCenter: .zero, endRadius: W * 0.8, options: [.drawsAfterEndLocation])
    c.restoreGState()
    // A little of the strip's light lands on the floor right below it, and
    // stops short of the labels.
    let underStrip = CGRect(x: 0, y: 0, width: W, height: horizon + 4)
    light(c, blur: 4, clip: CGRect(x: 0, y: horizon, width: W, height: 4)) {
        band($0, CGRect(x: 40, y: horizon, width: W - 80, height: 4), alpha: 0.35)
    }

    // The strip itself: a hairline with a glow.
    light(c, blur: 2.5, clip: underStrip) { band($0, CGRect(x: 40, y: horizon - 1.5, width: W - 80, height: 3)) }
    band(c, CGRect(x: 40, y: horizon - 0.5, width: W - 80, height: 1))

    // The arrow, from the app to the folder.
    let from = spots[0].x + iconBox / 2 + 20, to = spots[1].x - iconBox / 2 - 20
    let arrow = CGMutablePath()
    arrow.move(to: CGPoint(x: from, y: row))
    arrow.addLine(to: CGPoint(x: to, y: row))
    arrow.move(to: CGPoint(x: to - 9, y: row - 8))
    arrow.addLine(to: CGPoint(x: to, y: row))
    arrow.addLine(to: CGPoint(x: to - 9, y: row + 8))
    c.saveGState()
    c.addPath(arrow.copy(strokingWithWidth: 2, lineCap: .round, lineJoin: .round, miterLimit: 4))
    c.clip()
    c.drawLinearGradient(rainbow(), start: CGPoint(x: from, y: 0), end: CGPoint(x: to, y: 0), options: [])
    c.restoreGState()
    return c.makeImage()!
}

let backdrop1x = backdrop(scale: 1)
let picture1x = tmp.appendingPathComponent("background.png"), picture2x = tmp.appendingPathComponent("background@2x.png")
write(pngData(backdrop1x), picture1x)
write(pngData(backdrop(scale: 2)), picture2x)
run("/usr/bin/tiffutil", ["-cathidpicheck", picture1x.path, picture2x.path, "-out", build.appendingPathComponent("background.tiff").path])
print("    build/background.tiff")

// The labels: worst pixel under each, against Finder's black and white text.
func luminance(_ v: UInt8) -> Double {
    let c = Double(v) / 255
    return c <= 0.04045 ? c / 12.92 : pow((c + 0.055) / 1.055, 2.4)
}
let probe = CGContext(data: nil, width: Int(W), height: Int(H), bitsPerComponent: 8, bytesPerRow: Int(W) * 4, space: sRGB,
                      bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue)!
probe.draw(backdrop1x, in: CGRect(x: 0, y: 0, width: W, height: H))
let bytes = probe.data!.assumingMemoryBound(to: UInt8.self)
var darkest = 1.0, lightest = 0.0
for spot in spots {
    for y in Int(row + iconBox / 2 + 2)..<Int(row + iconBox / 2 + 20) {
        for x in Int(spot.x - 46)..<Int(spot.x + 46) {
            let i = y * Int(W) * 4 + x * 4  // the bitmap's first row is the top
            let L = 0.2126 * luminance(bytes[i]) + 0.7152 * luminance(bytes[i + 1]) + 0.0722 * luminance(bytes[i + 2])
            darkest = min(darkest, L)
            lightest = max(lightest, L)
        }
    }
}
let onBlack = (darkest + 0.05) / 0.05, onWhite = 1.05 / (lightest + 0.05)
print(String(format: "    labels: black text %.1f:1, white text %.1f:1", onBlack, onWhite))
if min(onBlack, onWhite) < 4.5 { fail("a label would be hard to read: keep the floor under the labels mid grey") }
print("\n  done")
