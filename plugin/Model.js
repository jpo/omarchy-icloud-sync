var IMAGE_EXTENSIONS = {
  jpg: true, jpeg: true, png: true, gif: true, webp: true, avif: true, heic: true,
  svg: true, bmp: true, tif: true, tiff: true
}

var VIDEO_EXTENSIONS = {
  mp4: true, mov: true, mkv: true, webm: true, avi: true, m4v: true, mpg: true,
  mpeg: true, wmv: true
}

var DOCUMENT_EXTENSIONS = {
  pdf: true, txt: true, md: true, doc: true, docx: true, xls: true, xlsx: true,
  ppt: true, pptx: true, odt: true, ods: true, odp: true, rtf: true, csv: true,
  pages: true, numbers: true, key: true, json: true, toml: true, yaml: true, yml: true
}

var MAX_ITEMS = 60
var MAX_LOGS = 100
var MAX_TEXT_LEN = 320

function translator(tr) {
  return typeof tr === "function" ? tr : function(_key, fallback) { return fallback !== undefined ? fallback : _key }
}

function formatter(fmt) {
  return typeof fmt === "function" ? fmt : function(v, d) { return d === undefined ? String(v) : Number(v).toFixed(d) }
}

// Neutralize control characters and markup-shaped text so dynamic strings remain
// safe even when passed into shared tooltip or notification sinks.
function sanitizeText(value, maxLen) {
  var limit = typeof maxLen === "number" && maxLen > 0 ? maxLen : MAX_TEXT_LEN
  var text = String(value === undefined || value === null ? "" : value)
  text = text.replace(/[\u0000-\u001F\u007F-\u009F]+/g, " ")
  text = text.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;")
  text = text.replace(/\s+/g, " ").trim()
  if (text.length > limit) {
    return text.substring(0, Math.max(1, limit - 1)) + "…"
  }
  return text
}

// Plain-text cleaner for QML Text elements that already set Text.PlainText.
// Strips control chars and enforces a length bound without HTML-escaping visible symbols.
function cleanPlainText(value, maxLen) {
  var limit = typeof maxLen === "number" && maxLen > 0 ? maxLen : MAX_TEXT_LEN
  var text = String(value === undefined || value === null ? "" : value)
  text = text.replace(/[\u0000-\u001F\u007F-\u009F]+/g, " ")
  text = text.replace(/\s+/g, " ").trim()
  if (text.length > limit) {
    return text.substring(0, Math.max(1, limit - 1)) + "…"
  }
  return text
}

function defaultStatus() {
  return {
    ok: true,
    cliVersion: "",
    configured: false,
    appleId: "",
    localDir: "",
    sessionPresent: false,
    serviceState: "not-installed",
    authAgeDays: null,
    authDaysRemaining: null,
    authExpiringSoon: false,
    trackedFiles: 0,
    trackedFolders: 0,
    live: null,
    lastRun: null,
    recentRuns: [],
    recentEvents: [],
    recentFiles: [],
    files: [],
    lastError: ""
  }
}

function clampCount(v) {
  var n = Number(v)
  if (!isFinite(n) || n < 0) return 0
  return Math.floor(n)
}

function clampTs(v) {
  var n = Number(v)
  if (!isFinite(n) || n <= 0) return 0
  return n
}

function parseRun(raw) {
  if (!raw || typeof raw !== "object") return null
  return {
    startedAt: clampTs(raw.started_at),
    finishedAt: clampTs(raw.finished_at),
    status: cleanPlainText(raw.status || "", 32),
    uploaded: clampCount(raw.uploaded),
    downloaded: clampCount(raw.downloaded),
    deletedLocal: clampCount(raw.deleted_local),
    deletedRemote: clampCount(raw.deleted_remote),
    conflicts: clampCount(raw.conflicts),
    errors: clampCount(raw.errors),
    message: cleanPlainText(raw.message || "", 240)
  }
}

