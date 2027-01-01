package main

import (
	_ "embed"
	"net/http"
)

// The OwnTracks icon, from https://github.com/owntracks/frontend (MIT licence).

//go:embed static/favicon.ico
var faviconICO []byte

//go:embed static/icon.png
var iconPNG []byte

func iconHandler(contentType string, icon []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "public, max-age=86400")
		_, _ = w.Write(icon)
	}
}
