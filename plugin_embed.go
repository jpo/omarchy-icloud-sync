package omarchyicloudsync

import "embed"

// PluginID is the canonical Omarchy shell plugin identifier.
const PluginID = "io.github.jpo.icloud-sync"

// PluginFS embeds the Omarchy shell plugin manifest, QML/JS sources, and i18n catalogs.
//
//go:embed manifest.json plugin/Panel.qml plugin/Service.qml plugin/Model.js plugin/bootstrap.sh plugin/i18n/en.json
var PluginFS embed.FS