function parseLiveStatus(raw) {
  var text = String(raw || "").trim()
  if (text === "") return null
  try {
    var parsed = typeof raw === "object" ? raw : JSON.parse(text)
    if (!parsed || typeof parsed !== "object") return null
    return {
      updatedAt: clampTs(parsed.updated_at),
      syncState: cleanPlainText(parsed.state || "", 32),
      phase: cleanPlainText(parsed.phase || "", 32),
      progress: cleanPlainText(parsed.progress || "", 160),
      trackedFiles: clampCount(parsed.tracked_files),
      trackedFolders: clampCount(parsed.tracked_folders),
      lastError: cleanPlainText(parsed.last_error || "", 240),
      lastRun: parseRun(parsed.last_run)
    }
  } catch (_e) {
    return null
  }
}

function splitRelPath(relPath) {
  var clean = cleanPlainText(relPath || "", 512).replace(/^\/+/, "")
  if (clean === "") return { name: "", folder: "" }
  var idx = clean.lastIndexOf("/")
  if (idx < 0) return { name: clean, folder: "" }
  return {
    name: clean.substring(idx + 1),
    folder: clean.substring(0, idx)
  }
}

function shellQuote(value) {
  var text = String(value === undefined || value === null ? "" : value)
  return "'" + text.replace(/'/g, "'\\''") + "'"
}

function joinLocalPath(localDir, relPath) {
  var base = cleanPlainText(localDir || "", 512).replace(/\/+$/, "")
  var rel = cleanPlainText(relPath || "", 512).replace(/^\/+/, "").replace(/\/+$/, "")
  if (base === "" || rel === "") return ""
  var parts = rel.split("/")
  for (var i = 0; i < parts.length; i++) {
    if (parts[i] === "" || parts[i] === "." || parts[i] === "..") return ""
  }
  return base + "/" + rel
}

function mergeFiles(recentEvents, recentFiles, localDir) {
  var out = []
  var seen = {}
  var i

  if (Array.isArray(recentEvents)) {
    for (i = 0; i < recentEvents.length && out.length < MAX_ITEMS; i++) {
      var ev = recentEvents[i]
      if (!ev || typeof ev !== "object") continue
      var rel = cleanPlainText(ev.rel_path || "", 512)
      if (rel === "") continue
      var parts = splitRelPath(rel)
      var action = cleanPlainText(ev.action || "synced", 32)
      var key = action + ":" + rel + ":" + String(ev.id || i)
      if (seen[key]) continue
      seen[key] = true
      var canOpen = action !== "deleted_local" && action !== "deleted_remote"
      out.push({
        relPath: rel,
        name: parts.name || rel,
        folder: parts.folder,
        localPath: canOpen ? joinLocalPath(localDir, rel) : "",
        action: action,
        detail: cleanPlainText(ev.detail || "", 160),
        timestamp: clampTs(ev.occurred_at),
        size: 0
      })
    }
  }

  if (out.length === 0 && Array.isArray(recentFiles)) {
    for (i = 0; i < recentFiles.length && out.length < MAX_ITEMS; i++) {
      var f = recentFiles[i]
      if (!f || typeof f !== "object") continue
      var fRel = cleanPlainText(f.rel_path || "", 512)
      if (fRel === "") continue
      var fParts = splitRelPath(fRel)
      out.push({
        relPath: fRel,
        name: cleanPlainText(f.name || fParts.name || fRel, 200),
        folder: cleanPlainText(f.folder !== undefined ? f.folder : fParts.folder, 300),
        localPath: joinLocalPath(localDir, fRel),
        action: "synced",
        detail: "",
        timestamp: clampTs(f.last_synced_at || f.modified_at),
        size: clampCount(f.size)
      })
    }
  }

  return out
}

function parseProbeOutput(raw) {
  var text = String(raw || "")
  var nl = text.indexOf("\n")
  if (nl < 0) {
    return { binary: "", payload: text }
  }
  var first = text.substring(0, nl).replace(/\r$/, "")
  var trimmed = first.trim()
  if (trimmed === "" || trimmed.indexOf("{") === 0) {
    return { binary: "", payload: text }
  }
  return { binary: first, payload: text.substring(nl + 1) }
}

function parseStatus(raw) {
  var text = String(raw || "").trim()
  if (text === "") return defaultStatus()
  try {
    var parsed = JSON.parse(text)
    if (!parsed || typeof parsed !== "object") return defaultStatus()
    var localDir = cleanPlainText(parsed.local_dir || "", 512)
    var recentEvents = Array.isArray(parsed.recent_events) ? parsed.recent_events.slice(0, MAX_ITEMS) : []
    var recentFiles = Array.isArray(parsed.recent_files) ? parsed.recent_files.slice(0, MAX_ITEMS) : []
    var recentRuns = []
    if (Array.isArray(parsed.recent_runs)) {
      for (var i = 0; i < parsed.recent_runs.length && i < 20; i++) {
        var r = parseRun(parsed.recent_runs[i])
        if (r) recentRuns.push(r)
      }
    }
    var live = parsed.live && typeof parsed.live === "object" ? parseLiveStatus(parsed.live) : null
    var lastRun = parseRun(parsed.last_run)
    return {
      ok: true,
      cliVersion: cleanPlainText(parsed.version || "", 32),
      configured: parsed.configured === true,
      appleId: cleanPlainText(parsed.apple_id || "", 128),
      localDir: localDir,
      sessionPresent: parsed.session_present === true,
      serviceState: cleanPlainText(parsed.service_state || "not-installed", 32),
      authAgeDays: parsed.auth_age_days === null || parsed.auth_age_days === undefined ? null : clampCount(parsed.auth_age_days),
      authDaysRemaining: parsed.auth_days_remaining === null || parsed.auth_days_remaining === undefined ? null : clampCount(parsed.auth_days_remaining),
      authExpiringSoon: parsed.auth_expiring_soon === true,
      trackedFiles: clampCount(parsed.tracked_files),
      trackedFolders: clampCount(parsed.tracked_folders),
      live: live,
      lastRun: lastRun,
      recentRuns: recentRuns,
      recentEvents: recentEvents,
      recentFiles: recentFiles,
      files: mergeFiles(recentEvents, recentFiles, localDir),
      lastError: cleanPlainText(parsed.config_error || "", 240)
    }
  } catch (_e) {
    var failed = defaultStatus()
    failed.ok = false
    failed.lastError = "Failed to parse icloud-sync status"
    return failed
  }
}

function cleanLogMessage(message) {
  var text = cleanPlainText(message || "", 320)
  if (text === "") return ""
  // Strip leading slog `time=... level=... ` prefix so narrow panels stay readable.
  text = text.replace(/^time=\S+\s+level=\w+\s+/, "")
  // Clean `msg="sync finished" uploaded=2` -> `sync finished (uploaded=2)`
  var m = text.match(/^msg="([^"]+)"(.*)$/)
  if (m) {
    var rest = m[2].trim()
    return rest !== "" ? m[1] + " · " + rest : m[1]
  }
  var m2 = text.match(/^msg=(\S+)(.*)$/)
  if (m2) {
    var rest2 = m2[2].trim()
    return rest2 !== "" ? m2[1] + " · " + rest2 : m2[1]
  }
  return text
}

