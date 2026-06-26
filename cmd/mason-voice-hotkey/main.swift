import Cocoa
import ApplicationServices

let logPath = "/tmp/mason-voice-hotkey.log"
let launcherLogPath = "/tmp/mason-voice-input-launcher.log"
let debugMode = CommandLine.arguments.contains("--debug") || ProcessInfo.processInfo.environment["MASON_VOICE_HOTKEY_DEBUG"] == "1"

func appendFile(_ path: String, _ line: String) {
    guard let data = line.data(using: .utf8) else { return }
    if FileManager.default.fileExists(atPath: path) {
        if let h = try? FileHandle(forWritingTo: URL(fileURLWithPath: path)) {
            do { try h.seekToEnd() } catch { }
            do { try h.write(contentsOf: data) } catch { }
            try? h.close()
        }
    } else {
        try? data.write(to: URL(fileURLWithPath: path))
    }
}

func log(_ s: String) {
    appendFile(logPath, "\(Date()) \(s)\n")
}

func debug(_ s: String) {
    if debugMode {
        log("DEBUG \(s)")
    }
}

final class HotkeyApp: NSObject, NSApplicationDelegate {
    var statusItem: NSStatusItem!
    var eventTap: CFMachPort?
    var runLoopSource: CFRunLoopSource?
    var lastFnTime = Date.distantPast
    var fnDownTime: Date? = nil
    var fnLongPressFired = false
    var fnLongPressWorkItem: DispatchWorkItem? = nil
    var recording = false
    var eventCount = 0
    var retryTimer: Timer?

    func applicationDidFinishLaunching(_ notification: Notification) {
        NSApp.setActivationPolicy(.accessory)
        setupMenu()
        requestAccessibilityIfNeeded()
        setupEventTap()
        setupRetryTimer()
        log("Mason Voice Hotkey started debug=\(debugMode) pid=\(getpid()) argv=\(CommandLine.arguments.joined(separator: " "))")
        debug("launcherLogPath=\(launcherLogPath)")
    }

