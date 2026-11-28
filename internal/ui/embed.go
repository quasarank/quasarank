package ui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var distFS embed.FS

//go:embed all:widget
var widgetFS embed.FS

//go:embed all:report-widgets
var reportWidgetsFS embed.FS

// DistFS returns the embedded web workbench assets rooted at dist/.
func DistFS() fs.FS {
	return mustSub(distFS, "dist")
}

// WidgetFS returns the embedded interactive widget assets rooted at widget/.
func WidgetFS() fs.FS {
	return mustSub(widgetFS, "widget")
}

// ReportWidgetsFS returns the embedded report widget scripts rooted at report-widgets/.
func ReportWidgetsFS() fs.FS {
	return mustSub(reportWidgetsFS, "report-widgets")
}

func mustSub(fsys embed.FS, dir string) fs.FS {
	sub, err := fs.Sub(fsys, dir)
	if err != nil {
		panic("ui: failed to open embedded subdirectory " + dir + ": " + err.Error())
	}
	return sub
}
