package main

import (
	"context"
	"embed"
	"os"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/options/mac"
	"github.com/wailsapp/wails/v2/pkg/options/windows"
)

//go:embed all:frontend/dist
var assets embed.FS

func main() {
	app := NewApp()

	// Allow a config directory override for QA (kept out of the UI; the
	// engine already honors DRAGZONE_CONFIG_DIR and DRAGZONE_DOWNLOAD_DIR).
	title := "DragZone"
	if host, _ := os.Hostname(); host != "" && os.Getenv("DRAGZONE_QA_TITLE") != "" {
		title = "DragZone — " + os.Getenv("DRAGZONE_QA_TITLE")
	}

	err := wails.Run(&options.App{
		Title:     title,
		Width:     1060,
		Height:    720,
		MinWidth:  940,
		MinHeight: 620,
		// Dark background matches the UI to avoid a white flash while the
		// webview loads.
		BackgroundColour: &options.RGBA{R: 11, G: 15, B: 20, A: 1},
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		OnStartup:  app.startup,
		OnShutdown: app.shutdown,
		Bind:       []interface{}{app},
		DragAndDrop: &options.DragAndDrop{
			EnableFileDrop:     true,
			DisableWebViewDrop: false,
		},
		CSSDragProperty: "--wails-draggable",
		CSSDragValue:    "drag",
		// Privacy: never contact SmartScreen / Google Safe Browsing.
		EnableFraudulentWebsiteDetection: false,
		Mac: &mac.Options{
			TitleBar:             mac.TitleBarHiddenInset(),
			WebviewIsTransparent: false,
			WindowIsTranslucent:  false,
			About: &mac.AboutInfo{
				Title:   "DragZone",
				Message: "Private, direct file transfer over your local network.",
			},
		},
		Windows: &windows.Options{
			Theme:                             windows.SystemDefault,
			BackdropType:                      windows.None,
			WebviewIsTransparent:              false,
			WindowIsTranslucent:               false,
			DisableWindowIcon:                 false,
			DisableFramelessWindowDecorations: false,
		},
	})
	if err != nil {
		println("Error:", err.Error())
	}
}

// ensure context import is used by build tags / future extensions
var _ = context.Background