function parseLogs(raw) {
  var text = String(raw || "").trim()
  if (text === "") return []
  try {
    var parsed = JSON.parse(text)
    if (!Array.isArray(parsed)) return []
    var out = []
    var start = Math.max(0, parsed.length - MAX_LOGS)
    // Show newest log lines first in the panel.
    for (var i = parsed.length - 1; i >= start; i--) {
      var entry = parsed[i]
      if (!entry || typeof entry !== "object") continue
      var msg = cleanLogMessage(entry.message)
      if (msg === "") continue
      var level = cleanPlainText(entry.level || "info", 16).toLowerCase()
      if (level !== "error" && level !== "warn" && level !== "debug") level = "info"
      out.push({
        timestamp: clampTs(entry.timestamp),
        level: level,
        message: msg
      })
    }
    return out
  } catch (_e) {
    return []
  }
}

function parsePluginVersion(raw) {
  var text = String(raw || "").trim()
  if (text === "") return ""
  try {
    var parsed = JSON.parse(text)
    if (!parsed || typeof parsed !== "object") return ""
    return cleanPlainText(parsed.version || "", 32)
  } catch (_e) {
    return ""
  }
}

function parseCliVersionOutput(raw) {
  var text = cleanPlainText(raw || "", 128)
  if (text === "") return ""
  var m = text.match(/\bv?(\d+\.\d+\.\d+(?:[-+][A-Za-z0-9._-]+)?)\b/)
  return m ? m[1] : ""
}

