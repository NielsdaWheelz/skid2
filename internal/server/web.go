package server

import (
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"net/http"
)

//go:embed static/*
var embeddedStatic embed.FS

type webAsset struct {
	media string
	body  []byte
}

type webHandler struct {
	buildID string
	assets  map[string]webAsset
}

func newWebHandler() (*webHandler, error) {
	var token [6]byte
	_, _ = rand.Read(token[:])
	web := &webHandler{buildID: hex.EncodeToString(token[:]), assets: make(map[string]webAsset)}
	for name, media := range map[string]string{
		"index.html":           "text/html; charset=utf-8",
		"app.css":              "text/css; charset=utf-8",
		"app.js":               "text/javascript; charset=utf-8",
		"manifest.webmanifest": "application/manifest+json; charset=utf-8",
		"icon.svg":             "image/svg+xml",
		"icon.png":             "image/png",
		"figtree.ttf":          "font/ttf",
		"figtree-italic.ttf":   "font/ttf",
	} {
		body, err := embeddedStatic.ReadFile("static/" + name)
		if err != nil {
			return nil, err
		}
		route := "/" + name
		if name == "index.html" {
			route = "/"
			body = bytes.ReplaceAll(body, []byte("__BUILD__"), []byte(web.buildID))
		}
		web.assets[route] = webAsset{media, body}
	}
	return web, nil
}

func (web *webHandler) has(path string) bool { return web.assets[path].media != "" }

func (web *webHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	asset := web.assets[r.URL.Path]
	w.Header().Set("Content-Type", asset.media)
	if r.Method == http.MethodGet {
		_, _ = w.Write(asset.body)
	}
}
