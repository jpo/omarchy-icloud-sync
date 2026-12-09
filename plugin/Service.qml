import QtQuick
import Quickshell
import Quickshell.Io
import "Model.js" as Model

Item {
  id: root

  property var settings: ({})
  property bool panelOpen: false
  property var catalog: null

  property bool installed: false
  property string cliVersion: ""
  property string pluginVersion: ""
  property bool configured: false
  property string appleId: ""
  property string localDir: ""
  property bool sessionPresent: false
  property string serviceState: "not-installed"
  property var authAgeDays: null
  property var authDaysRemaining: null
  property bool authExpiringSoon: false
  property int trackedFiles: 0
  property int trackedFolders: 0

  property string liveState: ""
  property string livePhase: ""
  property string liveProgress: ""
  property var lastRun: null
  property var files: []
  property var logs: []

  property int _desired: -1
  readonly property bool running: serviceState === "active"
  readonly property bool serviceNotInstalled: serviceState === "not-installed"
  readonly property bool cliOutdated: hasLoaded && installed && pluginVersion !== "" && Model.isCliOutdated(cliVersion, pluginVersion)
  readonly property bool active: _desired === -1 ? running : (_desired === 1)
  readonly property bool busy: statusProcess.running || logsProcess.running || controlProcess.running
  readonly property string overallState: Model.deriveOverallState({
    installed: installed,
    configured: configured,
    liveState: liveState,
    lastRunStatus: lastRun ? lastRun.status : "",
    sessionPresent: sessionPresent,
    serviceState: serviceState,
    active: active
  })
  readonly property bool syncing: overallState === "syncing"
  readonly property bool authRequired: overallState === "auth_required"
  readonly property bool hasAlert: overallState === "auth_required" || overallState === "error" || (configured && authExpiringSoon)

  property string actionStatus: ""
  property string lastError: ""
  property bool hasLoaded: false

  readonly property int refreshIntervalSec: intSetting("refreshIntervalSec", 60, 0, 3600)
  readonly property int logLines: intSetting("logLines", 30, 10, 100)

  readonly property string stateHome: {
    var xdg = Quickshell.env("XDG_STATE_HOME")
    if (xdg && xdg !== "") return xdg
    return (Quickshell.env("HOME") || "") + "/.local/state"
  }
  readonly property string statusFilePath: stateHome + "/icloud-sync/status.json"
  readonly property string _statusProbeScript:
    'bin=""; if [ -n "${HOME:-}" ] && [ -f "$HOME/.local/bin/icloud-sync" ] && [ -x "$HOME/.local/bin/icloud-sync" ]; then bin="$HOME/.local/bin/icloud-sync"; else bin="$(command -v icloud-sync 2>/dev/null || true)"; fi; [ -n "$bin" ] || exit 127; printf "%s\\n" "$bin"; exec "$bin" status --json --limit 25'
  property string cliBinary: "icloud-sync"
  property bool _versionProbed: false

  property string _statusOutput: ""
  property string _statusError: ""
  property string _versionOutput: ""
  property string _logsOutput: ""
  property string _logsError: ""
  property string _controlOutput: ""
  property string _controlError: ""
  property bool _refreshPending: false

  function tr(key, fallback) {
    if (catalog && typeof catalog.t === "function") return catalog.t(key)
    return fallback !== undefined ? fallback : key
  }

  function setting(name, fallback) {
    var value = settings ? settings[name] : undefined
    return value === undefined || value === null ? fallback : value
  }

  function intSetting(name, fallback, min, max) {
    var n = parseInt(String(setting(name, fallback)), 10)
    if (!isFinite(n)) n = fallback
    if (n < min) n = min
    if (n > max) n = max
    return n
  }

  function refresh(includeLogs) {
    if (statusProcess.running) {
      _refreshPending = true
      return
    }
    _refreshPending = false
    _statusOutput = ""
    _statusError = ""
    // Run via sh so missing binaries exit cleanly with 127 (firing onExited)
    // instead of failing at QProcess spawn time, and check ~/.local/bin first
    // to match bootstrap.sh's install path.
    statusProcess.command = ["sh", "-c", _statusProbeScript]
    statusProcess.running = true
    if (includeLogs === true || panelOpen) {
      refreshLogs()
    }
  }

  function refreshLogs() {
    if (!hasLoaded || !installed || logsProcess.running) return
    _logsOutput = ""
    _logsError = ""
    logsProcess.command = [cliBinary, "service", "logs", "--json", "-n", String(logLines)]
    logsProcess.running = true
  }

  function applyLiveFile(raw) {
    var live = Model.parseLiveStatus(raw)
    if (!live) return
    var prevState = liveState
    liveState = live.syncState
    livePhase = live.phase
    liveProgress = live.progress
    if (live.trackedFiles > 0 || live.trackedFolders > 0) {
      trackedFiles = live.trackedFiles
      trackedFolders = live.trackedFolders
    }
    if (live.lastRun) lastRun = live.lastRun
    if (live.lastError !== "") lastError = live.lastError
    else if (live.syncState === "idle" || live.syncState === "syncing") lastError = ""
    // Refresh full JSON snapshot whenever a sync starts or finishes so file list and logs stay current.
    if (prevState !== liveState || liveState === "idle" || liveState === "error" || liveState === "auth_required") {
      reactiveRefreshTimer.restart()
    }
  }

  function applyStatus(raw) {
    var parsed = Model.parseStatus(raw)
    if (!parsed.ok) {
      lastError = tr("status.parseFailed", "Failed to parse icloud-sync status")
      return
    }
    installed = true
    hasLoaded = true
    if (parsed.cliVersion && parsed.cliVersion !== "") {
      cliVersion = parsed.cliVersion
      _versionProbed = true
    } else if (!_versionProbed && !versionProcess.running) {
      // Older CLI releases (e.g. v0.3.2 / v0.4.0) omit `version` from `status --json`;
      // fall back once to `icloud-sync version` so matching versions are never flagged outdated.
      _versionProbed = true
      _versionOutput = ""
      versionProcess.command = [cliBinary, "version"]
      versionProcess.running = true
    }
    configured = parsed.configured
    appleId = parsed.appleId
    localDir = parsed.localDir
    sessionPresent = parsed.sessionPresent
    serviceState = parsed.serviceState
    if (_desired !== -1 && running === (_desired === 1)) _desired = -1
    authAgeDays = parsed.authAgeDays
    authDaysRemaining = parsed.authDaysRemaining
    authExpiringSoon = parsed.authExpiringSoon
    trackedFiles = parsed.trackedFiles
    trackedFolders = parsed.trackedFolders
    lastRun = parsed.lastRun
    files = parsed.files
    if (parsed.live) {
      liveState = parsed.live.syncState
      livePhase = parsed.live.phase
      liveProgress = parsed.live.progress
    } else {
      liveState = ""
      livePhase = ""
      liveProgress = ""
    }
    if (parsed.lastError !== "") {
      lastError = parsed.lastError
    } else if (parsed.live && parsed.live.lastError !== "") {
      lastError = parsed.live.lastError
    } else if (parsed.lastRun && parsed.lastRun.status !== "ok" && parsed.lastRun.message !== "") {
      lastError = parsed.lastRun.message
    } else {
      lastError = ""
    }
  }

  function enableService() {
    if (!installed || controlProcess.running) return
    _desired = 1
    _controlOutput = ""
    _controlError = ""
    lastError = ""
    actionStatus = tr("status.enablingService", "Enabling background sync…")
    actionStatusTimer.restart()
    controlProcess.command = [cliBinary, "service", "install", "--enable"]
    controlProcess.running = true
  }

  function toggleService() {
    if (!installed || controlProcess.running) return
    var nextActive = !active
    if (nextActive && serviceNotInstalled) {
      enableService()
      return
    }
    _desired = nextActive ? 1 : 0
    _controlOutput = ""
    _controlError = ""
    lastError = ""
    controlProcess.command = [cliBinary, "service", nextActive ? "start" : "stop"]
    controlProcess.running = true
  }

  function syncNow() {
    if (!installed || controlProcess.running) return
    _controlOutput = ""
    _controlError = ""
    actionStatus = tr("status.syncTriggered", "Sync triggered")
    actionStatusTimer.restart()
    controlProcess.command = [cliBinary, "service", "sync-now"]
    controlProcess.running = true
  }

  function openFolder() {
    if (!localDir || localDir === "") return
    Quickshell.execDetached(["uwsm-app", "--", "folio", localDir])
  }

  function openFile(file) {
    if (!file || !file.localPath || file.localPath === "") return
    Quickshell.execDetached(["uwsm-app", "--", "folio", String(file.localPath)])
  }

  function openReauth() {
    Quickshell.execDetached(["omarchy-launch-floating-terminal-with-presentation", Model.shellQuote(cliBinary) + " reauth"])
  }

  function openSetup() {
    if (cliOutdated) {
      _runBootstrap("--upgrade --setup")
      return
    }
    Quickshell.execDetached(["omarchy-launch-floating-terminal-with-presentation", Model.shellQuote(cliBinary) + " setup"])
  }

  function _runBootstrap(extraArgs) {
    var scriptUrl = String(Qt.resolvedUrl("bootstrap.sh"))
    var scriptPath = scriptUrl.indexOf("file://") === 0 ? decodeURIComponent(scriptUrl.substring(7)) : scriptUrl
    if (scriptPath === "") return
    var cmd = "bash " + Model.shellQuote(scriptPath)
    if (extraArgs && extraArgs !== "") cmd += " " + extraArgs
    Quickshell.execDetached(["omarchy-launch-floating-terminal-with-presentation", cmd])
  }

  function openInstall() {
    _versionProbed = false
    _runBootstrap("")
  }

  function openUpgrade() {
    _versionProbed = false
    _runBootstrap("--upgrade")
  }

  function openLiveLogs() {
    Quickshell.execDetached(["omarchy-launch-floating-terminal-with-presentation", Model.shellQuote(cliBinary) + " service logs -f"])
  }

  // Read the plugin's own version from manifest.json once to detect CLI/plugin version mismatches.
  FileView {
    id: manifestFile
    path: {
      var u = String(Qt.resolvedUrl("../manifest.json"))
      return u.indexOf("file://") === 0 ? decodeURIComponent(u.substring(7)) : u
    }
    watchChanges: false
    printErrors: false
    onLoaded: root.pluginVersion = Model.parsePluginVersion(text())
  }

  // Watch status.json reactively so daemon state changes appear immediately with zero polling.
  FileView {
    id: statusFile
    path: root.statusFilePath
    watchChanges: true
    printErrors: false
    onFileChanged: reload()
    onLoaded: root.applyLiveFile(text())
  }

  Timer {
    id: reactiveRefreshTimer
    interval: 250
    repeat: false
    onTriggered: root.refresh(root.panelOpen)
  }

  Timer {
    id: fallbackRefreshTimer
    interval: Math.max(10, root.refreshIntervalSec) * 1000
    repeat: true
    running: root.refreshIntervalSec > 0
    triggeredOnStart: true
    onTriggered: root.refresh(root.panelOpen)
  }

  Timer {
    id: delayedRefresh
    interval: 900
    repeat: false
    onTriggered: root.refresh(root.panelOpen)
  }

  Timer {
    id: settleTimer
    property int ticks: 0
    interval: 1500
    repeat: true
    running: false
    onTriggered: {
      settleTimer.ticks += 1
      root.refresh(root.panelOpen)
      if (settleTimer.ticks >= 4) {
        settleTimer.ticks = 0
        settleTimer.running = false
        root._desired = -1
      }
    }
  }

  Timer {
    id: actionStatusTimer
    interval: 2400
    repeat: false
    onTriggered: root.actionStatus = ""
  }

  Process {
    id: statusProcess
    running: false
    command: []
    stdout: StdioCollector { id: statusStdout; waitForEnd: true; onStreamFinished: root._statusOutput = text }
    stderr: StdioCollector { id: statusStderr; waitForEnd: true; onStreamFinished: root._statusError = text }
    onExited: function(exitCode) {
      var stdout = String(statusStdout.text || root._statusOutput || "")
      var stderr = String(statusStderr.text || root._statusError || "")
      var probed = Model.parseProbeOutput(stdout)
      if (probed.binary !== "") {
        if (probed.binary !== root.cliBinary) {
          root._versionProbed = false
        }
        root.cliBinary = probed.binary
      }
      if (exitCode === 0) {
        var wasInstalled = root.installed
        root.applyStatus(probed.payload)
        if (!wasInstalled && root.panelOpen) {
          root.refreshLogs()
        }
      } else if (exitCode === 127) {
        root.cliBinary = "icloud-sync"
        root.installed = false
        root.configured = false
        root.sessionPresent = false
        root.cliVersion = ""
        root._versionProbed = false
        root.serviceState = "not-installed"
        root.lastError = ""
        root.hasLoaded = true
      } else {
        let combined = Model.cleanPlainText(stderr || probed.payload, 160)
        if (probed.binary === "" && combined === "") {
          root.installed = false
        } else {
          root.installed = true
          root.lastError = combined || root.tr("status.readFailed", "Failed to read icloud-sync status")
        }
        root.hasLoaded = true
      }
      if (root._refreshPending) root.refresh(root.panelOpen)
    }
  }

  Process {
    id: versionProcess
    running: false
    command: []
    stdout: StdioCollector { id: versionStdout; waitForEnd: true; onStreamFinished: root._versionOutput = text }
    onExited: function(exitCode) {
      if (exitCode === 0) {
        var ver = Model.parseCliVersionOutput(String(versionStdout.text || root._versionOutput || ""))
        if (ver !== "") root.cliVersion = ver
      }
    }
  }

  Process {
    id: logsProcess
    running: false
    command: []
    stdout: StdioCollector { id: logsStdout; waitForEnd: true; onStreamFinished: root._logsOutput = text }
    stderr: StdioCollector { id: logsStderr; waitForEnd: true; onStreamFinished: root._logsError = text }
    onExited: function(exitCode) {
      if (exitCode === 0) {
        root.logs = Model.parseLogs(String(logsStdout.text || root._logsOutput || ""))
      }
    }
  }

  Process {
    id: controlProcess
    running: false
    command: []
    stdout: StdioCollector { id: controlStdout; waitForEnd: true; onStreamFinished: root._controlOutput = text }
    stderr: StdioCollector { id: controlStderr; waitForEnd: true; onStreamFinished: root._controlError = text }
    onExited: function(exitCode) {
      var stderr = Model.cleanPlainText(String(controlStderr.text || root._controlError || ""), 160)
      var stdout = Model.cleanPlainText(String(controlStdout.text || root._controlOutput || ""), 160)
      if (exitCode !== 0) {
        root._desired = -1
        root.actionStatus = ""
        root.lastError = stderr || stdout || root.tr("status.commandFailed", "Service command failed")
      } else {
        root.lastError = ""
      }
      settleTimer.ticks = 0
      settleTimer.restart()
      delayedRefresh.restart()
    }
  }
}