function parseSemver(versionStr) {
  var m = String(versionStr || "").trim().match(/^v?(\d+)\.(\d+)\.(\d+)/)
  if (!m) return null
  return [parseInt(m[1], 10), parseInt(m[2], 10), parseInt(m[3], 10)]
}

function isCliOutdated(cliVersion, pluginVersion) {
  var target = parseSemver(pluginVersion)
  var current = parseSemver(cliVersion)
  if (!target || !current) return false
  for (var i = 0; i < 3; i++) {
    if (current[i] < target[i]) return true
    if (current[i] > target[i]) return false
  }
  return false
}

function deriveOverallState(opts) {
  if (!opts || !opts.installed) return "not_installed"
  if (!opts.configured) return "not_configured"
  var liveState = opts.liveState || ""
  if (liveState === "syncing") return "syncing"
  if (liveState === "auth_required" || (opts.lastRunStatus === "auth_required") || !opts.sessionPresent) {
    return "auth_required"
  }
  if (!opts.active) {
    if (opts.serviceState === "not-installed") return "not_enabled"
    return "paused"
  }
  if (liveState === "error" || opts.lastRunStatus === "error") return "error"
  return "idle"
}

function barGlyph(overallState) {
  if (overallState === "syncing") return "󰘿"
  if (overallState === "auth_required" || overallState === "error") return "󰧠"
  if (overallState === "paused" || overallState === "not_enabled" || overallState === "not_configured" || overallState === "not_installed") return "󰅤"
  return "󰅠"
}

function actionGlyph(action) {
  if (action === "uploaded") return "󰁝"
  if (action === "downloaded") return "󰁅"
  if (action === "deleted_local" || action === "deleted_remote") return "󰆴"
  if (action === "conflict" || action === "error") return "󰀦"
  if (action === "mkdir_local" || action === "mkdir_remote") return "󰝰"
  return ""
}

function fileExtension(name) {
  var value = String(name || "").toLowerCase()
  var index = value.lastIndexOf(".")
  return index >= 0 ? value.substring(index + 1) : ""
}

function fileKind(name) {
  var ext = fileExtension(name)
  if (IMAGE_EXTENSIONS[ext]) return "image"
  if (VIDEO_EXTENSIONS[ext]) return "video"
  if (DOCUMENT_EXTENSIONS[ext]) return "document"
  return "misc"
}

function fileGlyph(name) {
  var kind = fileKind(name)
  if (kind === "image") return "󰋩"
  if (kind === "video") return "󰈫"
  if (kind === "document") return "󰈙"
  return "󰈔"
}

function formatBytes(bytes, fmt) {
  var f = formatter(fmt)
  var value = Number(bytes || 0)
  if (!isFinite(value) || value <= 0) return ""
  var units = ["B", "KB", "MB", "GB", "TB"]
  var index = 0
  while (value >= 1000 && index < units.length - 1) {
    value = value / 1000
    index++
  }
  var decimals = value >= 100 || index === 0 ? 0 : (value >= 10 ? 1 : 2)
  return f(Number(value.toFixed(decimals))) + " " + units[index]
}