    func setupMenu() {
        statusItem = NSStatusBar.system.statusItem(withLength: NSStatusItem.squareLength)
        statusItem.button?.title = debugMode ? "🎙D" : "🎙"
        let menu = NSMenu()
        menu.addItem(NSMenuItem(title: "长按/双击 fn 自动录音", action: #selector(recordNow), keyEquivalent: "r"))
        menu.addItem(NSMenuItem(title: debugMode ? "Debug 已开启" : "Debug 未开启", action: nil, keyEquivalent: ""))
        menu.addItem(NSMenuItem(title: "打开权限设置", action: #selector(openAccessibility), keyEquivalent: ","))
        menu.addItem(NSMenuItem.separator())
        menu.addItem(NSMenuItem(title: "退出", action: #selector(quit), keyEquivalent: "q"))
        statusItem.menu = menu
    }

    func requestAccessibilityIfNeeded() {
        let opts = [kAXTrustedCheckOptionPrompt.takeUnretainedValue() as String: true] as CFDictionary
        let trusted = AXIsProcessTrustedWithOptions(opts)
        log("accessibility trusted=\(trusted)")
    }

    func setupRetryTimer() {
        retryTimer = Timer.scheduledTimer(withTimeInterval: 2.0, repeats: true) { [weak self] _ in
            guard let self = self else { return }
            let trusted = AXIsProcessTrusted()
            debug("retry-check trusted=\(trusted) eventTap=\(self.eventTap != nil)")
            if self.eventTap == nil && trusted {
                log("accessibility became trusted; retry setupEventTap")
                self.setupEventTap()
            }
        }
    }

    func setupEventTap() {
        if eventTap != nil {
            debug("setupEventTap skipped: already exists")
            return
        }
        let mask = (1 << CGEventType.flagsChanged.rawValue)
        let refcon = UnsafeMutableRawPointer(Unmanaged.passUnretained(self).toOpaque())
        eventTap = CGEvent.tapCreate(tap: .cgSessionEventTap,
                                     place: .headInsertEventTap,
                                     options: .defaultTap,
                                     eventsOfInterest: CGEventMask(mask),
                                     callback: { proxy, type, event, refcon in
            guard let refcon = refcon else { return Unmanaged.passUnretained(event) }
            let app = Unmanaged<HotkeyApp>.fromOpaque(refcon).takeUnretainedValue()
            app.handle(event: event)
            return Unmanaged.passUnretained(event)
        }, userInfo: refcon)
        guard let eventTap = eventTap else {
            log("event tap create failed; trusted=\(AXIsProcessTrusted()) need accessibility permission")
            return
        }
        runLoopSource = CFMachPortCreateRunLoopSource(kCFAllocatorDefault, eventTap, 0)
        CFRunLoopAddSource(CFRunLoopGetCurrent(), runLoopSource, .commonModes)
        CGEvent.tapEnable(tap: eventTap, enable: true)
        log("event tap enabled")
    }

    func handle(event: CGEvent) {
        eventCount += 1
        let flags = event.flags
        let raw = flags.rawValue
        let hasFn = flags.contains(.maskSecondaryFn)
        debug("flagsChanged count=\(eventCount) raw=\(raw) hasFn=\(hasFn) recording=\(recording) longFired=\(fnLongPressFired)")
        // Fn / Globe is represented as secondaryFn on modern macOS.
        if hasFn {
            let now = Date()
            if fnDownTime == nil {
                fnDownTime = now
                fnLongPressFired = false
                let item = DispatchWorkItem { [weak self] in
                    guard let self = self else { return }
                    if self.fnDownTime != nil && !self.fnLongPressFired {
                        self.fnLongPressFired = true
                        log("fn long-press accepted threshold=0.45s")
                        self.recordNow()
                    }
                }
                fnLongPressWorkItem?.cancel()
                fnLongPressWorkItem = item
                DispatchQueue.main.asyncAfter(deadline: .now() + 0.45, execute: item)
            }

            let delta = now.timeIntervalSince(lastFnTime)
            lastFnTime = now
            log("fn flagsChanged down delta=\(delta)")
            if delta > 0.05 && delta < 0.55 {
                debug("double-fn accepted delta=\(delta)")
                fnLongPressFired = true
                fnLongPressWorkItem?.cancel()
                DispatchQueue.main.async { self.recordNow() }
            } else {
                debug("fn down observed delta=\(delta)")
            }
        } else {
            if let down = fnDownTime {
                let held = Date().timeIntervalSince(down)
                log("fn flagsChanged up held=\(held) longFired=\(fnLongPressFired)")
                if held < 0.45 && !fnLongPressFired {
                    fnLongPressWorkItem?.cancel()
                    debug("fn short press ignored held=\(held)")
                }
            }
            fnDownTime = nil
            fnLongPressFired = false
        }
    }

    @objc func recordNow() {
        if recording {
            log("record ignored: already recording")
            return
        }
        recording = true
        statusItem.button?.title = debugMode ? "●D" : "●"
        let command = "export PATH=/usr/local/bin:/opt/homebrew/bin:/usr/bin:/bin:/usr/sbin:/sbin; mason-voice-input listen-auto --once >> \(launcherLogPath) 2>&1"
        log("record start command=\(command)")
        let task = Process()
        task.executableURL = URL(fileURLWithPath: "/bin/zsh")
        task.arguments = ["-lc", command]
        task.terminationHandler = { task in
            DispatchQueue.main.async {
                self.recording = false
                self.statusItem.button?.title = debugMode ? "🎙D" : "🎙"
                log("record done status=\(task.terminationStatus) reason=\(task.terminationReason.rawValue)")
            }
        }
        do {
            try task.run()
            log("record launched pid=\(task.processIdentifier)")
        } catch {
            recording = false
            statusItem.button?.title = debugMode ? "🎙D" : "🎙"
            log("record launch failed: \(error)")
        }
    }

    @objc func openAccessibility() {
        NSWorkspace.shared.open(URL(string: "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility")!)
    }

    @objc func quit() { NSApp.terminate(nil) }
}

let app = NSApplication.shared
let delegate = HotkeyApp()
app.delegate = delegate
app.run()
