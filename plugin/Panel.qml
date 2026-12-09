import QtQuick
import QtQuick.Controls
import QtQuick.Layouts
import Quickshell
import qs.Commons
import qs.Commons as Commons
import qs.Ui
import "Model.js" as Model

Panel {
  id: root
  moduleName: "io.github.jpo.icloud-sync"
  ipcTarget: "io.github.jpo.icloud-sync"
  manageIpc: false

  // Optional override for `omarchy agent look plugin --set previewState=...`
  // Values: "", "idle", "syncing", "auth_required", "error", "paused", "not_enabled", "not_configured", "not_installed", "update_available"
  property string previewState: ""
  property string activeTab: "files" // "files" | "logs"
  property string focusSection: "files" // "header" | "alert" | "files" | "logs"
  property int itemIndex: 0
  property bool cursorActive: false
  property double nowMs: Date.now()

  readonly property Item panelFlick: panel.loadedContent ? panel.loadedContent.panelFlick : null
  readonly property Item listColumn: panel.loadedContent ? panel.loadedContent.listColumn : null

  Commons.Translations {
    id: strings
    directory: Qt.resolvedUrl("i18n")
  }

  readonly property string effectiveState: previewState !== "" ? (previewState === "update_available" ? "idle" : previewState) : svc.overallState
  readonly property bool isConfigured: previewState !== "" ? (previewState !== "not_configured" && previewState !== "not_installed") : svc.configured
  readonly property bool isInstalled: previewState !== "" ? (previewState !== "not_installed") : svc.installed
  readonly property bool isUpdateAvailable: previewState !== "" ? (previewState === "update_available") : svc.cliOutdated
  readonly property bool isNotEnabled: effectiveState === "not_enabled"
  readonly property bool isActive: previewState !== "" ? (previewState !== "paused" && previewState !== "not_enabled" && previewState !== "not_configured" && previewState !== "not_installed") : svc.active
  readonly property bool isSyncing: effectiveState === "syncing"
  readonly property bool isManualSyncing: isSyncing && !svc.running && previewState === ""
  readonly property bool isAuthRequired: effectiveState === "auth_required"
  readonly property bool isAlert: effectiveState === "auth_required" || effectiveState === "error" || (isConfigured && svc.authExpiringSoon)

  readonly property color foreground: bar ? bar.foreground : Commons.Color.foreground
  readonly property color urgent: bar ? bar.urgent : Commons.Color.urgent
  readonly property color accent: Commons.Color.accent
  readonly property color dim: Qt.darker(foreground, 1.5)
  readonly property string fontFamily: bar ? bar.fontFamily : Style.font.family

  readonly property color barIconColor: isAlert ? urgent : (isActive && isConfigured ? barForeground : Qt.darker(barForeground, 1.55))
  readonly property color heroIconColor: isAlert ? urgent : (isActive && isConfigured ? foreground : dim)
  readonly property bool headerHasCursor: cursorActive && focusSection === "header" && isInstalled && isConfigured

  readonly property var displayFiles: {
    if (previewState !== "" && svc.files.length === 0) {
      let baseTs = Math.floor(Date.now() / 1000) - 90
      return [
        { name: "Quarterly-Notes.md", folder: "Documents/Work", action: "uploaded", timestamp: baseTs, size: 18420, localPath: "" },
        { name: "Budget-2026.pdf", folder: "Documents/Finance", action: "downloaded", timestamp: baseTs - 360, size: 412000, localPath: "" },
        { name: "IMG_4821.heic", folder: "Photos", action: "downloaded", timestamp: baseTs - 1800, size: 3240000, localPath: "" }
      ]
    }
    return svc.files
  }

  readonly property var displayLogs: {
    if (previewState !== "" && svc.logs.length === 0) {
      let baseTs = Math.floor(Date.now() / 1000) - 45
      return [
        { timestamp: baseTs, level: "info", message: "sync finished · uploaded=1 downloaded=2 errors=0" },
        { timestamp: baseTs - 120, level: "warn", message: "transient network error during sync; will retry · attempt=1" },
        { timestamp: baseTs - 300, level: "info", message: "started icloud-sync daemon · poll_seconds=300" }
      ]
    }
    return svc.logs
  }

  readonly property string metaText: {
    if (!svc.hasLoaded && previewState === "") return strings.t("meta.checking")
    if (effectiveState === "syncing") return strings.t("meta.syncing")
    if (effectiveState === "auth_required") return strings.t("meta.authRequired")
    if (effectiveState === "error") return strings.t("meta.error")
    if (effectiveState === "not_enabled") return strings.t("meta.notEnabled")
    if (effectiveState === "paused") return strings.t("meta.paused")
    if (effectiveState === "not_configured") return strings.t("meta.notConfigured")
    if (effectiveState === "not_installed") return strings.t("meta.notInstalled")
    return strings.t("meta.idle")
  }

  readonly property string tooltipString: {
    if (effectiveState === "syncing") return strings.t("tooltip.syncing")
    if (effectiveState === "auth_required") return strings.t("tooltip.authRequired")
    if (effectiveState === "error") return strings.t("tooltip.error")
    if (effectiveState === "not_enabled") return strings.t("tooltip.notEnabled")
    if (effectiveState === "paused") return strings.t("tooltip.paused")
    if (effectiveState === "not_configured") return strings.t("tooltip.notConfigured")
    if (effectiveState === "not_installed") return strings.t("tooltip.notInstalled")
    return strings.t("tooltip.idle")
  }

  readonly property string trackedText: {
    var fCount = previewState !== "" && svc.trackedFiles === 0 ? 1248 : svc.trackedFiles
    var dCount = previewState !== "" && svc.trackedFolders === 0 ? 86 : svc.trackedFolders
    var filesLabel = strings.tn("count.files", fCount).arg(Commons.I18n.formatNumber(fCount))
    var foldersLabel = strings.tn("count.folders", dCount).arg(Commons.I18n.formatNumber(dCount))
    return strings.t("info.trackedSummary").arg(filesLabel).arg(foldersLabel)
  }

  readonly property string authText: {
    if (isAuthRequired) return strings.t("info.expired")
    var daysLeft = svc.authDaysRemaining
    if (previewState !== "" && daysLeft === null) daysLeft = 22
    if (daysLeft === null || daysLeft === undefined) return svc.sessionPresent ? strings.t("meta.idle") : strings.t("info.none")
    var formatted = Commons.I18n.formatNumber(daysLeft)
    if (svc.authExpiringSoon) return strings.t("info.expiringSoon").arg(formatted)
    return strings.t("info.daysLeft").arg(formatted)
  }

  readonly property string lastSyncText: {
    var run = svc.lastRun
    if (!run && previewState !== "") {
      run = { finishedAt: Math.floor(Date.now() / 1000) - 120, uploaded: 1, downloaded: 2, conflicts: 0, errors: 0 }
    }
    return Model.runSummary(run, root.nowMs, function(k) { return strings.t(k) }, Commons.I18n.formatNumber)
  }

  readonly property string progressText: {
    if (svc.liveProgress !== "") return svc.liveProgress
    if (previewState === "syncing") return "Syncing 2/5: Quarterly-Notes.md"
    return strings.t("syncing.default")
  }

  function currentListLength() {
    return activeTab === "files" ? displayFiles.length : displayLogs.length
  }

  function ensureCursor() {
    if (!isInstalled || isUpdateAvailable || !isConfigured || isAuthRequired || isNotEnabled) {
      focusSection = "alert"
      itemIndex = 0
      return
    }
    var count = currentListLength()
    if (count === 0) {
      focusSection = "header"
      itemIndex = 0
      return
    }
    if (focusSection !== activeTab && focusSection !== "header") focusSection = activeTab
    if (itemIndex >= count) itemIndex = Math.max(0, count - 1)
    if (itemIndex < 0) itemIndex = 0
  }

  function switchTab(tabName) {
    if (activeTab === tabName) return
    activeTab = tabName
    itemIndex = 0
    if (focusSection === "files" || focusSection === "logs") focusSection = tabName
    if (tabName === "logs") svc.refreshLogs()
    if (panelFlick) panelFlick.contentY = 0
  }

  function moveCursor(dx, dy) {
    cursorActive = true
    if (dx !== 0) {
      let nextTab = dx > 0 ? "logs" : "files"
      if (Commons.I18n.rightToLeft) nextTab = dx > 0 ? "files" : "logs"
      switchTab(nextTab)
      return
    }
    ensureCursor()
    if (dy === 0) return
    var count = currentListLength()
    if (focusSection === "header") {
      if (dy > 0 && count > 0) {
        focusSection = activeTab
        itemIndex = 0
        scrollCursorIntoView()
      }
      return
    }
    if (focusSection === "files" || focusSection === "logs") {
      if (dy < 0 && itemIndex === 0) {
        setHeaderCursor()
        return
      }
      itemIndex = Math.max(0, Math.min(count - 1, itemIndex + dy))
      scrollCursorIntoView()
    }
  }

  function setHeaderCursor() {
    cursorActive = true
    focusSection = "header"
    if (panelFlick) panelFlick.contentY = 0
  }

  function setItemCursor(index) {
    cursorActive = true
    focusSection = activeTab
    itemIndex = index
    scrollCursorIntoView()
  }

  function activateCursor() {
    if (!svc.hasLoaded && previewState === "") return
    ensureCursor()
    if (focusSection === "alert") {
      if (!isInstalled) svc.openInstall()
      else if (isUpdateAvailable) svc.openUpgrade()
      else if (!isConfigured) svc.openSetup()
      else if (isAuthRequired) svc.openReauth()
      else if (isNotEnabled) svc.enableService()
      return
    }
    if (focusSection === "header") {
      svc.toggleService()
      return
    }
    if (focusSection === "files" && activeTab === "files" && displayFiles.length > 0) {
      let file = displayFiles[Math.max(0, Math.min(itemIndex, displayFiles.length - 1))]
      svc.openFile(file)
    } else if (focusSection === "logs" && activeTab === "logs") {
      svc.openLiveLogs()
    }
  }

  function scrollItemIntoView(item) {
    if (!panelFlick || !item) return
    Qt.callLater(function() {
      if (!item) return
      var margin = Style.space(6)
      var point = item.mapToItem(panelFlick.contentItem, 0, 0)
      var top = point.y
      var bottom = top + item.height
      var viewTop = panelFlick.contentY
      var viewBottom = viewTop + panelFlick.height
      var maxY = Math.max(0, panelFlick.contentHeight - panelFlick.height)
      if (top < viewTop + margin) panelFlick.contentY = Math.max(0, top - margin)
      else if (bottom > viewBottom - margin) panelFlick.contentY = Math.min(maxY, bottom + margin - panelFlick.height)
    })
  }

  function scrollCursorIntoView() {
    if ((focusSection === "files" || focusSection === "logs") && listColumn && itemIndex >= 0 && itemIndex < listColumn.children.length) {
      scrollItemIntoView(listColumn.children[itemIndex])
    }
  }

  implicitWidth: button.implicitWidth
  implicitHeight: button.implicitHeight

  onOpenedChanged: if (opened) {
    cursorActive = false
    nowMs = Date.now()
    if (panelFlick) panelFlick.contentY = 0
    svc.refresh(true)
    Qt.callLater(function() { if (panel.loadedContent) panel.loadedContent.forceActiveFocus() })
  }

  Timer {
    interval: 30000
    repeat: true
    running: root.opened
    onTriggered: root.nowMs = Date.now()
  }

  Service {
    id: svc
    panelOpen: root.opened
    settings: root.settings
    catalog: strings
  }

  ShellIpc {
    target: root.ipcTarget
    function open(): void { root.open() }
    function close(): void { root.close() }
    function show(): void { root.open() }
    function hide(): void { root.close() }
    function toggle(): void { root.toggle() }
    function refresh(): string { svc.refresh(true); return "ok" }
    function syncNow(): string { svc.syncNow(); return "ok" }
    function status(): string { return root.effectiveState }
  }

  BarIconButton {
    id: button
    anchors.fill: parent
    bar: root.bar
    text: Model.barGlyph(root.effectiveState)
    active: root.isAlert
    tooltipText: Model.sanitizeText(root.tooltipString, 120)
    foreground: root.barIconColor
    opacity: root.isActive && root.isConfigured ? 1.0 : 0.7
    onPressed: function(buttonCode) {
      if (buttonCode === Qt.RightButton) svc.refresh(true)
      else if (buttonCode === Qt.MiddleButton) svc.syncNow()
      else root.toggle()
    }
  }

  KeyboardPanel {
    id: panel
    anchorItem: button
    owner: root
    bar: root.bar
    open: root.opened
    focusTarget: panel.loadedContent
    contentWidth: panel.fittedContentWidth(Style.space(390))
    contentHeight: panel.fittedContentHeight(panel.loadedContentHeight, Style.space(580))

    content: PanelKeyCatcher {
      id: keyCatcher
      property alias panelFlick: panelFlick
      property alias listColumn: listColumn
      implicitHeight: column.implicitHeight
      anchors.fill: parent
      onMoveRequested: function(dx, dy) {
        if (!root.cursorActive && dx === 0) { root.cursorActive = true; root.ensureCursor(); return }
        root.moveCursor(dx, dy)
      }
      onActivateRequested: if (root.cursorActive) root.activateCursor()
      onCloseRequested: root.close()
      onTabRequested: function(direction) { root.switchPanel(direction) }
      onTextKey: function(t) {
        if (t === "r" || t === "R") svc.refresh(true)
        else if (t === "s" || t === "S") svc.syncNow()
        else if (t === "o" || t === "O") svc.openFolder()
        else if (t === "l" || t === "L") svc.openLiveLogs()
        else if (t === "c" || t === "C") { if (root.isInstalled) svc.openSetup() }
        else if (t === "p" || t === "P") { if (!root.isManualSyncing) svc.toggleService() }
        else if (t === "1") root.switchTab("files")
        else if (t === "2") root.switchTab("logs")
      }

      Flickable {
        id: panelFlick
        anchors.fill: parent
        contentWidth: width
        contentHeight: column.implicitHeight
        clip: true
        boundsBehavior: Flickable.StopAtBounds
        flickableDirection: Flickable.VerticalFlick
        interactive: contentHeight > height
        ScrollBar.vertical: ScrollBar { policy: ScrollBar.AsNeeded }

        Column {
          id: column
          width: panelFlick.width
          spacing: Style.space(12)

          Item {
            id: header
            width: parent.width
            implicitHeight: hero.implicitHeight
            readonly property bool ringVisible: root.headerHasCursor
            function focusHero() { root.setHeaderCursor() }

            PanelHero {
              id: hero
              width: parent.width
              title: strings.t("title")
              meta: root.metaText
              foreground: root.foreground
              fontFamily: root.fontFamily
              iconOpacity: root.isActive && root.isConfigured ? 1.0 : 0.6
              iconComponent: Component {
                Text {
                  textFormat: Text.PlainText
                  text: Model.barGlyph(root.effectiveState)
                  color: root.heroIconColor
                  font.family: root.fontFamily
                  font.pixelSize: Style.font.display
                }
              }
              trailingControl: Component {
                ToggleSwitch {
                  id: powerSwitch
                  visible: root.isInstalled && root.isConfigured
                  enabled: !root.isManualSyncing
                  checked: root.isActive
                  busy: svc.busy
                  hasCursor: header.ringVisible
                  foreground: hero.foreground
                  onHovered: function(on) { if (on) header.focusHero() }
                  onToggled: if (!root.isManualSyncing) svc.toggleService()

                  PanelToolTip {
                    visible: powerSwitch.containsMouse
                    text: Model.sanitizeText(
                      root.isManualSyncing
                        ? strings.t("toggle.manualSync")
                        : (root.isActive
                          ? strings.t("toggle.pause")
                          : (root.isNotEnabled ? strings.t("toggle.enable") : strings.t("toggle.resume"))),
                      120
                    )
                    fontFamily: hero.fontFamily
                  }
                }
              }
            }
          }

          // Live sync banner while actively syncing
          Column {
            visible: root.isSyncing
            width: parent.width
            spacing: Style.space(6)

            Text {
              width: parent.width
              textFormat: Text.PlainText
              text: root.progressText
              color: root.foreground
              font.family: root.fontFamily
              font.pixelSize: Style.font.bodySmall
              elide: Text.ElideRight
            }

            Rectangle {
              id: progressTrack
              width: parent.width
              height: Math.max(Style.space(4), Math.round(Style.spacing.controlHeight * 0.14))
              radius: height / 2
              color: Qt.alpha(root.foreground, 0.15)
              clip: true

              Rectangle {
                id: progressBar
                width: parent.width * 0.35
                height: parent.height
                radius: height / 2
                color: root.accent
                x: parent.width * 0.2

                SequentialAnimation on x {
                  running: root.isSyncing && progressTrack.visible && Style.duration(1) > 0
                  loops: Animation.Infinite
                  NumberAnimation {
                    from: -progressBar.width
                    to: progressTrack.width
                    duration: Style.duration(1200)
                    easing.type: Easing.Linear
                  }
                }
              }
            }
          }

          // Transient action or error message
          Text {
            textFormat: Text.PlainText
            visible: root.previewState === "" && (svc.actionStatus !== "" || svc.lastError !== "")
            width: parent.width
            text: svc.actionStatus !== "" ? svc.actionStatus : svc.lastError
            color: svc.lastError !== "" && svc.actionStatus === "" ? root.urgent : root.dim
            font.family: root.fontFamily
            font.pixelSize: Style.font.bodySmall
            wrapMode: Text.WordWrap
          }

          // Call-to-action card for Install / Update CLI / Setup / Reauth / Enable Background Sync
          AlertActionRow {
            visible: (svc.hasLoaded || root.previewState !== "") && (!root.isInstalled || root.isUpdateAvailable || !root.isConfigured || root.isAuthRequired || root.isNotEnabled)
            width: parent.width
          }

          // Quick action strip
          RowLayout {
            visible: root.isInstalled && root.isConfigured
            width: parent.width
            spacing: Style.space(6)

            QuickButton {
              iconGlyph: "󰓦"
              label: strings.t("action.syncNow")
              enabled: root.isActive && !svc.busy
              onClicked: svc.syncNow()
            }

            QuickButton {
              iconGlyph: "󰝰"
              label: strings.t("action.openFolder")
              enabled: svc.localDir !== ""
              onClicked: svc.openFolder()
            }

            Item { Layout.fillWidth: true }

            PanelActionButton {
              iconText: "󰒓"
              tooltipText: Model.sanitizeText(strings.t("action.configure"), 120)
              foreground: root.foreground
              fontFamily: root.fontFamily
              onClicked: svc.openSetup()
            }

            PanelActionButton {
              iconText: "󰆍"
              tooltipText: Model.sanitizeText(strings.t("action.liveLogs"), 120)
              foreground: root.foreground
              fontFamily: root.fontFamily
              onClicked: svc.openLiveLogs()
            }

            PanelActionButton {
              iconText: "󰑐"
              tooltipText: Model.sanitizeText(strings.t("action.refresh"), 120)
              foreground: root.foreground
              fontFamily: root.fontFamily
              enabled: !svc.busy
              onClicked: svc.refresh(true)
            }
          }

          // Summary info pairs
          Column {
            visible: root.isInstalled && root.isConfigured
            width: parent.width
            spacing: Style.spacing.labelGap

            InfoPair {
              label: strings.t("info.lastSync")
              value: root.lastSyncText
              valueColor: root.effectiveState === "error" ? root.urgent : root.foreground
            }
            InfoPair {
              label: strings.t("info.tracked")
              value: root.trackedText
            }
            InfoPair {
              label: strings.t("info.authSession")
              value: root.authText
              valueColor: root.isAuthRequired || svc.authExpiringSoon ? root.urgent : root.foreground
            }
          }

          PanelSeparator {
            visible: root.isInstalled && root.isConfigured
            foreground: root.foreground
          }

          // Files / Logs segmented tabs
          RowLayout {
            visible: root.isInstalled && root.isConfigured
            width: parent.width
            spacing: Style.space(6)

            TabButtonItem {
              Layout.fillWidth: true
              label: strings.t("tab.files")
              count: root.displayFiles.length
              selected: root.activeTab === "files"
              onClicked: root.switchTab("files")
            }

            TabButtonItem {
              Layout.fillWidth: true
              label: strings.t("tab.logs")
              count: root.displayLogs.length
              selected: root.activeTab === "logs"
              onClicked: root.switchTab("logs")
            }
          }

          // Tab content
          Column {
            visible: root.isInstalled && root.isConfigured
            width: parent.width
            spacing: Style.space(6)

            Text {
              visible: root.activeTab === "files" && root.displayFiles.length === 0
              width: parent.width
              textFormat: Text.PlainText
              text: strings.t("empty.files")
              color: root.dim
              font.family: root.fontFamily
              font.pixelSize: Style.font.body
              horizontalAlignment: Text.AlignHCenter
              topPadding: Style.space(8)
              bottomPadding: Style.space(8)
            }

            Text {
              visible: root.activeTab === "logs" && root.displayLogs.length === 0
              width: parent.width
              textFormat: Text.PlainText
              text: strings.t("empty.logs")
              color: root.dim
              font.family: root.fontFamily
              font.pixelSize: Style.font.body
              horizontalAlignment: Text.AlignHCenter
              topPadding: Style.space(8)
              bottomPadding: Style.space(8)
            }

            Column {
              id: listColumn
              width: parent.width
              spacing: Style.space(6)

              Repeater {
                model: root.activeTab === "files" ? root.displayFiles : []
                FileRow {
                  required property var modelData
                  required property int index
                  width: listColumn.width
                  file: modelData
                  rowIndex: index
                }
              }

              Repeater {
                model: root.activeTab === "logs" ? root.displayLogs : []
                LogRow {
                  required property var modelData
                  required property int index
                  width: listColumn.width
                  entry: modelData
                  rowIndex: index
                }
              }
            }
          }
        }
      }
    }
  }

  component QuickButton: BorderSurface {
    id: qBtn
    property string iconGlyph: ""
    property string label: ""
    signal clicked()

    implicitWidth: qRow.implicitWidth + Style.space(14)
    implicitHeight: Math.max(Style.space(26), qRow.implicitHeight + Style.space(8))
    radius: Style.cornerRadius
    color: qMouse.containsMouse && enabled ? Style.hoverFillFor(root.foreground, root.accent) : "transparent"
    borderSpec: Border.controlSpec(qMouse.containsMouse && enabled ? "hover-cursor" : "normal", root.foreground, root.accent)
    opacity: enabled ? 1.0 : 0.45

    Behavior on color { ColorAnimation { duration: Style.duration(60) } }

    MouseArea {
      id: qMouse
      anchors.fill: parent
      hoverEnabled: true
      cursorShape: qBtn.enabled ? Qt.PointingHandCursor : Qt.ArrowCursor
      onClicked: if (qBtn.enabled) qBtn.clicked()
    }

    Row {
      id: qRow
      anchors.centerIn: parent
      spacing: Style.space(6)

      Text {
        textFormat: Text.PlainText
        text: qBtn.iconGlyph
        color: root.foreground
        font.family: root.fontFamily
        font.pixelSize: Style.font.bodySmall
        anchors.verticalCenter: parent.verticalCenter
      }

      Text {
        textFormat: Text.PlainText
        text: qBtn.label
        color: root.foreground
        font.family: root.fontFamily
        font.pixelSize: Style.font.bodySmall
        anchors.verticalCenter: parent.verticalCenter
      }
    }
  }

  component TabButtonItem: BorderSurface {
    id: tabBtn
    property string label: ""
    property int count: 0
    property bool selected: false
    signal clicked()

    implicitHeight: Math.max(Style.space(28), tabRow.implicitHeight + Style.space(8))
    radius: Style.cornerRadius
    color: selected
      ? Style.selectedFillFor(root.foreground, root.accent)
      : (tabMouse.containsMouse ? Style.hoverFillFor(root.foreground, root.accent) : "transparent")
    borderSpec: selected
      ? Border.controlSpec("selected", root.foreground, root.accent)
      : Border.controlSpec(tabMouse.containsMouse ? "hover-cursor" : "normal", root.foreground, root.accent)

    Behavior on color { ColorAnimation { duration: Style.duration(80) } }

    MouseArea {
      id: tabMouse
      anchors.fill: parent
      hoverEnabled: true
      cursorShape: Qt.PointingHandCursor
      onClicked: tabBtn.clicked()
    }

    Row {
      id: tabRow
      anchors.centerIn: parent
      spacing: Style.space(6)

      Text {
        textFormat: Text.PlainText
        text: tabBtn.label
        color: tabBtn.selected ? root.foreground : root.dim
        font.family: root.fontFamily
        font.pixelSize: Style.font.bodySmall
        font.bold: tabBtn.selected
        anchors.verticalCenter: parent.verticalCenter
      }

      Text {
        visible: tabBtn.count > 0
        textFormat: Text.PlainText
        text: Commons.I18n.formatNumber(tabBtn.count)
        color: root.dim
        font.family: root.fontFamily
        font.pixelSize: Style.font.caption
        anchors.verticalCenter: parent.verticalCenter
      }
    }
  }

  component AlertActionRow: CursorSurface {
    id: alertRow
    hasCursor: root.cursorActive && root.focusSection === "alert"
    foreground: root.isAuthRequired ? root.urgent : root.foreground
    bordered: true
    implicitHeight: alertContent.implicitHeight + Style.spacing.rowPaddingX

    MouseArea {
      anchors.fill: parent
      hoverEnabled: true
      cursorShape: Qt.PointingHandCursor
      onEntered: {
        root.cursorActive = true
        root.focusSection = "alert"
      }
      onClicked: {
        if (!root.isInstalled) svc.openInstall()
        else if (root.isUpdateAvailable) svc.openUpgrade()
        else if (!root.isConfigured) svc.openSetup()
        else if (root.isAuthRequired) svc.openReauth()
        else if (root.isNotEnabled) svc.enableService()
      }
    }

    RowLayout {
      id: alertContent
      anchors.left: parent.left
      anchors.right: parent.right
      anchors.verticalCenter: parent.verticalCenter
      anchors.leftMargin: Style.space(10)
      anchors.rightMargin: Style.space(10)
      spacing: Style.space(8)

      Text {
        textFormat: Text.PlainText
        text: !root.isInstalled
          ? "󰇚"
          : (root.isUpdateAvailable ? "󰚰" : (root.isAuthRequired ? "󰌋" : (root.isNotEnabled ? "󰐊" : "󰀦")))
        color: root.isAuthRequired && !root.isUpdateAvailable ? root.urgent : root.foreground
        font.family: root.fontFamily
        font.pixelSize: Style.font.heading
        Layout.alignment: Qt.AlignVCenter
      }

      ColumnLayout {
        Layout.fillWidth: true
        spacing: Style.space(1)

        Text {
          textFormat: Text.PlainText
          Layout.fillWidth: true
          text: !root.isInstalled
            ? strings.t("action.notInstalled")
            : (root.isUpdateAvailable
              ? strings.t("action.updateCli")
              : (!root.isConfigured
                ? strings.t("action.setup")
                : (root.isAuthRequired ? strings.t("action.reauth") : strings.t("action.enableDaemon"))))
          color: root.foreground
          font.family: root.fontFamily
          font.pixelSize: Style.font.body
          elide: Text.ElideRight
        }

        Text {
          textFormat: Text.PlainText
          Layout.fillWidth: true
          text: !root.isInstalled
            ? strings.t("action.notInstalledHelp")
            : (root.isUpdateAvailable
              ? strings.t("action.updateCliHelp").arg(svc.pluginVersion !== "" ? svc.pluginVersion : "latest")
              : (!root.isConfigured
                ? strings.t("action.setupHelp")
                : (root.isAuthRequired ? strings.t("action.reauthHelp") : strings.t("action.enableDaemonHelp"))))
          color: root.dim
          font.family: root.fontFamily
          font.pixelSize: Style.font.caption
          elide: Text.ElideRight
        }
      }
    }
  }

  component FileRow: CursorSurface {
    id: fileRow
    property var file: null
    property int rowIndex: 0
    readonly property string fileName: file ? String(file.name || strings.t("untitled")) : strings.t("untitled")
    readonly property string badgeGlyph: file ? Model.actionGlyph(file.action) : ""
    readonly property bool canOpen: file && file.localPath && file.localPath !== ""
    readonly property bool isWarnAction: file && (file.action === "conflict" || file.action === "error")

    hasCursor: root.cursorActive && root.focusSection === "files" && root.itemIndex === rowIndex
    foreground: root.foreground
    implicitHeight: fileContent.implicitHeight + Style.spacing.rowPaddingX

    MouseArea {
      anchors.fill: parent
      hoverEnabled: true
      cursorShape: fileRow.canOpen ? Qt.PointingHandCursor : Qt.ArrowCursor
      onEntered: root.setItemCursor(fileRow.rowIndex)
      onClicked: if (fileRow.canOpen) svc.openFile(fileRow.file)
    }

    RowLayout {
      anchors.left: parent.left
      anchors.right: parent.right
      anchors.verticalCenter: parent.verticalCenter
      anchors.leftMargin: Style.space(10)
      anchors.rightMargin: Style.space(10)
      spacing: Style.space(8)

      Text {
        textFormat: Text.PlainText
        text: Model.fileGlyph(fileRow.fileName)
        color: fileRow.isWarnAction ? root.urgent : root.foreground
        font.family: root.fontFamily
        font.pixelSize: Style.font.icon
        Layout.alignment: Qt.AlignVCenter
      }

      ColumnLayout {
        id: fileContent
        Layout.fillWidth: true
        spacing: Style.space(1)

        Text {
          textFormat: Text.PlainText
          Layout.fillWidth: true
          text: fileRow.fileName
          color: root.foreground
          font.family: root.fontFamily
          font.pixelSize: Style.font.body
          elide: Text.ElideRight
        }

        Text {
          textFormat: Text.PlainText
          Layout.fillWidth: true
          text: Model.fileMeta(fileRow.file, root.nowMs, function(k) { return strings.t(k) }, Commons.I18n.formatNumber)
          color: fileRow.isWarnAction ? root.urgent : root.dim
          font.family: root.fontFamily
          font.pixelSize: Style.font.caption
          elide: Text.ElideRight
        }
      }

      Text {
        visible: fileRow.badgeGlyph !== ""
        textFormat: Text.PlainText
        text: fileRow.badgeGlyph
        color: fileRow.isWarnAction ? root.urgent : root.dim
        font.family: root.fontFamily
        font.pixelSize: Style.font.bodySmall
        Layout.alignment: Qt.AlignVCenter
      }
    }
  }

  component LogRow: CursorSurface {
    id: logRow
    property var entry: null
    property int rowIndex: 0
    readonly property string level: entry ? String(entry.level || "info") : "info"
    readonly property color levelColor: level === "error" ? root.urgent : (level === "warn" ? root.accent : root.dim)

    hasCursor: root.cursorActive && root.focusSection === "logs" && root.itemIndex === rowIndex
    foreground: root.foreground
    implicitHeight: logLayout.implicitHeight + Style.space(10)

    MouseArea {
      anchors.fill: parent
      hoverEnabled: true
      cursorShape: Qt.PointingHandCursor
      onEntered: root.setItemCursor(logRow.rowIndex)
      onClicked: svc.openLiveLogs()
    }

    RowLayout {
      id: logLayout
      anchors.left: parent.left
      anchors.right: parent.right
      anchors.verticalCenter: parent.verticalCenter
      anchors.leftMargin: Style.space(8)
      anchors.rightMargin: Style.space(8)
      spacing: Style.space(8)

      Text {
        textFormat: Text.PlainText
        text: Model.formatClockTime(logRow.entry ? logRow.entry.timestamp : 0)
        color: logRow.levelColor
        font.family: root.fontFamily
        font.pixelSize: Style.font.caption
        Layout.alignment: Qt.AlignTop
      }

      Text {
        textFormat: Text.PlainText
        Layout.fillWidth: true
        text: logRow.entry ? String(logRow.entry.message || "") : ""
        color: logRow.level === "error" ? root.urgent : root.foreground
        font.family: root.fontFamily
        font.pixelSize: Style.font.caption
        wrapMode: Text.Wrap
        maximumLineCount: 3
        elide: Text.ElideRight
      }
    }
  }

  component InfoPair: Row {
    property string label: ""
    property string value: ""
    property color valueColor: root.foreground

    width: parent.width
    spacing: Style.space(8)

    Text {
      id: pairLabel
      textFormat: Text.PlainText
      text: parent.label
      color: root.foreground
      opacity: 0.6
      font.family: root.fontFamily
      font.pixelSize: Style.font.bodySmall
    }

    Item {
      width: Math.max(0, parent.width - pairLabel.implicitWidth - pairValue.implicitWidth - parent.spacing * 2)
      height: 1
    }

    Text {
      id: pairValue
      textFormat: Text.PlainText
      text: parent.value
      color: parent.valueColor
      font.family: root.fontFamily
      font.pixelSize: Style.font.bodySmall
      elide: Text.ElideRight
    }
  }
}