function relativeTime(timestampSec, nowMs, tr, fmt) {
  var t = translator(tr)
  var f = formatter(fmt)
  var ts = Number(timestampSec || 0)
  if (!isFinite(ts) || ts <= 0) return t("time.unknown", "Unknown time")
  var now = nowMs === undefined || nowMs === null ? Date.now() : Number(nowMs)
  var diff = Math.max(0, Math.floor((now - ts * 1000) / 1000))
  if (diff < 60) return t("time.justNow", "Just now")
  var minutes = Math.floor(diff / 60)
  if (minutes < 60) return t("time.minutesAgo", "%1m ago").replace("%1", f(minutes))
  var hours = Math.floor(minutes / 60)
  if (hours < 24) return t("time.hoursAgo", "%1h ago").replace("%1", f(hours))
  var days = Math.floor(hours / 24)
  if (days < 30) return t("time.daysAgo", "%1d ago").replace("%1", f(days))
  if (days < 365) return t("time.monthsAgo", "%1mo ago").replace("%1", f(Math.min(11, Math.floor(days / 30))))
  return t("time.yearsAgo", "%1y ago").replace("%1", f(Math.floor(days / 365)))
}

function formatClockTime(timestampSec) {
  var ts = Number(timestampSec || 0)
  if (!isFinite(ts) || ts <= 0) return "--:--"
  var d = new Date(ts * 1000)
  var hh = String(d.getHours()).padStart(2, "0")
  var mm = String(d.getMinutes()).padStart(2, "0")
  var ss = String(d.getSeconds()).padStart(2, "0")
  return hh + ":" + mm + ":" + ss
}

function runSummary(run, nowMs, tr, fmt) {
  var t = translator(tr)
  var f = formatter(fmt)
  if (!run || !run.finishedAt) return t("info.never", "Never")
  var parts = [relativeTime(run.finishedAt, nowMs, tr, fmt)]
  var deltas = []
  if (run.uploaded > 0) deltas.push("↑" + f(run.uploaded))
  if (run.downloaded > 0) deltas.push("↓" + f(run.downloaded))
  if (run.conflicts > 0) deltas.push("!" + f(run.conflicts))
  if (run.errors > 0) deltas.push("✕" + f(run.errors))
  if (deltas.length > 0) parts.push(deltas.join(" "))
  return parts.join(" · ")
}

function fileMeta(file, nowMs, tr, fmt) {
  if (!file) return ""
  var t = translator(tr)
  var parts = []
  var actionKey = "event." + (file.action || "synced")
  var actionLabel = t(actionKey, "")
  if (actionLabel !== "" && actionLabel !== actionKey) {
    parts.push(actionLabel)
  }
  if (file.timestamp > 0) {
    parts.push(relativeTime(file.timestamp, nowMs, tr, fmt))
  }
  if (file.folder) {
    parts.push(file.folder)
  } else if (file.size > 0) {
    parts.push(formatBytes(file.size, fmt))
  }
  return parts.join(" · ")
}

if (typeof module !== "undefined") {
  module.exports = {
    sanitizeText: sanitizeText,
    cleanPlainText: cleanPlainText,
    shellQuote: shellQuote,
    joinLocalPath: joinLocalPath,
    defaultStatus: defaultStatus,
    parseProbeOutput: parseProbeOutput,
    parseStatus: parseStatus,
    parsePluginVersion: parsePluginVersion,
    parseCliVersionOutput: parseCliVersionOutput,
    parseSemver: parseSemver,
    isCliOutdated: isCliOutdated,
    parseLiveStatus: parseLiveStatus,
    parseLogs: parseLogs,
    mergeFiles: mergeFiles,
    cleanLogMessage: cleanLogMessage,
    deriveOverallState: deriveOverallState,
    barGlyph: barGlyph,
    actionGlyph: actionGlyph,
    fileGlyph: fileGlyph,
    formatBytes: formatBytes,
    relativeTime: relativeTime,
    formatClockTime: formatClockTime,
    runSummary: runSummary,
    fileMeta: fileMeta
  }
}
